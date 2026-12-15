"""Offline tests for HGGC/PPU SGLang 0.5.23 fixes and Python 3.6+ repro suite.

Runs without PyTorch or PPU hardware, following build/runner-images test conventions.
"""

import ast
import json
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent
FIX_DIR = ROOT / "hggc" / "sglang-fixes"
INSTALLER = FIX_DIR / "install_hggc_sglang_fixes.py"
REPRO = FIX_DIR / "repro_057.py"
BENCH_2K = FIX_DIR / "bench_2k_c8_regression.py"

ENGRAM_R1 = """\
import mmap
import os
import numpy as np
import torch


def _drop_page_cache_once(reason: str) -> None:
    pass


def _registered_device_ptr(ptr: int) -> int:
    return ptr


class _HostTable:
    def __init__(self, layout: str, nbytes: int, name: str, group):
        self.layout = layout
        self.nbytes = nbytes
        self.group = group
        if layout == "shared":
            self.fd = self._open_shared_fd(nbytes, name)
            self.mm = mmap.mmap(self.fd, nbytes, flags=mmap.MAP_SHARED, prot=mmap.PROT_READ | mmap.PROT_WRITE)
        else:
            self.fd = None
            self.mm = mmap.mmap(-1, nbytes, flags=mmap.MAP_PRIVATE | mmap.MAP_ANONYMOUS, prot=mmap.PROT_READ | mmap.PROT_WRITE)
        self.bytes = torch.frombuffer(self.mm, dtype=torch.uint8)
        if layout == "per_rank":
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            np.frombuffer(self.mm, dtype=np.uint8)[:: mmap.PAGESIZE] = 0
        if layout == "shared":
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
        err = torch.cuda.cudart().cudaHostRegister(self.bytes.data_ptr(), nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")
        self.device_ptr = _registered_device_ptr(self.bytes.data_ptr())

    def _open_shared_fd(self, nbytes: int, name: str) -> int:
        if self.group.rank_in_group == 0:
            fd = os.memfd_create(name, 0)
            os.ftruncate(fd, nbytes)
            return fd
        return 0
"""

ENGRAM_PER_NODE = ENGRAM_R1.replace(
    'if layout == "per_rank":', "if not per_node:"
).replace(
    'if layout == "shared":\n            # Every rank',
    "if per_node:\n            # Every rank",
)

DEEPSEEK_V4 = """\
class DeepSeekV4Model:
    def forward(self, hidden_states):
        if self.hc_pre_from_prev_sublayer:
            hidden_states = hidden_states
        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        hidden_states = self.norm(hidden_states)
        return hidden_states
"""

LOGITS_PROCESSOR = """\
class LogitsProcessor:
    def __init__(self, config):
        self.config = config
        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )

    def _get_logits(self, hidden_states, lm_head, logits_metadata, embedding_bias=None, lora_batch_layout=None, logits_buffer=None):
        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )
        return logits

    def _compute_lm_head(self, hidden_states, lm_head, embedding_bias=None):
        if hasattr(lm_head, "weight"):
            if use_mm_out_dtype and (
                self.use_fp32_lm_head or self.use_fp32_lm_head_output
            ):
                logits = hidden_states
            else:
                logits = hidden_states
        else:
            if self.use_fp32_lm_head:
                logits = hidden_states
            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        return logits

    def _gather_dp_attn_hidden_states(self, hidden_states, logits_metadata):
        return hidden_states, hidden_states
"""


