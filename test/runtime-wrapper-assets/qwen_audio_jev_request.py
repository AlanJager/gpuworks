"""Request validation and audio decoding for the Qwen-Audio-Jev adapter.

Everything a request can get wrong is rejected here with a RequestError, which
gpuworks_serve.py turns into a 4xx response carrying `code`.
"""

from __future__ import annotations

import base64
import binascii
import math
import re
import struct
from typing import Any, NamedTuple


SAMPLE_RATE = 16000
MAX_AUDIOS = 2
# Resampling allocates output in proportion to 16000 / rate: bound the rate a header may claim.
MIN_SAMPLE_RATE = 8000
MAX_SAMPLE_RATE = 192000
DATA_URL_RE = re.compile(r"^data:audio/([a-zA-Z0-9.+-]+);base64,(.+)$", re.S)

WAV_FORMAT_PCM = 1
WAV_FORMAT_IEEE_FLOAT = 3
WAV_FORMAT_EXTENSIBLE = 0xFFFE


class RequestError(Exception):
    http_status = 400

    def __init__(self, message: str, code: str = "invalid_request"):
        super().__init__(message)
        self.code = code


class WavInfo(NamedTuple):
    format_tag: int
    channels: int
    sample_rate: int
    bits_per_sample: int
    data: bytes


def parse_wav(raw: bytes) -> WavInfo:
    """Read the fmt and data chunks of a RIFF/WAVE file; raise ValueError when it is not one."""
    if len(raw) < 12 or raw[:4] != b"RIFF" or raw[8:12] != b"WAVE":
        raise ValueError("not a RIFF/WAVE file")
    pos = 12
    fmt = None
    data = None
    while pos + 8 <= len(raw):
        chunk_id = raw[pos : pos + 4]
        chunk_size = struct.unpack_from("<I", raw, pos + 4)[0]
        start = pos + 8
        end = start + chunk_size
        if chunk_id == b"fmt ":
            if chunk_size < 16 or end > len(raw):
                raise ValueError("truncated fmt chunk")
            tag, channels, rate, _, _, bits = struct.unpack_from("<HHIIHH", raw, start)
            if tag == WAV_FORMAT_EXTENSIBLE:
                if chunk_size < 40:
                    raise ValueError("WAVE_FORMAT_EXTENSIBLE fmt chunk is shorter than 40 bytes")
                tag = struct.unpack_from("<H", raw, start + 24)[0]
            fmt = (tag, channels, rate, bits)
        elif chunk_id == b"data":
            # Streaming writers leave the size unset or too large; keep what arrived.
            data = raw[start : min(end, len(raw))]
        pos = end + (chunk_size & 1)
    if fmt is None:
        raise ValueError("missing fmt chunk")
    if data is None:
        raise ValueError("missing data chunk")
    tag, channels, rate, bits = fmt
    if not channels or not rate or not bits:
        raise ValueError("fmt chunk has zero channels, sample rate or bit depth")
    if not MIN_SAMPLE_RATE <= rate <= MAX_SAMPLE_RATE:
        raise ValueError(f"sample rate {rate} Hz is outside {MIN_SAMPLE_RATE}-{MAX_SAMPLE_RATE} Hz")
    return WavInfo(tag, channels, rate, bits, data)


def wav_samples(info: WavInfo) -> Any:
    """Convert parsed WAV data to mono float32 samples in [-1, 1]."""
    import numpy as np

    width = info.bits_per_sample // 8
    data = info.data[: len(info.data) - len(info.data) % max(1, width)]
    if info.format_tag == WAV_FORMAT_PCM:
        if info.bits_per_sample == 8:
            arr = (np.frombuffer(data, dtype=np.uint8).astype(np.float32) - 128.0) / 128.0
        elif info.bits_per_sample == 16:
            arr = np.frombuffer(data, dtype="<i2").astype(np.float32) / 32768.0
        elif info.bits_per_sample == 24:
            b = np.frombuffer(data, dtype=np.uint8).reshape(-1, 3).astype(np.int32)
            vals = b[:, 0] | (b[:, 1] << 8) | (b[:, 2] << 16)
            vals = np.where(vals >= 0x800000, vals - 0x1000000, vals)
            arr = vals.astype(np.float32) / 8388608.0
        elif info.bits_per_sample == 32:
            arr = np.frombuffer(data, dtype="<i4").astype(np.float32) / 2147483648.0
        else:
            raise ValueError(f"unsupported PCM bit depth: {info.bits_per_sample}")
    elif info.format_tag == WAV_FORMAT_IEEE_FLOAT:
        if info.bits_per_sample == 32:
            arr = np.frombuffer(data, dtype="<f4").astype(np.float32)
        elif info.bits_per_sample == 64:
            arr = np.frombuffer(data, dtype="<f8").astype(np.float32)
        else:
            raise ValueError(f"unsupported IEEE float bit depth: {info.bits_per_sample}")
    else:
        raise ValueError(f"unsupported WAV format tag: {info.format_tag}")
    if info.channels > 1:
        usable = len(arr) - len(arr) % info.channels
        arr = arr[:usable].reshape(-1, info.channels).mean(axis=1)
    return arr.astype(np.float32, copy=False)


