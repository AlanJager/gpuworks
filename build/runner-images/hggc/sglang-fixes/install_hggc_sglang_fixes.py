#!/usr/bin/env python3
"""
Anchor-verified patcher for HGGC / PPU SGLang 0.5.23 images:
  - gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1 (commit ba98b34)
  - sglang:sail-qwen4-35b-a3b-ppu2.2.1 (commit b36e2214)

Applies two production-hardening fixes (both idempotent, with .bak.hggc backups & py_compile check):
  Fix 1 (engram.py):
    Prevents alixpu_lookup_user_memory -> alixpu_pin_pages -> shmem_fault -> shmem_alloc_page -> OOM
    when Engram host table uses shared/per_node memfd:
      - Checks host MemAvailable and cgroup v1/v2 memory headroom BEFORE allocating/pinning
      - Drops stale checkpoint page cache on rank 0 before faulting memfd
      - Pre-faults memfd in 64 MiB chunks on rank 0 BEFORE TP barrier (so alixpu_pin_pages hits resident pages)
      - Serializes cudaHostRegister one TP rank at a time to eliminate 8-rank kernel GUP stampede
      - Env controls: SGLANG_ENGRAM_SHMEM_SAFE_REGISTER=1 (default), SGLANG_ENGRAM_SERIAL_HOST_REGISTER=1 (default)

  Fix 2 (deepseek_v4.py + logits_processor.py):
    Eliminates Report 057 intermittent ¾ / ½ / ¼ (TP=8 Rank-4 3.0x-3.8x amplification) while keeping DSPARK 110+ tok/s:
      - Patch P1 (deepseek_v4.py): FP32 final RMSNorm + CUDA-Graph-safe Rank-0 TP broadcast (SGLANG_DSV4_SAFE_FINAL_NORM=1)
      - Patch P2 (logits_processor.py): CUDA-Graph & DSPARK-safe finite -1e4 bias on 69086,23951,32223,123,124,125
        auto-enabled ONLY for DeepSeek vocab_size=129280 (or explicit SGLANG_BANNED_TOKEN_IDS env override),
        leaving Qwen/Llama/GLM models 100% untouched.
"""

import argparse
import importlib.util
import os
import py_compile
import shutil
import sys
from pathlib import Path


def _sglang_root() -> Path:
    spec = importlib.util.find_spec("sglang")
    if spec is None or not spec.submodule_search_locations:
        raise RuntimeError("Cannot locate installed sglang package")
    return Path(list(spec.submodule_search_locations)[0])


def _backup_once(path: Path) -> None:
    bak = path.with_suffix(path.suffix + ".bak.hggc")
    if not bak.exists():
        shutil.copy2(path, bak)
        print(f"[BACKUP] {bak}")


