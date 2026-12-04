"""GPUWorks callable adapter for Qwen-Audio-3.1-Jev and Qwen-Audio-3.1-Jev-Tiny.

Exposes two operations on one resident GPU model:
- `systemone.decide` (/v1/systemone): standard System One decision protocol
  with 1-2 base64 audio data URLs (`audios` / `audio`).
- `openai.chat` (/v1/chat/completions): interactive Playground Chat wrapper
  accepting 1-2 uploaded audio attachments (`input_audio` / `audio_url`) plus
  natural-language, structured-line, or JSON Choice/Noul/Score questions.
"""

from __future__ import annotations

import array
import base64
import binascii
import hashlib
import importlib.util
import io
import json
import math
import os
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import types
import uuid
from pathlib import Path
from typing import Any


MODEL_PROTO_NAME = "qwen-audio-jev"
SYSTEM_PROMPT = "You are an audio decision model. Base each answer on the supplied audio."
DECISION_TOKEN = "<decide>"
SAMPLE_RATE = 16000
N_FFT = 400
HOP_LENGTH = 160
N_MELS = 128

DATA_URL_RE = re.compile(r"^data:audio/([a-zA-Z0-9.+-]+);base64,(.+)$", re.S)


class RequestError(Exception):
    http_status = 400

    def __init__(self, message: str, code: str = "invalid_request"):
        super().__init__(message)
        self.code = code


def compact_json(value: Any) -> str:
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), allow_nan=False)


def decode_wav_pcm_floats(raw: bytes) -> tuple[list[float], int]:
    """Pure-stdlib RIFF/WAVE decoder supporting PCM (8/16/24/32-bit) and IEEE float (32/64-bit)."""
    if len(raw) < 44 or raw[:4] != b"RIFF" or raw[8:12] != b"WAVE":
        raise ValueError("not a RIFF/WAVE file")
    pos = 12
    fmt_tag = None
    channels = None
    sample_rate = None
    bits_per_sample = None
    data_bytes = None
    while pos + 8 <= len(raw):
        chunk_id = raw[pos : pos + 4]
        chunk_size = struct.unpack_from("<I", raw, pos + 4)[0]
        chunk_start = pos + 8
        chunk_end = min(chunk_start + chunk_size, len(raw))
        if chunk_id == b"fmt " and chunk_size >= 16:
            fmt_tag, channels, sample_rate, _, _, bits_per_sample = struct.unpack_from(
                "<HHIIHH", raw, chunk_start
            )
            if fmt_tag == 0xFFFE and chunk_size >= 40:
                fmt_tag = struct.unpack_from("<H", raw, chunk_start + 24)[0]
        elif chunk_id == b"data":
            data_bytes = raw[chunk_start:chunk_end]
        pos = chunk_start + chunk_size + (chunk_size & 1)
    if data_bytes is None or fmt_tag is None or not channels or not sample_rate or not bits_per_sample:
        raise ValueError("incomplete WAV header")

    if fmt_tag == 1:  # PCM
        if bits_per_sample == 8:
            samples = [(b - 128.0) / 128.0 for b in data_bytes]
        elif bits_per_sample == 16:
            usable = len(data_bytes) - (len(data_bytes) % 2)
            arr = array.array("h")
            arr.frombytes(data_bytes[:usable])
            if sys.byteorder != "little":
                arr.byteswap()
            samples = [v / 32768.0 for v in arr]
        elif bits_per_sample == 24:
            usable = len(data_bytes) - (len(data_bytes) % 3)
            samples = []
            for idx in range(0, usable, 3):
                val = data_bytes[idx] | (data_bytes[idx + 1] << 8) | (data_bytes[idx + 2] << 16)
                if val >= 0x800000:
                    val -= 0x1000000
                samples.append(val / 8388608.0)
        elif bits_per_sample == 32:
            usable = len(data_bytes) - (len(data_bytes) % 4)
            arr = array.array("i")
            arr.frombytes(data_bytes[:usable])
            if sys.byteorder != "little":
                arr.byteswap()
            samples = [v / 2147483648.0 for v in arr]
        else:
            raise ValueError(f"unsupported PCM bit depth: {bits_per_sample}")
    elif fmt_tag == 3:  # IEEE float
        if bits_per_sample == 32:
            usable = len(data_bytes) - (len(data_bytes) % 4)
            arr = array.array("f")
            arr.frombytes(data_bytes[:usable])
            if sys.byteorder != "little":
                arr.byteswap()
            samples = list(arr)
        elif bits_per_sample == 64:
            usable = len(data_bytes) - (len(data_bytes) % 8)
            arr = array.array("d")
            arr.frombytes(data_bytes[:usable])
            if sys.byteorder != "little":
                arr.byteswap()
            samples = [float(v) for v in arr]
        else:
            raise ValueError(f"unsupported IEEE float bit depth: {bits_per_sample}")
    else:
        raise ValueError(f"unsupported WAV format tag: {fmt_tag}")

    if channels > 1:
        usable = len(samples) - (len(samples) % channels)
        mono = []
        inv = 1.0 / channels
        for idx in range(0, usable, channels):
            mono.append(sum(samples[idx : idx + channels]) * inv)
        samples = mono
    return samples, int(sample_rate)


