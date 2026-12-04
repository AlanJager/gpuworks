#!/usr/bin/env python3
"""Unit tests for qwen_audio_jev_adapter without requiring GPU or torch/transformers."""

import base64
import hashlib
import importlib.util
import io
import json
import pathlib
import struct
import tarfile
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

HERE = pathlib.Path(__file__).parent
ROOT = HERE.parents[1]


def load(name: str):
    spec = importlib.util.spec_from_file_location(name, HERE / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def make_pcm16_wav(samples: list[int], sample_rate: int = 16000, channels: int = 1) -> bytes:
    pcm = struct.pack(f"<{len(samples)}h", *samples)
    byte_rate = sample_rate * channels * 2
    block_align = channels * 2
    fmt_chunk = struct.pack("<4sIHHIIHH", b"fmt ", 16, 1, channels, sample_rate, byte_rate, block_align, 16)
    data_chunk = struct.pack("<4sI", b"data", len(pcm)) + pcm
    riff = struct.pack("<4sI4s", b"RIFF", 4 + len(fmt_chunk) + len(data_chunk), b"WAVE")
    return riff + fmt_chunk + data_chunk


def make_float32_wav(samples: list[float], sample_rate: int = 16000) -> bytes:
    raw = struct.pack(f"<{len(samples)}f", *samples)
    fmt_chunk = struct.pack("<4sIHHIIHH", b"fmt ", 16, 3, 1, sample_rate, sample_rate * 4, 4, 32)
    data_chunk = struct.pack("<4sI", b"data", len(raw)) + raw
    riff = struct.pack("<4sI4s", b"RIFF", 4 + len(fmt_chunk) + len(data_chunk), b"WAVE")
    return riff + fmt_chunk + data_chunk


class FakeJevAdapter:
    """Subclass using the adapter's real request/response routing with a deterministic stub decision engine."""

    def __init__(self, mod):
        self.mod = mod
        self.calls = []
        inst = mod.QwenAudioJevAdapter.__new__(mod.QwenAudioJevAdapter)
        inst.variant = "qwen-audio-3.1-jev-tiny"

        def fake_decode(raw: bytes, fmt: str):
            samples, sr = mod.decode_wav_pcm_floats(raw)
            return samples, len(samples) / float(sr)

        def fake_run(*, task, question_id, question, criteria, waveforms, audio_roles, score_values=None):
            self.calls.append((task, question_id, question, criteria, len(waveforms), audio_roles, score_values))
            if task == "choice":
                names = list(criteria.keys())
                probs = {n: (0.9 if idx == 0 else 0.1 / max(1, len(names) - 1)) for idx, n in enumerate(names)}
                return {"type": "choice", "choice": names[0], "decision": names[0], "confidence": 0.9, "probabilities": probs}, 140, 42.5
            if task == "noul":
                return {"type": "noul", "noul": 0.95, "decision": "true", "confidence": 0.95}, 150, 38.2
            levels = list(criteria)
            probs = {str(i): (1.0 if i == len(levels) - 1 else 0.0) for i in range(len(levels))}
            ans = {"type": "score", "score": float(len(levels) - 1), "legend": {str(i): v for i, v in enumerate(levels)}, "probabilities": probs, "confidence": 1.0}
            if score_values:
                ans["mapped_score"] = float(score_values[-1])
            return ans, 160, 40.0

        inst._decode_audio = fake_decode
        inst._run_single_decision = fake_run
        self.inst = inst


class QwenAudioJevAdapterTest(unittest.TestCase):
    def setUp(self):
        self.mod = load("qwen_audio_jev_adapter")
        self.serve = load("gpuworks_serve")

    def test_catalog_bundles_match_tested_sources(self):
        expected = {
            "gpuworks_serve.py": (HERE / "gpuworks_serve.py").read_bytes(),
            "qwen_audio_jev_adapter.py": (HERE / "qwen_audio_jev_adapter.py").read_bytes(),
        }
        for model_id in ("funaudiollm/qwen-audio-3.1-jev-tiny", "funaudiollm/qwen-audio-3.1-jev"):
            model_dir = ROOT / "internal/server/inferencecatalog/seed/catalog/models" / model_id
            bundle_path = model_dir / "assets/gpuworks-qwen-audio-jev-runtime.tar.gz"
            self.assertTrue(bundle_path.is_file(), f"missing runtime bundle for {model_id}")
            raw = bundle_path.read_bytes()
            digest = hashlib.sha256(raw).hexdigest()
            self.assertIn(f"sha256: {digest}", (model_dir / "model.yaml").read_text(encoding="utf-8"))
            with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as tf:
                members = {m.name: tf.extractfile(m).read() for m in tf.getmembers()}
            self.assertEqual(members, expected)

    def test_verify_checkpoint_module_hashes_rejects_mismatch_or_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            hashes = {}
            for name in ("configuration_jev.py", "audio_jev.py", "modeling_jev.py"):
                body = f"# {name}\n".encode("utf-8")
                (root / name).write_bytes(body)
                hashes[name] = hashlib.sha256(body).hexdigest()

            verified = self.mod.verify_checkpoint_module_hashes(root, hashes)
            self.assertEqual(set(verified.keys()), {"configuration_jev", "audio_jev", "modeling_jev"})

            with self.assertRaises(ValueError):
                self.mod.verify_checkpoint_module_hashes(root, None)

            bad = dict(hashes)
            bad["modeling_jev.py"] = "0" * 64
            with self.assertRaises(RuntimeError):
                self.mod.verify_checkpoint_module_hashes(root, bad)

    def test_decode_wav_pcm16_and_float32(self):
        wav16 = make_pcm16_wav([0, 16384, -16384, 32767], sample_rate=16000)
        samples, sr = self.mod.decode_wav_pcm_floats(wav16)
        self.assertEqual(sr, 16000)
        self.assertEqual(len(samples), 4)
        self.assertAlmostEqual(samples[1], 0.5, places=3)

        wav32 = make_float32_wav([0.0, 0.25, -0.5], sample_rate=8000)
        samples32, sr32 = self.mod.decode_wav_pcm_floats(wav32)
        self.assertEqual(sr32, 8000)
        self.assertAlmostEqual(samples32[2], -0.5, places=5)

    def test_parse_chat_prompt_variants(self):
        c = self.mod.parse_chat_prompt("这段音频里的乐器属于贝斯、吉他、键盘，还是人声？", 1)
        self.assertEqual(c["task"], "choice")
        self.assertEqual(list(c["criteria"].keys()), ["贝斯", "吉他", "键盘", "人声"])

        n = self.mod.parse_chat_prompt("这两段录音来自同一位说话人吗？", 2)
        self.assertEqual(n["task"], "noul")
        self.assertEqual(n["audio_roles"], ["reference", "comparison"])

        s = self.mod.parse_chat_prompt("请按 1 到 5 分评估这段语音的听感质量", 1)
        self.assertEqual(s["task"], "score")
        self.assertEqual(s["score_values"], [1, 2, 3, 4, 5])

        j = self.mod.parse_chat_prompt('{"task":"choice","question":"What?","criteria":["a","b"]}', 1)
        self.assertEqual(j["task"], "choice")
        self.assertEqual(list(j["criteria"].keys()), ["a", "b"])

    def test_systemone_and_chat_endpoints_through_gpuworks_serve(self):
        fake = FakeJevAdapter(self.mod)
        state = self.serve.RuntimeState("qwen-audio-3.1-jev-tiny", ["openai.chat", "systemone.decide"], 4, 30)
        state.adapter = fake.inst
        state.status = "ready"
        server = ThreadingHTTPServer(("127.0.0.1", 0), self.serve.make_handler(state, 16 << 20))
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            wav_b64 = base64.b64encode(make_pcm16_wav([0] * 1600)).decode()

            # 1. /v1/systemone
            req = urllib.request.Request(
                f"http://127.0.0.1:{port}/v1/systemone",
                data=json.dumps({
                    "model": "qwen-audio-3.1-jev-tiny",
                    "state": "speaker check",
                    "audios": [f"data:audio/wav;base64,{wav_b64}", f"data:audio/wav;base64,{wav_b64}"],
                    "questions": {"same": {"type": "noul", "instructions": "Same speaker?"}},
                }).encode(),
                headers={"Content-Type": "application/json"},
            )
            with urllib.request.urlopen(req, timeout=10) as r:
                body = json.loads(r.read().decode())
            self.assertAlmostEqual(body["answers"]["same"]["noul"], 0.95)
            self.assertEqual(body["usage"], {"input_tokens": 150, "output_tokens": 1})

            # 2. /v1/chat/completions stream=True (SSE via unmodified gpuworks_serve.py)
            req2 = urllib.request.Request(
                f"http://127.0.0.1:{port}/v1/chat/completions",
                data=json.dumps({
                    "model": "qwen-audio-3.1-jev-tiny",
                    "stream": True,
                    "messages": [{
                        "role": "user",
                        "content": [
                            {"type": "text", "text": "这段声音是贝斯、吉他，还是人声？"},
                            {"type": "input_audio", "input_audio": {"data": wav_b64, "format": "wav"}},
                        ],
                    }],
                }).encode(),
                headers={"Content-Type": "application/json"},
            )
            with urllib.request.urlopen(req2, timeout=10) as r:
                sse = r.read().decode()
            self.assertIn("data: [DONE]", sse)
            first_line = next(line[6:] for line in sse.splitlines() if line.startswith("data: ") and "[DONE]" not in line)
            chunk = json.loads(first_line)
            self.assertEqual(chunk["object"], "chat.completion.chunk")
            self.assertIn("贝斯", chunk["choices"][0]["delta"]["content"])

            # 3. Bad /v1/systemone request missing audios -> HTTP 400
            bad = urllib.request.Request(
                f"http://127.0.0.1:{port}/v1/systemone",
                data=json.dumps({"state": "x", "questions": {"q": {"type": "noul", "instructions": "ok?"}}}).encode(),
                headers={"Content-Type": "application/json"},
            )
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                urllib.request.urlopen(bad, timeout=10)
            self.assertEqual(ctx.exception.code, 400)
        finally:
            server.shutdown()
            server.server_close()
            state.close()


if __name__ == "__main__":
    unittest.main()