class HggcSglangFixesTest(unittest.TestCase):
    def _write_tree(self, root: Path, engram_src: str) -> None:
        files = {
            "srt/layers/engram.py": engram_src,
            "srt/models/deepseek_v4.py": DEEPSEEK_V4,
            "srt/layers/logits_processor.py": LOGITS_PROCESSOR,
        }
        for rel, content in files.items():
            p = root / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(content, encoding="utf-8")

    def _run_installer(self, target: Path, allow_missing: bool = False) -> subprocess.CompletedProcess:
        cmd = [sys.executable, str(INSTALLER), "--target", str(target)]
        if allow_missing:
            cmd.append("--allow-missing")
        return subprocess.run(cmd, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True)

    def test_patches_hggc_r1_variant_and_is_idempotent(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            self._run_installer(root)
            engram = (root / "srt/layers/engram.py").read_text(encoding="utf-8")
            dsv4 = (root / "srt/models/deepseek_v4.py").read_text(encoding="utf-8")
            lp = (root / "srt/layers/logits_processor.py").read_text(encoding="utf-8")
            self.assertIn("[GPUWORKS-HGGC-FIX1]", engram)
            self.assertIn("_hggc_available_host_mem_bytes", engram)
            self.assertIn("_hggc_register_host_table", engram)
            self.assertIn("nbytes * 2.5", engram)
            self.assertIn("SGLANG_ENGRAM_FORCE_DROP_CACHE", engram)
            self.assertIn("[GPUWORKS-HGGC-V4-NORM]", dsv4)
            self.assertIn("is_decode_or_idle", dsv4)
            self.assertIn("is_target_verify", dsv4)
            self.assertIn("get_parallel()", dsv4)
            self.assertNotIn("get_tensor_model_parallel_group", dsv4)
            self.assertIn("torch.distributed.broadcast", dsv4)
            self.assertIn("[GPUWORKS-HGGC-V4-LOGITS]", lp)
            self.assertIn("SGLANG_LOGITS_SYNC_HIDDEN", lp)
            self.assertIn("SGLANG_DISABLE_MULTIMEM_LOGITS_AG", lp)
            self.assertIn("SGLANG_FORCE_FP32_LM_HEAD", lp)
            self.assertIn("_force_true_fp32_lm_head_057", lp)
            self.assertNotIn("_shard_std_guard_057", lp)
            self.assertNotIn("69086,23951,32223,123,124,125", lp)
            # Re-run to verify idempotency
            res2 = self._run_installer(root)
            self.assertIn("[SKIP]", res2.stdout)

    def test_patches_per_node_variant(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_PER_NODE)
            self._run_installer(root)
            engram = (root / "srt/layers/engram.py").read_text(encoding="utf-8")
            self.assertIn("is_shared=per_node", engram)

    def test_allow_missing_skips_older_sglang_cleanly(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            (root / "srt/layers").mkdir(parents=True)
            (root / "srt/layers/logits_processor.py").write_text("class LogitsProcessor:\n    pass\n", encoding="utf-8")
            res = self._run_installer(root, allow_missing=True)
            self.assertIn("[SKIP]", res.stdout)

    def test_installs_zw_m890p_gemm_configs_strictly_device_keyed(self):
        src_dir = FIX_DIR / "gemm-configs-zw-m890p"
        self.assertTrue(src_dir.is_dir(), "Missing bundled ZW-M890P GEMM configs directory")
        bundled = sorted(src_dir.glob("*.json"))
        self.assertEqual(len(bundled), 28)
        for cfg in bundled:
            self.assertIn("device_name=ZW-M890P", cfg.name)
            parsed = json.loads(cfg.read_text(encoding="utf-8"))
            self.assertIsInstance(parsed, dict)
            self.assertGreater(len(parsed), 0)
            bm = re.search(r"block_shape=\[(\d+),\s*(\d+)\]", cfg.name)
            if bm:
                group_k = int(bm.group(2))
                for m_key, params in parsed.items():
                    bk = int(params["BLOCK_SIZE_K"])
                    self.assertLessEqual(
                        bk,
                        group_k,
                        f"{cfg.name} M={m_key}: BLOCK_SIZE_K={bk} > group_k={group_k} corrupts _w8a8_block_fp8_matmul scale stepping",
                    )
                    self.assertEqual(
                        group_k % bk,
                        0,
                        f"{cfg.name} M={m_key}: group_k={group_k} not divisible by BLOCK_SIZE_K={bk}",
                    )

        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            self._write_tree(root, ENGRAM_R1)
            cfg_dst = root / "kernels/ops/gemm/configs"
            cfg_dst.mkdir(parents=True)
            # Ensure pre-existing ZW810E config is untouched
            other = cfg_dst / "N=512,K=5120,device_name=PPU-ZW810E,dtype=fp8_w8a8_channelwise.json"
            other.write_text('{"sentinel": true}', encoding="utf-8")

            res = self._run_installer(root)
            self.assertIn("[INSTALLED] 28 device-keyed ZW-M890P FP8 GEMM configs", res.stdout)
            installed = sorted(cfg_dst.glob("*device_name=ZW-M890P*.json"))
            self.assertEqual(len(installed), 28)
            self.assertEqual(other.read_text(encoding="utf-8"), '{"sentinel": true}')

    def test_python36_compatibility(self):
        for script in (INSTALLER, REPRO, BENCH_2K):
            src = script.read_text(encoding="utf-8")
            tree = ast.parse(src, filename=str(script), feature_version=(3, 6))
            for node in ast.walk(tree):
                if isinstance(node, ast.Subscript) and isinstance(node.value, ast.Name):
                    self.assertNotIn(
                        node.value.id,
                        ("list", "dict", "tuple", "set", "frozenset", "type"),
                        f"PEP 585 generic in {script.name}:{node.lineno}",
                    )
                if isinstance(node, ast.ImportFrom) and node.module == "__future__":
                    for alias in node.names:
                        self.assertNotEqual(alias.name, "annotations", f"Py3.7+ future in {script.name}:{node.lineno}")


if __name__ == "__main__":
    unittest.main()