def _decode_wav_numpy(raw: bytes) -> tuple[Any, int]:
    """Fast NumPy RIFF/WAVE decoder for runtime GPU serving."""
    import numpy as np

    if len(raw) < 44 or raw[:4] != b"RIFF" or raw[8:12] != b"WAVE":
        raise ValueError("not a RIFF/WAVE file")
    pos = 12
    fmt_tag = None
    channels = None
    sample_rate = None
    bits_per_sample = None
    data_bytes = None
    while pos + 8 <= len(raw):
        chunk_id = raw[pos : pos + 4]
        chunk_size = struct.unpack_from("<I", raw, pos + 4)[0]
        chunk_start = pos + 8
        chunk_end = min(chunk_start + chunk_size, len(raw))
        if chunk_id == b"fmt " and chunk_size >= 16:
            fmt_tag, channels, sample_rate, _, _, bits_per_sample = struct.unpack_from(
                "<HHIIHH", raw, chunk_start
            )
            if fmt_tag == 0xFFFE and chunk_size >= 40:
                fmt_tag = struct.unpack_from("<H", raw, chunk_start + 24)[0]
        elif chunk_id == b"data":
            data_bytes = raw[chunk_start:chunk_end]
        pos = chunk_start + chunk_size + (chunk_size & 1)
    if data_bytes is None or fmt_tag is None or not channels or not sample_rate or not bits_per_sample:
        raise ValueError("incomplete WAV header")

    if fmt_tag == 1:
        if bits_per_sample == 8:
            arr = (np.frombuffer(data_bytes, dtype=np.uint8).astype(np.float32) - 128.0) / 128.0
        elif bits_per_sample == 16:
            usable = len(data_bytes) - (len(data_bytes) % 2)
            arr = np.frombuffer(data_bytes[:usable], dtype="<i2").astype(np.float32) / 32768.0
        elif bits_per_sample == 24:
            usable = len(data_bytes) - (len(data_bytes) % 3)
            b = np.frombuffer(data_bytes[:usable], dtype=np.uint8).reshape(-1, 3)
            vals = b[:, 0].astype(np.int32) | (b[:, 1].astype(np.int32) << 8) | (b[:, 2].astype(np.int32) << 16)
            vals = np.where(vals >= 0x800000, vals - 0x1000000, vals)
            arr = vals.astype(np.float32) / 8388608.0
        elif bits_per_sample == 32:
            usable = len(data_bytes) - (len(data_bytes) % 4)
            arr = np.frombuffer(data_bytes[:usable], dtype="<i4").astype(np.float32) / 2147483648.0
        else:
            raise ValueError(f"unsupported PCM bit depth: {bits_per_sample}")
    elif fmt_tag == 3:
        if bits_per_sample == 32:
            usable = len(data_bytes) - (len(data_bytes) % 4)
            arr = np.frombuffer(data_bytes[:usable], dtype="<f4").astype(np.float32)
        elif bits_per_sample == 64:
            usable = len(data_bytes) - (len(data_bytes) % 8)
            arr = np.frombuffer(data_bytes[:usable], dtype="<f8").astype(np.float32)
        else:
            raise ValueError(f"unsupported IEEE float bit depth: {bits_per_sample}")
    else:
        raise ValueError(f"unsupported WAV format tag: {fmt_tag}")

    if channels > 1:
        usable = len(arr) - (len(arr) % channels)
        arr = arr[:usable].reshape(-1, channels).mean(axis=1)
    return arr.astype(np.float32, copy=False), int(sample_rate)


def _resample_16k(waveform: Any, src_rate: int) -> Any:
    import numpy as np
    import torch

    if src_rate == SAMPLE_RATE or waveform.size == 0:
        return waveform
    dst_len = max(1, int(round(waveform.shape[0] * SAMPLE_RATE / src_rate)))
    t = torch.from_numpy(waveform).view(1, 1, -1)
    out = torch.nn.functional.interpolate(t, size=dst_len, mode="linear", align_corners=False)
    return out.view(-1).numpy().astype(np.float32, copy=False)


def decode_audio_bytes(raw: bytes, fmt: str = "wav") -> tuple[Any, float]:
    """Decode uploaded audio bytes to 16 kHz mono float32 tensor and duration in seconds."""
    import numpy as np
    import torch

    if not raw:
        raise RequestError("Audio payload is empty")
    arr = None
    sr = SAMPLE_RATE
    if raw[:4] == b"RIFF" and raw[8:12] == b"WAVE":
        try:
            arr, sr = _decode_wav_numpy(raw)
        except Exception as exc:
            raise RequestError(f"Failed to decode WAV audio: {exc}") from exc
    if arr is None:
        try:
            import soundfile as sf  # type: ignore

            data, sr = sf.read(io.BytesIO(raw), dtype="float32", always_2d=True)
            arr = data.mean(axis=1)
        except ImportError:
            pass
        except Exception:
            pass
    if arr is None and shutil.which("ffmpeg"):
        ext = re.sub(r"[^a-zA-Z0-9]", "", fmt or "wav") or "wav"
        with tempfile.NamedTemporaryFile(suffix=f".{ext}", delete=False) as tmp:
            tmp_path = tmp.name
            tmp.write(raw)
        try:
            proc = subprocess.run(
                [
                    "ffmpeg",
                    "-v",
                    "error",
                    "-i",
                    tmp_path,
                    "-f",
                    "f32le",
                    "-acodec",
                    "pcm_f32le",
                    "-ac",
                    "1",
                    "-ar",
                    str(SAMPLE_RATE),
                    "pipe:1",
                ],
                capture_output=True,
                check=True,
                timeout=30,
            )
            arr = np.frombuffer(proc.stdout, dtype="<f4").copy()
            sr = SAMPLE_RATE
        except Exception as exc:
            raise RequestError(f"Failed to decode {fmt} audio via ffmpeg: {exc}") from exc
        finally:
            try:
                os.remove(tmp_path)
            except FileNotFoundError:
                pass
    if arr is None:
        raise RequestError(
            f"Unsupported audio format ({fmt}): this runtime decodes PCM/float WAV natively; "
            "convert audio to WAV or install ffmpeg/soundfile in the runner image."
        )
    if sr != SAMPLE_RATE:
        arr = _resample_16k(arr, sr)
    arr = np.clip(arr, -1.0, 1.0)
    if arr.size == 0 or not np.isfinite(arr).all():
        raise RequestError("Decoded audio is empty or contains non-finite values")
    duration = float(arr.size) / float(SAMPLE_RATE)
    return torch.from_numpy(arr.copy()), duration