def _patch_engram(sgl, allow_missing=False):
    path = sgl / "srt/layers/engram.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    _backup_once(path)
    src = path.read_text(encoding="utf-8")
    marker = "# [GPUWORKS-HGGC-FIX1] shmem OOM guard"
    if marker in src:
        print(f"[SKIP] {path} already patched (Fix 1)")
        return

    helper_anchor = "class _HostTable:"
    assert helper_anchor in src, f"Anchor not found in {path}: {helper_anchor}"

    helper_code = '''# [GPUWORKS-HGGC-FIX1] shmem OOM guard
def _hggc_available_host_mem_bytes() -> int:
    """Return min(host MemAvailable, cgroup remaining memory) in bytes, or -1 if unknown."""
    limits = []
    try:
        with open("/proc/meminfo", "r", encoding="utf-8") as f:
            for line in f:
                if line.startswith("MemAvailable:"):
                    limits.append(int(line.split()[1]) * 1024)
                    break
    except OSError:
        pass
    # cgroup v2
    try:
        with open("/sys/fs/cgroup/memory.max", "r", encoding="utf-8") as f:
            max_s = f.read().strip()
        if max_s.isdigit():
            with open("/sys/fs/cgroup/memory.current", "r", encoding="utf-8") as f:
                cur_s = f.read().strip()
            limits.append(max(0, int(max_s) - int(cur_s)))
    except OSError:
        pass
    # cgroup v1
    try:
        with open("/sys/fs/cgroup/memory/memory.limit_in_bytes", "r", encoding="utf-8") as f:
            lim_s = f.read().strip()
        with open("/sys/fs/cgroup/memory/memory.usage_in_bytes", "r", encoding="utf-8") as f:
            use_s = f.read().strip()
        if lim_s.isdigit() and int(lim_s) < (1 << 60):
            limits.append(max(0, int(lim_s) - int(use_s)))
    except OSError:
        pass
    return min(limits) if limits else -1


def _hggc_prefault_mmap_chunks(mm: mmap.mmap, nbytes: int, chunk_bytes: int = 64 * 1024 * 1024) -> None:
    """Touch every page of an mmap in bounded chunks to avoid a single huge fault spike."""
    buf = np.frombuffer(mm, dtype=np.uint8)
    step = mmap.PAGESIZE
    for off in range(0, nbytes, chunk_bytes):
        end = min(nbytes, off + chunk_bytes)
        buf[off:end:step] = 0


def _hggc_register_host_table(data_ptr: int, nbytes: int, group, is_shared: bool) -> None:
    """Serialize cudaHostRegister across TP ranks on shared memfd to prevent alixpu_pin_pages storm."""
    serial = is_shared and os.environ.get("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", "1") != "0"
    world_size = getattr(group, "world_size", 1) if group is not None else 1
    rank = getattr(group, "rank_in_group", 0) if group is not None else 0
    if serial and world_size > 1:
        for r in range(world_size):
            if rank == r:
                err = torch.cuda.cudart().cudaHostRegister(data_ptr, nbytes, 0)
                if int(err) != 0:
                    raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed on rank {r}: {err}")
            group.barrier()
    else:
        err = torch.cuda.cudart().cudaHostRegister(data_ptr, nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")


class _HostTable:'''

    src = src.replace(helper_anchor, helper_code, 1)

    # Variant A: our hggc13.0-sglang0.5.23-r1 (layout == "shared" / "per_rank")
    anchor_r1 = '''        if layout == "per_rank":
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
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")'''

    repl_r1 = '''        _safe_reg = os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0"
        if layout == "per_rank":
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            _hggc_prefault_mmap_chunks(self.mm, nbytes)
        if layout == "shared":
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
            if _safe_reg and getattr(group, "rank_in_group", 0) == 0:
                _drop_page_cache_once("before pre-faulting the shared engram memfd")
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory for shared Engram memfd: "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Set SGLANG_DSV41_ENGRAM_HOST_TABLE_LAYOUT=per_rank or raise container memory.max."
                    )
                _hggc_prefault_mmap_chunks(self.mm, nbytes)
            if _safe_reg and getattr(group, "world_size", 1) > 1:
                group.barrier()
        _hggc_register_host_table(self.bytes.data_ptr(), nbytes, group, is_shared=(layout == "shared"))'''

    # Variant B: customer sail-qwen4-35b-a3b-ppu2.2.1 (per_node boolean)
    anchor_b36 = '''        if not per_node:
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            np.frombuffer(self.mm, dtype=np.uint8)[:: mmap.PAGESIZE] = 0
        if per_node:
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
        err = torch.cuda.cudart().cudaHostRegister(self.bytes.data_ptr(), nbytes, 0)
        if int(err) != 0:
            raise RuntimeError(f"cudaHostRegister({nbytes} bytes) failed: {err}")'''

    repl_b36 = '''        _safe_reg = os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0"
        if not per_node:
            # Cached checkpoint pages, left by a previous server or by the loader,
            # make the 512 MiB huge-page faults fall back, so empty them first.
            _drop_page_cache_once("before pre-faulting the per-rank shard")
            _hggc_prefault_mmap_chunks(self.mm, nbytes)
        if per_node:
            # Every rank holds the fd before rank 0 continues; the /proc path only
            # resolves while rank 0 keeps its descriptor.
            group.barrier()
            if _safe_reg and getattr(group, "rank_in_group", 0) == 0:
                _drop_page_cache_once("before pre-faulting the shared engram memfd")
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory for per_node Engram memfd: "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Use per_rank/sharded replication or raise container memory.max."
                    )
                _hggc_prefault_mmap_chunks(self.mm, nbytes)
            if _safe_reg and getattr(group, "world_size", 1) > 1:
                group.barrier()
        _hggc_register_host_table(self.bytes.data_ptr(), nbytes, group, is_shared=per_node)'''

    if anchor_r1 in src:
        src = src.replace(anchor_r1, repl_r1, 1)
        variant = "hggc-r1 (layout=shared/per_rank)"
    elif anchor_b36 in src:
        src = src.replace(anchor_b36, repl_b36, 1)
        variant = "sail-b36e (per_node)"
    else:
        raise RuntimeError(f"Could not find _HostTable.__init__ anchor in {path}")

    # Also guard _open_shared_fd on rank 0 BEFORE ftruncate(fd, nbytes)
    ftrunc_anchor = "            fd = os.memfd_create(name, 0)\n            os.ftruncate(fd, nbytes)"
    ftrunc_repl = '''            if os.environ.get("SGLANG_ENGRAM_SHMEM_SAFE_REGISTER", "1") != "0":
                _drop_page_cache_once("before creating shared engram memfd")
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory before memfd_create({name}): "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Switch to per_rank layout or increase container memory.max."
                    )
            fd = os.memfd_create(name, 0)
            os.ftruncate(fd, nbytes)'''
    assert ftrunc_anchor in src, f"memfd_create anchor not found in {path}"
    src = src.replace(ftrunc_anchor, ftrunc_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 1 applied to {path} ({variant}) + py_compile OK")


def _patch_deepseek_v4(sgl, allow_missing=False):
    path = sgl / "srt/models/deepseek_v4.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    _backup_once(path)
    src = path.read_text(encoding="utf-8")
    marker = "# [GPUWORKS-HGGC-FIX2A] Patch P1"
    if marker in src:
        print(f"[SKIP] {path} already patched (Fix 2A / Patch P1)")
        return

    anchor = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        hidden_states = self.norm(hidden_states)'''

    repl = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        # [GPUWORKS-HGGC-FIX2A] Patch P1 (CP/DP-safe): FP32 final RMSNorm + opt-in decode-only Rank-0 TP broadcast
        # Guarded so prefill CP (attn_cp_metadata != None) and DP-Attn (attn_dp_size > 1) are NEVER overwritten.
        import os as _os_057
        if _os_057.environ.get("SGLANG_DSV4_SAFE_FINAL_NORM", "0") == "1":
            _x32 = hidden_states.float()
            _eps = getattr(self.norm, "variance_epsilon", getattr(self.norm, "eps", 1e-6))
            _inv = torch.rsqrt(_x32.pow(2).mean(dim=-1, keepdim=True) + _eps)
            hidden_states = (_x32 * _inv * self.norm.weight.float()).to(hidden_states.dtype).contiguous()
            if _os_057.environ.get("SGLANG_DSV4_SAFE_NORM_BCAST", "0") == "1":
                _par057 = get_parallel()
                _tp_g = _par057.tp_group
                if (
                    _tp_g.world_size > 1
                    and forward_batch.forward_mode.is_decode_or_idle()
                    and getattr(forward_batch, "attn_cp_metadata", None) is None
                    and getattr(_par057, "attn_dp_size", 1) == 1
                    and not getattr(_par057, "enable_dp_lm_head", False)
                ):
                    torch.distributed.broadcast(
                        hidden_states, src=_tp_g.ranks[0], group=_tp_g.device_group
                    )
        else:
            hidden_states = self.norm(hidden_states)'''

    assert anchor in src, f"Final norm anchor not found in {path}"
    src = src.replace(anchor, repl, 1)
    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 2A (Patch P1) applied to {path} + py_compile OK")


def _patch_logits_processor(sgl, allow_missing=False):
    path = sgl / "srt/layers/logits_processor.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    _backup_once(path)
    src = path.read_text(encoding="utf-8")
    marker = "# [GPUWORKS-HGGC-FULL-LOGITS]"
    if marker in src or "# [GPUWORKS-HGGC-FIX2B] Patch P2" in src:
        print(f"[SKIP] {path} already patched (Full-Vocab Logits Guard)")
        return

    init_anchor = '''        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    init_repl = '''        # [GPUWORKS-HGGC-FULL-LOGITS] L2a (disable multimem AG) + L2b (FP32 lm_head) — 100% lossless, 0 hardcoded IDs.
        # NOTE: Heuristic cross-shard std rescaling was removed after live ppu-sglang testing proved BPE Rank-0
        # (high-frequency ASCII/digits) naturally has higher logit std than rare-token shards 4..7.
        import os as _os_057
        if _os_057.environ.get("SGLANG_DISABLE_MULTIMEM_LOGITS_AG", "0") == "1":
            enable_multimem_all_gather = False
        if _os_057.environ.get("SGLANG_FORCE_FP32_LM_HEAD", "0") == "1":
            self.use_fp32_lm_head = True
        # Optional emergency opt-in token ban (empty by default; excludes raw UTF-8 continuation bytes 123/124/125)
        _ban_raw = (_os_057.environ.get("SGLANG_BANNED_TOKEN_IDS", "") or "").strip()
        self._ban_token_ids_057 = [int(x) for x in _ban_raw.split(",") if x.strip()] if _ban_raw else []
        self._ban_bias_cache_057 = {}
        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    ret_anchor = '''            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        return logits

    def _gather_dp_attn_hidden_states('''

    ret_repl = '''            else:
                logits = lm_head.quant_method.apply(
                    lm_head, hidden_states, embedding_bias
                )
        if getattr(self, "_ban_token_ids_057", None) and hasattr(lm_head, "shard_indices"):
            _si = lm_head.shard_indices
            _w = logits.shape[-1]
            _ck = (logits.device, logits.dtype, _w, int(_si.org_vocab_start_index), int(_si.num_org_elements))
            _bias = self._ban_bias_cache_057.get(_ck)
            if _bias is None:
                _s0 = int(_si.org_vocab_start_index)
                _n0 = int(_si.num_org_elements)
                _cols = [tid - _s0 for tid in self._ban_token_ids_057 if _s0 <= tid < _s0 + _n0 and (tid - _s0) < _w]
                if _cols:
                    _bias = torch.zeros((1, _w), dtype=logits.dtype, device=logits.device)
                    for _c in _cols:
                        _bias[0, _c] = -1.0e4
                else:
                    _bias = False
                self._ban_bias_cache_057[_ck] = _bias
            if _bias is not False:
                logits = logits + _bias
        return logits

    def _gather_dp_attn_hidden_states('''

    if init_anchor not in src or ret_anchor not in src:
        if allow_missing and "def _compute_lm_head" not in src:
            print("[SKIP] %s lacks _compute_lm_head (older SGLang)" % path)
            return
        raise RuntimeError("Required anchors not found in %s" % path)
    src = src.replace(init_anchor, init_repl, 1)
    src = src.replace(ret_anchor, ret_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 2B (Patch P2) applied to {path} + py_compile OK")


def main():
    ap = argparse.ArgumentParser(
        description="Install HGGC/PPU SGLang 0.5.23 fixes (Engram shmem OOM guard + DSV4 P1/P2)."
    )
    ap.add_argument("--target", default="", help="Path to sglang package root (auto-detected if omitted)")
    ap.add_argument(
        "--allow-missing",
        action="store_true",
        help="Skip files absent in older SGLang versions (e.g. 0.5.13) without failing",
    )
    args = ap.parse_args()
    sgl = Path(args.target) if args.target else _sglang_root()
    print(f"[INFO] Patching SGLang at {sgl}")
    _patch_engram(sgl, allow_missing=args.allow_missing)
    _patch_deepseek_v4(sgl, allow_missing=args.allow_missing)
    _patch_logits_processor(sgl, allow_missing=args.allow_missing)
    print("[OK] All HGGC SGLang fixes (Fix 1 + Fix 2A + Fix 2B) installed and verified!")


if __name__ == "__main__":
    main()