def resample_16k(waveform: Any, src_rate: int) -> Any:
    import numpy as np
    import torch

    if src_rate == SAMPLE_RATE or waveform.size == 0:
        return waveform
    dst_len = max(1, int(round(waveform.shape[0] * SAMPLE_RATE / src_rate)))
    t = torch.from_numpy(np.ascontiguousarray(waveform)).view(1, 1, -1)
    out = torch.nn.functional.interpolate(t, size=dst_len, mode="linear", align_corners=False)
    return out.view(-1).numpy().astype(np.float32, copy=False)


def decode_audio_bytes(raw: bytes) -> tuple[Any, float]:
    """Decode a WAV upload to a 16 kHz mono float32 tensor and its duration in seconds."""
    import numpy as np
    import torch

    if not raw:
        raise RequestError("Audio payload is empty")
    try:
        info = parse_wav(raw)
        arr = wav_samples(info)
    except ValueError as exc:
        raise RequestError(
            f"Failed to decode audio: {exc}. This runtime accepts PCM (8/16/24/32-bit) "
            "or IEEE float (32/64-bit) WAV; convert other formats to WAV first",
            "unsupported_audio",
        ) from exc
    with np.errstate(all="ignore"):
        finite = bool(np.isfinite(arr).all())
    if arr.size == 0 or not finite:
        raise RequestError("Decoded audio is empty or contains non-finite values", "unsupported_audio")
    arr = np.clip(resample_16k(arr, info.sample_rate), -1.0, 1.0)
    return torch.from_numpy(arr.copy()), float(arr.size) / float(SAMPLE_RATE)


def decode_base64(data: Any, where: str) -> bytes:
    if not isinstance(data, str) or not data.strip():
        raise RequestError(f"{where} must be nonempty base64")
    try:
        # MIME-style encoders wrap lines; whitespace is not part of the payload.
        return base64.b64decode(re.sub(r"\s+", "", data), validate=True)
    except (binascii.Error, ValueError) as exc:
        raise RequestError(f"{where} is not valid base64") from exc


def decode_audio_data_url(item: Any, where: str) -> bytes:
    if not isinstance(item, str) or not item.strip():
        raise RequestError(f"{where} must be a base64 data:audio/... URL")
    match = DATA_URL_RE.match(item.strip())
    if not match:
        raise RequestError(f"{where} must start with data:audio/<type>;base64,")
    return decode_base64(match.group(2), where)


def normalize_criteria(task: str, criteria: Any) -> Any:
    if task == "choice":
        if isinstance(criteria, list):
            if not all(isinstance(x, str) and x.strip() for x in criteria) or len(set(criteria)) != len(criteria):
                raise RequestError("Choice criteria list must contain distinct nonempty strings")
            criteria = {x.strip(): x.strip() for x in criteria}
        if not isinstance(criteria, dict) or not 2 <= len(criteria) <= 64:
            raise RequestError("Choice criteria must have 2-64 distinct candidates")
        out = {}
        for k, v in criteria.items():
            if not isinstance(k, str) or not k.strip():
                raise RequestError("Choice candidate names must be nonempty strings")
            if v is None:
                out[k.strip()] = None
            elif isinstance(v, str):
                out[k.strip()] = v.strip() or k.strip()
            else:
                out[k.strip()] = str(v)
        if len(out) != len(criteria):
            raise RequestError("Choice candidate names must stay distinct after trimming spaces")
        return out
    if task == "noul":
        if criteria in (None, [0, 1]):
            return {
                "true": "The proposition in the question is true.",
                "false": "The proposition in the question is false.",
            }
        if isinstance(criteria, dict):
            if "true" in criteria and "false" in criteria:
                return {"true": str(criteria["true"]).strip(), "false": str(criteria["false"]).strip()}
            if "yes" in criteria and "no" in criteria:
                return {"true": str(criteria["yes"]).strip(), "false": str(criteria["no"]).strip()}
        raise RequestError("Noul criteria must be omitted, [0,1], or {true, false}")
    if task == "score":
        if not isinstance(criteria, list) or not 2 <= len(criteria) <= 10:
            raise RequestError("Score criteria must be a list of 2-10 ordered levels")
        levels = [str(x).strip() for x in criteria]
        if any(not x for x in levels) or len(set(levels)) != len(levels):
            raise RequestError("Score levels must be distinct nonempty strings")
        return levels
    raise RequestError(f"Unsupported task type: {task!r} (must be choice, noul, or score)")


def validate_score_values(values: Any, levels: Any, where: str) -> list[float] | None:
    """Return the per-level values used for mapped_score, or None when the request has none."""
    if values is None:
        return None
    if not isinstance(levels, list):
        raise RequestError(f"{where} applies only to score questions")
    if not isinstance(values, list) or len(values) != len(levels):
        raise RequestError(f"{where} must be a list with one number per score level ({len(levels)})")
    out = []
    for v in values:
        if isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v):
            raise RequestError(f"{where} must contain only finite numbers")
        out.append(float(v))
    return out


def validate_audio_roles(roles: Any, count: int, where: str) -> list[str]:
    if roles is None:
        return ["reference", "comparison"] if count == 2 else ["input"] * count
    if (
        not isinstance(roles, list)
        or len(roles) != count
        or not all(isinstance(r, str) and r.strip() for r in roles)
    ):
        raise RequestError(f"{where} must list one nonempty role per audio ({count})")
    return [r.strip() for r in roles]