def decode_audio_data_url(item: Any, index: int) -> tuple[bytes, str]:
    if not isinstance(item, str) or not item.strip():
        raise RequestError(f"audios[{index}] must be a base64 data:audio/... URL")
    match = DATA_URL_RE.match(item.strip())
    if not match:
        raise RequestError(f"audios[{index}] must start with data:audio/<type>;base64,")
    fmt, b64 = match.groups()
    try:
        raw = base64.b64decode(b64, validate=True)
    except (binascii.Error, ValueError) as exc:
        raise RequestError(f"audios[{index}] is not valid base64") from exc
    return raw, fmt


CHECKPOINT_MODULES = ("configuration_jev", "audio_jev", "modeling_jev")


def verify_checkpoint_module_hashes(model_dir: Path, expected_hashes: Any) -> dict[str, bytes]:
    """Verify SHA-256 of checkpoint Python modules before importing any of them."""
    if not isinstance(expected_hashes, dict):
        raise ValueError("adapter config module_sha256 must map checkpoint Python files to 64-hex SHA-256 digests")
    sources: dict[str, bytes] = {}
    for mod in CHECKPOINT_MODULES:
        filename = f"{mod}.py"
        expected = str(expected_hashes.get(filename, "")).strip().lower()
        if not re.fullmatch(r"[0-9a-f]{64}", expected):
            raise ValueError(f"adapter config module_sha256[{filename!r}] must be a 64-hex SHA-256 digest")
        path = model_dir / filename
        if not path.is_file():
            raise FileNotFoundError(f"Checkpoint is missing {filename} at {path}")
        raw = path.read_bytes()
        actual = hashlib.sha256(raw).hexdigest()
        if actual != expected:
            raise RuntimeError(
                f"{filename} has SHA-256 {actual}, the template pins {expected}; refusing to run it"
            )
        sources[mod] = raw
    return sources


def load_jev_modules(model_dir: Path, expected_hashes: Any):
    """Import configuration_jev, audio_jev, modeling_jev from the checkpoint after SHA-256 verification."""
    sources = verify_checkpoint_module_hashes(model_dir, expected_hashes)
    pkg_name = "_gpuworks_qwen_audio_jev_ckpt"
    if pkg_name not in sys.modules:
        pkg = types.ModuleType(pkg_name)
        pkg.__path__ = [str(model_dir)]
        sys.modules[pkg_name] = pkg
    loaded = {}
    for mod in CHECKPOINT_MODULES:
        full = f"{pkg_name}.{mod}"
        if full in sys.modules:
            loaded[mod] = sys.modules[full]
            continue
        path = model_dir / f"{mod}.py"
        spec = importlib.util.spec_from_file_location(full, str(path))
        if spec is None or spec.loader is None:
            raise RuntimeError(f"Could not create module spec for {path}")
        module = importlib.util.module_from_spec(spec)
        sys.modules[full] = module
        code = compile(sources[mod], str(path), "exec")
        exec(code, module.__dict__)
        loaded[mod] = module
    return loaded["configuration_jev"].JevConfig, loaded["modeling_jev"].JevForAudioDecision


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


def _split_options(raw: str) -> list[str]:
    parts = [p.strip().strip("\"'`「」“”") for p in re.split(r"[,，、;；/|]+", raw) if p.strip()]
    return list(dict.fromkeys([p for p in parts if p]))


def parse_chat_prompt(text: str, num_audios: int) -> dict[str, Any]:
    """Parse natural-language, structured-line, or JSON prompt into a Jev decision spec."""
    stripped = (text or "").strip()
    if not stripped:
        if num_audios == 2:
            return {
                "task": "noul",
                "question_id": "same_speaker",
                "question": "Are audio_0 and audio_1 spoken by the same person?",
                "criteria": {
                    "true": "The two recordings contain the same speaker.",
                    "false": "The two recordings contain different speakers.",
                },
                "audio_roles": ["reference", "comparison"],
            }
        return {
            "task": "choice",
            "question_id": "sound_type",
            "question": "What is the main sound category in audio_0?",
            "criteria": {"speech": "人声说话", "music": "音乐", "animal": "动物声音", "noise": "环境或机械噪声"},
            "audio_roles": ["input"],
        }

    # 1. Explicit JSON (raw or fenced ```json ... ```)
    json_candidate = stripped
    fence = re.search(r"```(?:json)?\s*(\{.*?\})\s*```", stripped, re.S)
    if fence:
        json_candidate = fence.group(1)
    if json_candidate.startswith("{") and json_candidate.endswith("}"):
        try:
            obj = json.loads(json_candidate)
            if isinstance(obj, dict) and (obj.get("task") or obj.get("type")):
                task = str(obj.get("task") or obj.get("type")).strip().lower()
                question = str(obj.get("question") or obj.get("instructions") or "").strip()
                if not question:
                    raise RequestError("JSON prompt must include 'question' or 'instructions'")
                criteria = normalize_criteria(task, obj.get("criteria"))
                roles = obj.get("audio_roles")
                if not roles:
                    roles = ["reference", "comparison"] if num_audios == 2 else ["input"] * num_audios
                spec: dict[str, Any] = {
                    "task": task,
                    "question_id": str(obj.get("question_id") or "q1"),
                    "question": question,
                    "criteria": criteria,
                    "audio_roles": roles,
                }
                if "score_values" in obj:
                    spec["score_values"] = obj["score_values"]
                return spec
        except json.JSONDecodeError:
            pass

    # 2. Structured key-value lines
    lines = [line.strip() for line in stripped.splitlines() if line.strip()]
    kv: dict[str, str] = {}
    free_lines: list[str] = []
    for line in lines:
        m = re.match(
            r"^(任务|类型|task|type|问题|question|选项|候选|类别|criteria|options|等级|评分|量表|levels|分值|score_values|角色|audio_roles)\s*[:：]\s*(.+)$",
            line,
            re.I,
        )
        if m:
            key = m.group(1).lower()
            val = m.group(2).strip()
            if key in ("任务", "类型", "task", "type"):
                kv["task"] = val.lower()
            elif key in ("问题", "question"):
                kv["question"] = val
            elif key in ("选项", "候选", "类别", "criteria", "options"):
                kv["options"] = val
            elif key in ("等级", "评分", "量表", "levels"):
                kv["levels"] = val
            elif key in ("分值", "score_values"):
                kv["score_values"] = val
            elif key in ("角色", "audio_roles"):
                kv["audio_roles"] = val
        else:
            free_lines.append(line)

    default_roles = ["reference", "comparison"] if num_audios == 2 else ["input"] * num_audios
    if kv.get("audio_roles"):
        roles = [r.strip() for r in re.split(r"[,，、/|\s]+", kv["audio_roles"]) if r.strip()]
        if len(roles) == num_audios:
            default_roles = roles

    if kv:
        question = kv.get("question") or " ".join(free_lines) or stripped
        task = kv.get("task", "")
        if not task:
            if "levels" in kv or "score_values" in kv:
                task = "score"
            elif "options" in kv:
                task = "choice"
            else:
                task = "noul"
        if task in ("choice", "多选", "分类", "选择"):
            opts = _split_options(kv.get("options", ""))
            if len(opts) < 2:
                raise RequestError("Choice 任务至少需要 2 个候选项（用逗号、顿号或斜杠分隔）")
            return {
                "task": "choice",
                "question_id": "choice",
                "question": question,
                "criteria": normalize_criteria("choice", opts),
                "audio_roles": default_roles,
            }
        if task in ("score", "评分", "打分"):
            raw_levels = kv.get("levels", "")
            levels = _split_options(raw_levels) if raw_levels else [
                "Very poor (1)",
                "Poor (2)",
                "Fair (3)",
                "Good (4)",
                "Excellent (5)",
            ]
            score_vals = None
            if kv.get("score_values"):
                score_vals = [float(x) for x in re.split(r"[,，、\s]+", kv["score_values"].strip("[]")) if x.strip()]
            elif len(levels) == 5:
                score_vals = [1, 2, 3, 4, 5]
            spec = {
                "task": "score",
                "question_id": "score",
                "question": question,
                "criteria": normalize_criteria("score", levels),
                "audio_roles": default_roles,
            }
            if score_vals and len(score_vals) == len(levels):
                spec["score_values"] = score_vals
            return spec
        return {
            "task": "noul",
            "question_id": "noul",
            "question": question,
            "criteria": normalize_criteria("noul", None),
            "audio_roles": default_roles,
        }

    # 3. Natural language detection
    lower = stripped.lower()
    if re.search(
        r"(1\s*[-~到至]\s*5|打几分|几分|打分|评分|听感|音质|语音质量|清晰度|流畅度|发音准确|mos\b|rate\s+the|score\s+the|quality)",
        lower,
    ):
        return {
            "task": "score",
            "question_id": "score",
            "question": stripped,
            "criteria": ["Very poor (1)", "Poor (2)", "Fair (3)", "Good (4)", "Excellent (5)"],
            "score_values": [1, 2, 3, 4, 5],
            "audio_roles": default_roles,
        }

    m_zh = re.search(
        r"(?:属于|是|为|选出|分辨)\s*([^？?。\n]{2,120}?)(?:[,，]?\s*还是\s*|\s*或者\s*)([^？?。\n]{1,40})",
        stripped,
    )
    if m_zh:
        left_items = _split_options(m_zh.group(1))
        right_item = re.sub(r"[？?。！!]+$", "", m_zh.group(2)).strip()
        if right_item:
            left_items.append(right_item)
        opts = list(dict.fromkeys([x for x in left_items if x]))
        if 2 <= len(opts) <= 64:
            return {
                "task": "choice",
                "question_id": "choice",
                "question": stripped,
                "criteria": normalize_criteria("choice", opts),
                "audio_roles": default_roles,
            }

    m_bracket = re.search(r"\[([^\]]{3,300})\]", stripped)
    if m_bracket:
        opts = _split_options(m_bracket.group(1))
        if 2 <= len(opts) <= 64:
            return {
                "task": "choice",
                "question_id": "choice",
                "question": stripped,
                "criteria": normalize_criteria("choice", opts),
                "audio_roles": default_roles,
            }

    m_en = re.search(
        r"(?:between|among|is (?:this|it|the sound)|which of)\s+([^?.\n]{3,160}?),?\s+or\s+([^?.\n]{1,40})",
        stripped,
        re.I,
    )
    if m_en:
        opts = _split_options(m_en.group(1)) + [re.sub(r"[?.!]+$", "", m_en.group(2)).strip()]
        opts = list(dict.fromkeys([x for x in opts if x]))
        if 2 <= len(opts) <= 64:
            return {
                "task": "choice",
                "question_id": "choice",
                "question": stripped,
                "criteria": normalize_criteria("choice", opts),
                "audio_roles": default_roles,
            }

    noul_criteria: Any = None
    if num_audios == 2 and re.search(r"(同一|相同|一个人|same speaker|same person)", lower):
        noul_criteria = {
            "true": "The two recordings contain the same speaker.",
            "false": "The two recordings contain different speakers.",
        }
    return {
        "task": "noul",
        "question_id": "noul",
        "question": stripped,
        "criteria": normalize_criteria("noul", noul_criteria),
        "audio_roles": default_roles,
    }


def _bar(prob: float, width: int = 16) -> str:
    filled = int(round(max(0.0, min(1.0, prob)) * width))
    return "█" * filled + "░" * (width - filled)


def format_chat_markdown(
    spec: dict[str, Any],
    answer: dict[str, Any],
    durations: list[float],
    latency_ms: float,
    input_tokens: int,
) -> str:
    task = spec["task"]
    dur_str = " / ".join(f"audio_{i}: {d:.2f}s" for i, d in enumerate(durations))
    lines: list[str] = []

    if task == "choice":
        winner = answer["choice"]
        probs = answer["probabilities"]
        top_p = probs.get(winner, 0.0) * 100.0
        lines.append("### 音频决策结果 · Choice（多选分类）")
        lines.append("")
        lines.append(f"- **判定结论**：`{winner}`（置信度 **{top_p:.2f}%**）")
        lines.append(f"- **输入音频**：{dur_str} ｜ **单次前向耗时**：`{latency_ms:.1f} ms` ｜ **输入 Token**：`{input_tokens}`")
        lines.append("")
        lines.append("| 候选项 | 概率分布 | 概率 |")
        lines.append("| :--- | :--- | ---: |")
        for opt, p in sorted(probs.items(), key=lambda kv: kv[1], reverse=True):
            if opt == winner:
                lines.append(f"| **{opt}** | `{_bar(p)}` | **{p * 100:.2f}%** |")
            else:
                lines.append(f"| {opt} | `{_bar(p)}` | {p * 100:.2f}% |")
    elif task == "noul":
        p_true = float(answer["noul"])
        p_false = 1.0 - p_true
        verdict = "成立（True）" if p_true >= 0.5 else "不成立（False）"
        lines.append("### 音频决策结果 · Noul（命题判断）")
        lines.append("")
        lines.append(f"- **判定结论**：**{verdict}**（成立概率 **{p_true * 100:.2f}%**）")
        lines.append(f"- **输入音频**：{dur_str} ｜ **单次前向耗时**：`{latency_ms:.1f} ms` ｜ **输入 Token**：`{input_tokens}`")
        lines.append("")
        lines.append("| 判断项 | 概率分布 | 概率 |")
        lines.append("| :--- | :--- | ---: |")
        if p_true >= 0.5:
            lines.append(f"| **命题成立（True）** | `{_bar(p_true)}` | **{p_true * 100:.2f}%** |")
            lines.append(f"| 命题不成立（False） | `{_bar(p_false)}` | {p_false * 100:.2f}% |")
        else:
            lines.append(f"| 命题成立（True） | `{_bar(p_true)}` | {p_true * 100:.2f}% |")
            lines.append(f"| **命题不成立（False）** | `{_bar(p_false)}` | **{p_false * 100:.2f}%** |")
    else:
        raw_score = float(answer["score"])
        mapped = answer.get("mapped_score")
        score_text = f"**{mapped:.2f} / 5.00 分**（期望等级 `{raw_score:.2f}`）" if mapped is not None else f"**{raw_score:.2f}**"
        lines.append("### 音频决策结果 · Score（有序评分）")
        lines.append("")
        lines.append(f"- **加权评分**：{score_text}")
        lines.append(f"- **输入音频**：{dur_str} ｜ **单次前向耗时**：`{latency_ms:.1f} ms` ｜ **输入 Token**：`{input_tokens}`")
        lines.append("")
        lines.append("| 等级 | 说明 | 概率分布 | 概率 |")
        lines.append("| :---: | :--- | :--- | ---: |")
        legend = answer.get("legend", {})
        probs = answer.get("probabilities", {})
        peak_k = max(probs, key=lambda k: probs[k]) if probs else ""
        for k, label in legend.items():
            p = float(probs.get(k, 0.0))
            if k == peak_k:
                lines.append(f"| **{k}** | **{label}** | `{_bar(p)}` | **{p * 100:.2f}%** |")
            else:
                lines.append(f"| {k} | {label} | `{_bar(p)}` | {p * 100:.2f}% |")

    return "\n".join(lines)


def build_chat_body(model_name: str, content: str, usage: dict[str, int], stream: bool) -> dict[str, Any]:
    """Return an OpenAI chat.completion (sync) or chat.completion.chunk (stream) body.

    Returning a chunk body when stream=True lets unmodified gpuworks_serve.py
    emit a valid OpenAI SSE frame with choices[0].delta.content.
    """
    base = {
        "id": f"chatcmpl-{uuid.uuid4().hex[:12]}",
        "created": int(time.time()),
        "model": model_name,
        "usage": usage,
    }
    if stream:
        return {
            **base,
            "object": "chat.completion.chunk",
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": content}, "finish_reason": "stop"}],
        }
    return {
        **base,
        "object": "chat.completion",
        "choices": [{"index": 0, "message": {"role": "assistant", "content": content}, "finish_reason": "stop"}],
    }


def extract_chat_audios_and_text(messages: list[dict[str, Any]]) -> tuple[str, list[tuple[bytes, str]]]:
    """Extract latest user text and latest audio attachments (reusing earlier turn audio if omitted)."""
    user_messages = [m for m in messages if isinstance(m, dict) and m.get("role") == "user"]
    if not user_messages:
        raise RequestError("messages must contain at least one user message")

    def parse_msg(msg: dict[str, Any]) -> tuple[str, list[tuple[bytes, str]]]:
        content = msg.get("content")
        texts: list[str] = []
        audios: list[tuple[bytes, str]] = []
        if isinstance(content, str):
            texts.append(content)
        elif isinstance(content, list):
            for part in content:
                if not isinstance(part, dict):
                    continue
                ptype = part.get("type")
                if ptype == "text" and isinstance(part.get("text"), str):
                    texts.append(part["text"])
                elif ptype == "input_audio":
                    ia = part.get("input_audio") or {}
                    b64 = ia.get("data") or ""
                    fmt = str(ia.get("format") or "wav")
                    if b64:
                        try:
                            audios.append((base64.b64decode(b64), fmt))
                        except Exception as exc:
                            raise RequestError(f"Invalid base64 in input_audio: {exc}") from exc
                elif ptype == "audio_url":
                    url = (part.get("audio_url") or {}).get("url") or ""
                    match = DATA_URL_RE.match(url.strip())
                    if match:
                        fmt, b64 = match.groups()
                        audios.append((base64.b64decode(b64), fmt))
        return "\n".join(texts).strip(), audios

    latest_text, latest_audios = parse_msg(user_messages[-1])
    if not latest_audios:
        for prev in reversed(user_messages[:-1]):
            _, prev_audios = parse_msg(prev)
            if prev_audios:
                latest_audios = prev_audios
                break
    return latest_text, latest_audios


class QwenAudioJevAdapter:
    def __init__(self, model: str, config: dict[str, Any]):
        import numpy as np
        import torch
        from transformers import AutoTokenizer

        self.model_dir = Path(model).expanduser().resolve()
        self.device = torch.device(config.get("device", "cuda:0" if torch.cuda.is_available() else "cpu"))
        dtype_name = str(config.get("dtype", "bfloat16"))
        self.dtype = getattr(torch, dtype_name)
        self.max_length = int(config.get("max_length", 4096))
        self.lock = threading.Lock()

        cfg_json = json.loads((self.model_dir / "config.json").read_text(encoding="utf-8"))
        self.variant = "qwen-audio-3.1-jev-tiny" if cfg_json.get("variant") == "tiny" else "qwen-audio-3.1-jev"
        audio_cfg = cfg_json.get("audio_config") or {}
        tiny = cfg_json.get("variant") == "tiny"
        self.audio_downsample = 4 * int(audio_cfg.get("adaptor_downsample_rate", 4 if tiny else 2))
        self.window_size = int(audio_cfg.get("window_size", 6000))

        mel_path = self.model_dir / "mel_filters.npz"
        if not mel_path.is_file():
            raise FileNotFoundError(f"Checkpoint missing mel_filters.npz: {mel_path}")
        mel_npz = np.load(str(mel_path))
        self.mel_filters = torch.from_numpy(mel_npz["mel_128"]).to(dtype=torch.float32)
        self.hann_window = torch.hann_window(N_FFT, dtype=torch.float32)

        self.tokenizer = AutoTokenizer.from_pretrained(str(self.model_dir), local_files_only=True)
        encoded = self.tokenizer(DECISION_TOKEN, add_special_tokens=False)["input_ids"]
        marker = self.tokenizer.get_vocab().get(DECISION_TOKEN)
        if marker is None or encoded != [marker] or marker == self.tokenizer.unk_token_id:
            raise ValueError(f"Tokenizer does not encode {DECISION_TOKEN} as a single trained token")
        self.decision_token_id = int(marker)

        _cfg_cls, model_cls = load_jev_modules(self.model_dir, config.get("module_sha256"))
        t0 = time.monotonic()
        print(f"qwen-audio-jev: loading {self.variant} from {self.model_dir} onto {self.device} ({dtype_name})...", flush=True)
        loaded_model = model_cls.from_pretrained(
            str(self.model_dir),
            dtype=self.dtype,
            local_files_only=True,
            attn_implementation="sdpa",
        )
        loaded_model = loaded_model.to(device=self.device, dtype=self.dtype)
        loaded_model.eval().requires_grad_(False)
        self.model = loaded_model
        print(f"qwen-audio-jev: loaded in {time.monotonic() - t0:.2f}s", flush=True)

        warmup_wave = torch.zeros(SAMPLE_RATE, dtype=torch.float32)
        self._run_single_decision(
            task="noul",
            question_id="warmup",
            question="Is anyone speaking in audio_0?",
            criteria=normalize_criteria("noul", None),
            waveforms=[warmup_wave],
            audio_roles=["input"],
        )
        print("qwen-audio-jev: warmup complete, ready to serve", flush=True)

    def _log_mel_spectrogram(self, waveform: Any) -> Any:
        import torch

        audio = waveform.to(dtype=torch.float32).unsqueeze(0)
        stft = torch.stft(audio, N_FFT, HOP_LENGTH, window=self.hann_window, return_complex=True)
        magnitudes = stft[..., :-1].abs() ** 2
        mel_spec = self.mel_filters @ magnitudes
        log_spec = torch.clamp(mel_spec, min=1e-10).log10()
        log_spec = torch.maximum(log_spec, log_spec.view(1, -1).max(dim=-1)[0][:, None, None] - 8.0)
        log_spec = (log_spec + 4.0) / 4.0
        return log_spec[0].transpose(0, 1).contiguous()

    def _audio_token_count(self, frames: int) -> int:
        rate = self.audio_downsample
        windows, tail = divmod(frames, self.window_size)
        return windows * ((self.window_size + rate - 1) // rate) + (tail + rate - 1) // rate

    def _run_single_decision(
        self,
        *,
        task: str,
        question_id: str,
        question: str,
        criteria: Any,
        waveforms: list[Any],
        audio_roles: list[str],
        score_values: list[float] | None = None,
    ) -> tuple[dict[str, Any], int, float]:
        import torch

        if not 1 <= len(waveforms) <= 2:
            raise RequestError("Qwen-Audio-Jev accepts 1 or 2 audio attachments per request")
        if len(audio_roles) != len(waveforms):
            audio_roles = ["reference", "comparison"] if len(waveforms) == 2 else ["input"] * len(waveforms)

        state = [{"id": f"audio_{i}", "role": audio_roles[i]} for i in range(len(waveforms))]
        question_data = {"type": task, "instructions": question, "criteria": criteria}
        req_obj = {"state": {"audio": state}, "model": MODEL_PROTO_NAME, "questions": {question_id: question_data}}
        req_text = compact_json(req_obj)
        if DECISION_TOKEN in req_text:
            raise RequestError("Question or criteria must not contain reserved decision token")

        system_content = SYSTEM_PROMPT + "\n\n" + req_text
        encode = self.tokenizer.encode
        input_ids = encode(f"<|im_start|>system\n{system_content}<|im_end|>\n")
        input_ids.extend(encode("<|im_start|>user\n"))

        speech: list[Any] = []
        starts: list[int] = []
        counts: list[int] = []
        with torch.no_grad():
            for wave in waveforms:
                input_ids.extend(encode("<|audio_start|>"))
                feats = self._log_mel_spectrogram(wave)
                if not torch.isfinite(feats).all():
                    raise RequestError("Audio produced non-finite mel features")
                frames = min(int(wave.numel() // HOP_LENGTH), int(feats.shape[0]))
                feats = feats[:frames]
                count = self._audio_token_count(frames)
                starts.append(len(input_ids))
                counts.append(count)
                input_ids.extend([0] * count)
                speech.append(feats)
                input_ids.extend(encode("<|audio_end|>"))
            input_ids.extend(encode(DECISION_TOKEN))

        if len(input_ids) > self.max_length:
            raise RequestError(
                f"Input sequence length {len(input_ids)} exceeds max_length {self.max_length}",
                "context_length_exceeded",
            )
        if input_ids[-1] != self.decision_token_id:
            raise RuntimeError("Failed to place decision token at sequence tail")

        ids_tensor = torch.tensor([input_ids], dtype=torch.long, device=self.device)
        decision_pos = len(input_ids) - 1

        with self.lock:
            if self.device.type == "cuda":
                torch.cuda.synchronize(self.device)
            t0 = time.perf_counter()
            with torch.inference_mode():
                output = self.model(
                    input_ids=ids_tensor,
                    speech=speech,
                    feature_beg=starts,
                    fake_token_len=counts,
                    decision_position=decision_pos,
                )
            if self.device.type == "cuda":
                torch.cuda.synchronize(self.device)
            latency_ms = (time.perf_counter() - t0) * 1000.0

        if task == "noul":
            prob = float(output.noul_logits[0].float().sigmoid().item())
            answer: dict[str, Any] = {
                "type": "noul",
                "noul": prob,
                "decision": "true" if prob >= 0.5 else "false",
                "confidence": max(prob, 1.0 - prob),
            }
        elif task == "choice":
            names = list(criteria.keys())
            probs = output.choice_logits[0, : len(names)].float().softmax(-1).tolist()
            best_idx = max(range(len(probs)), key=probs.__getitem__)
            answer = {
                "type": "choice",
                "choice": names[best_idx],
                "decision": names[best_idx],
                "confidence": float(probs[best_idx]),
                "probabilities": {name: float(p) for name, p in zip(names, probs)},
            }
        else:
            levels = list(criteria)
            probs = output.score_logits[0, : len(levels)].float().softmax(-1).tolist()
            expected = sum(i * p for i, p in enumerate(probs))
            answer = {
                "type": "score",
                "score": float(expected),
                "legend": {str(i): label for i, label in enumerate(levels)},
                "probabilities": {str(i): float(p) for i, p in enumerate(probs)},
                "confidence": float(max(probs)),
            }
            if score_values is not None and len(score_values) == len(levels):
                mapped = sum(float(v) * float(p) for v, p in zip(score_values, probs))
                if not math.isfinite(mapped):
                    raise RequestError("score_values produced non-finite mapped_score")
                answer["mapped_score"] = float(mapped)
                answer["score_mapping"] = {
                    "values": {str(i): v for i, v in enumerate(score_values)},
                    "formula": "mapped_score = sum(probabilities[i] * values[i])",
                }
        return answer, len(input_ids), latency_ms

    def _decode_audio(self, raw: bytes, fmt: str) -> tuple[Any, float]:
        return decode_audio_bytes(raw, fmt)

    def _handle_systemone(self, payload: dict[str, Any]) -> dict[str, Any]:
        questions = payload.get("questions")
        if not isinstance(questions, dict) or not questions:
            raise RequestError("questions must be a non-empty object")
        raw_audios = payload.get("audios") or payload.get("audio")
        if raw_audios is None and isinstance(payload.get("state"), dict):
            raw_audios = payload["state"].get("audios") or payload["state"].get("audio")
        if isinstance(raw_audios, str):
            raw_audios = [raw_audios]
        if not isinstance(raw_audios, list) or not 1 <= len(raw_audios) <= 2:
            raise RequestError("Provide 1 or 2 base64 data:audio/... URLs in 'audios' (or 'audio')")

        waveforms: list[Any] = []
        for idx, item in enumerate(raw_audios):
            raw_bytes, fmt = decode_audio_data_url(item, idx)
            wave, _ = self._decode_audio(raw_bytes, fmt)
            waveforms.append(wave)

        audio_roles = payload.get("audio_roles")
        if not isinstance(audio_roles, list) or len(audio_roles) != len(waveforms):
            audio_roles = ["reference", "comparison"] if len(waveforms) == 2 else ["input"] * len(waveforms)

        answers: dict[str, Any] = {}
        total_input_tokens = 0
        for qid, q in questions.items():
            if not isinstance(q, dict):
                raise RequestError(f"questions.{qid} must be an object")
            task = str(q.get("type") or q.get("task") or "").strip().lower()
            question = str(q.get("instructions") or q.get("question") or "").strip()
            if not question:
                raise RequestError(f"questions.{qid}.instructions is required")
            criteria = normalize_criteria(task, q.get("criteria"))
            score_values = q.get("score_values")
            ans, tokens, _ = self._run_single_decision(
                task=task,
                question_id=str(qid),
                question=question,
                criteria=criteria,
                waveforms=waveforms,
                audio_roles=audio_roles,
                score_values=score_values,
            )
            answers[str(qid)] = ans
            total_input_tokens += tokens

        return {
            "content_type": "application/json",
            "body": {
                "model": payload.get("model") or self.variant,
                "answers": answers,
                "usage": {"input_tokens": total_input_tokens, "output_tokens": len(answers)},
            },
        }

    def _handle_chat(self, payload: dict[str, Any]) -> dict[str, Any]:
        messages = payload.get("messages")
        if not isinstance(messages, list) or not messages:
            raise RequestError("messages must be a non-empty list")
        text, raw_audios = extract_chat_audios_and_text(messages)
        model_name = payload.get("model") or self.variant
        stream = bool(payload.get("stream"))

        if not raw_audios:
            guide = (
                "### 请先上传 1–2 段音频文件（WAV）\n\n"
                "**Qwen-Audio-3.1-Jev** 是专用音频决策模型（单次前向直接输出概率分布，不生成自由文本）。"
                "点击输入框左下角的 **音频图标** 上传音频后，支持三类决策任务：\n\n"
                "1. **Choice（多选分类）**：上传 1 段音频，例如输入：`这段音频里的乐器属于贝斯、吉他、键盘、长笛、弦乐，还是人声？`\n"
                "2. **Noul（命题判断）**：上传 1–2 段音频，例如输入：`这两段录音来自同一位说话人吗？` 或 `用户说完了吗？`\n"
                "3. **Score（有序评分）**：上传 1 段音频，例如输入：`如果 1 分是很差、5 分是很好，请评估这段语音的整体听感质量打几分？`\n"
            )
            usage = {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
            return {"content_type": "application/json", "body": build_chat_body(model_name, guide, usage, stream)}

        if len(raw_audios) > 2:
            raw_audios = raw_audios[:2]

        waveforms: list[Any] = []
        durations: list[float] = []
        for raw_bytes, fmt in raw_audios:
            wave, dur = self._decode_audio(raw_bytes, fmt)
            waveforms.append(wave)
            durations.append(dur)

        spec = parse_chat_prompt(text, len(waveforms))
        answer, input_tokens, latency_ms = self._run_single_decision(
            task=spec["task"],
            question_id=spec["question_id"],
            question=spec["question"],
            criteria=spec["criteria"],
            waveforms=waveforms,
            audio_roles=spec["audio_roles"],
            score_values=spec.get("score_values"),
        )
        md = format_chat_markdown(spec, answer, durations, latency_ms, input_tokens)
        usage = {"prompt_tokens": input_tokens, "completion_tokens": 1, "total_tokens": input_tokens + 1}
        return {"content_type": "application/json", "body": build_chat_body(model_name, md, usage, stream)}

    def invoke(self, operation: str, payload: dict[str, Any], _files: dict[str, Any]) -> dict[str, Any]:
        if operation == "systemone.decide":
            return self._handle_systemone(payload)
        if operation == "openai.chat":
            return self._handle_chat(payload)
        raise RequestError(f"Qwen-Audio-Jev adapter does not implement {operation}")


def create(model: str, config: dict[str, Any]) -> QwenAudioJevAdapter:
    return QwenAudioJevAdapter(model, config)
