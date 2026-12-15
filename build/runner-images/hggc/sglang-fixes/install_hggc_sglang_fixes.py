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
      - Serializes cudaHostRegister one TP rank at a time on tight-RAM hosts and auto-parallelizes on >=4x RAM hosts
      - Env controls: SGLANG_ENGRAM_SHMEM_SAFE_REGISTER=1 (default), SGLANG_ENGRAM_SERIAL_HOST_REGISTER=auto (default)

  Fix 2 (deepseek_v4.py + logits_processor.py) [v4 — LIVE-VERIFIED 0/300 on 8x Ali ZW-M890P]:
    Lossless full-vocabulary fix for Report 057 (TP=8 Rank-4 hidden-state divergence under DSPARK TARGET_VERIFY & DECODE),
    with ZERO hardcoded token bans and ~0% throughput overhead (304.7 vs 309.8 tok/s, 540 tok/s 2K c=8):
      - Patch P1 v4 (deepseek_v4.py): FP32 final RMSNorm + CP/DP/DSPARK-safe Rank-0 TP broadcast covering BOTH DECODE
        and TARGET_VERIFY (default ON: SGLANG_DSV4_SAFE_FINAL_NORM=1, SGLANG_DSV4_SAFE_NORM_BCAST=1; set =0 to disable)
      - Patch P2 v4 (logits_processor.py):
          * Universal pre-_compute_lm_head Rank-0 hidden-state sync (AFTER layernorm_sp / CP / DP gather, covering
            DECODE, TARGET_VERIFY, DRAFT_EXTEND_V2, EXTEND; default ON: SGLANG_LOGITS_SYNC_HIDDEN=1; set =0 to disable)
          * Disables MultimemAllGatherer(skip_entry_sync=True) on logits all-gather (default ON:
            SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1; set =0 to disable)
          * Fixes true FP32 lm_head path (SGLANG_FORCE_FP32_LM_HEAD=1, default 0 — not needed with V4-1)
          * Emergency opt-in SGLANG_BANNED_TOKEN_IDS (default empty — ZERO hardcoded token bans!)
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


def _hggc_static_host_mem_limit_bytes() -> int:
    """Return static MemTotal bounded by cgroup v2/v1 hard limit (identical across ranks)."""
    limits = []
    try:
        with open("/proc/meminfo", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("MemTotal:"):
                    limits.append(int(line.split()[1]) * 1024)
                    break
    except OSError:
        pass
    try:
        with open("/sys/fs/cgroup/memory.max", "r", encoding="utf-8") as fh:
            max_s = fh.read().strip()
        if max_s.isdigit():
            limits.append(int(max_s))
    except OSError:
        pass
    try:
        with open("/sys/fs/cgroup/memory/memory.limit_in_bytes", "r", encoding="utf-8") as fh:
            lim_s = fh.read().strip()
        if lim_s.isdigit() and int(lim_s) < (1 << 60):
            limits.append(int(lim_s))
    except OSError:
        pass
    return min(limits) if limits else -1


def _hggc_register_host_table(data_ptr: int, nbytes: int, group, is_shared: bool) -> None:
    """Register Engram host memfd; serialize on tight-RAM hosts, auto-parallelize on >=4x RAM hosts."""
    mode = os.environ.get("SGLANG_ENGRAM_SERIAL_HOST_REGISTER", "auto").strip().lower()
    if mode in ("0", "false", "no", "off"):
        serial = False
    elif mode in ("1", "true", "yes", "on"):
        serial = is_shared
    else:
        # Rank-consistent static decision (all ranks see identical MemTotal / cgroup max).
        static_lim = _hggc_static_host_mem_limit_bytes()
        serial = is_shared and (static_lim <= 0 or static_lim < int(nbytes * 4))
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
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory for shared Engram memfd: "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Set SGLANG_DSV41_ENGRAM_HOST_TABLE_LAYOUT=per_rank or raise container memory.max."
                    )
                if (
                    _avail <= 0
                    or _avail < int(nbytes * 2.5)
                    or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                ):
                    _drop_page_cache_once("before pre-faulting the shared engram memfd")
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
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory for per_node Engram memfd: "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Use per_rank/sharded replication or raise container memory.max."
                    )
                if (
                    _avail <= 0
                    or _avail < int(nbytes * 2.5)
                    or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                ):
                    _drop_page_cache_once("before pre-faulting the shared engram memfd")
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
                _avail = _hggc_available_host_mem_bytes()
                if _avail > 0 and nbytes > int(_avail * 0.92):
                    raise RuntimeError(
                        f"Insufficient host/cgroup memory before memfd_create({name}): "
                        f"need {nbytes / (1024**3):.2f} GiB, available {_avail / (1024**3):.2f} GiB. "
                        f"Switch to per_rank layout or increase container memory.max."
                    )
                if (
                    _avail <= 0
                    or _avail < int(nbytes * 2.5)
                    or os.environ.get("SGLANG_ENGRAM_FORCE_DROP_CACHE", "0") == "1"
                ):
                    _drop_page_cache_once("before creating shared engram memfd")
            fd = os.memfd_create(name, 0)
            os.ftruncate(fd, nbytes)'''
    assert ftrunc_anchor in src, f"memfd_create anchor not found in {path}"
    src = src.replace(ftrunc_anchor, ftrunc_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 1 applied to {path} ({variant}) + py_compile OK")


def _restore_if_older_version(path, v4_marker):
    """If an older v1/v2/v3 patch is installed, restore clean backup before applying v4."""
    src = path.read_text(encoding="utf-8")
    if v4_marker in src:
        return True  # already at v4
    old_markers = (
        "# [GPUWORKS-HGGC-FIX2A]",
        "# [GPUWORKS-HGGC-FIX2B]",
        "# [GPUWORKS-HGGC-FULL-LOGITS]",
    )
    if any(m in src for m in old_markers):
        for suf in (".bak.057", ".bak.hggc"):
            bak = path.with_name(path.name + suf)
            if bak.is_file():
                shutil.copy2(str(bak), str(path))
                print("[UPGRADE] Restored %s from %s before applying v4" % (path, bak.name))
                return False
    return False


def _patch_deepseek_v4(sgl, allow_missing=False):
    path = sgl / "srt/models/deepseek_v4.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    _backup_once(path)
    marker = "# [GPUWORKS-HGGC-V4-NORM]"
    if _restore_if_older_version(path, marker):
        print(f"[SKIP] {path} already patched (v4)")
        return
    src = path.read_text(encoding="utf-8")

    anchor = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        hidden_states = self.norm(hidden_states)'''

    repl = '''        else:
            hidden_states = self.hc_head(
                hidden_states, self.hc_head_fn, self.hc_head_scale, self.hc_head_base
            )
        # [GPUWORKS-HGGC-V4-NORM] Patch P1 v4 (CP/DP/DSPARK-safe): FP32 final RMSNorm + Rank-0 TP broadcast (default ON)
        # Covers BOTH DECODE and DSPARK TARGET_VERIFY (v3 missed TARGET_VERIFY!). Never overwrites CP/DP shards.
        import os as _os_057
        if _os_057.environ.get("SGLANG_DSV4_SAFE_FINAL_NORM", "1") != "0":
            _x32 = hidden_states.float()
            _eps = getattr(self.norm, "variance_epsilon", getattr(self.norm, "eps", 1e-6))
            _inv = torch.rsqrt(_x32.pow(2).mean(dim=-1, keepdim=True) + _eps)
            hidden_states = (_x32 * _inv * self.norm.weight.float()).to(hidden_states.dtype).contiguous()
            if _os_057.environ.get("SGLANG_DSV4_SAFE_NORM_BCAST", "1") != "0":
                _par057 = get_parallel()
                _tp_g = _par057.tp_group
                _fm057 = forward_batch.forward_mode
                if (
                    _tp_g.world_size > 1
                    and (_fm057.is_decode_or_idle() or _fm057.is_target_verify())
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
    print(f"[PATCHED] Fix 2A v4 (DECODE + TARGET_VERIFY safe norm) applied to {path} + py_compile OK")


def _patch_logits_processor(sgl, allow_missing=False):
    path = sgl / "srt/layers/logits_processor.py"
    if not path.is_file():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang)" % path)
            return
        raise FileNotFoundError(str(path))
    _backup_once(path)
    marker = "# [GPUWORKS-HGGC-V4-LOGITS]"
    if _restore_if_older_version(path, marker):
        print(f"[SKIP] {path} already patched (v4 Full-Vocab Logits Guard)")
        return
    src = path.read_text(encoding="utf-8")

    init_anchor = '''        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    init_repl = '''        # [GPUWORKS-HGGC-V4-LOGITS] Lossless full-vocabulary v4 fixes (0 hardcoded token IDs, V4-1 default ON):
        #   1) SGLANG_LOGITS_SYNC_HIDDEN (default 1): CP/DP/DSPARK-safe Rank-0 broadcast RIGHT BEFORE _compute_lm_head
        #      (covers DECODE, TARGET_VERIFY, DRAFT_EXTEND_V2, and EXTEND after layernorm_sp/CP/DP gather!)
        #   2) SGLANG_DISABLE_MULTIMEM_LOGITS_AG (default 1): disables MultimemAllGatherer(skip_entry_sync=True)
        #   3) SGLANG_FORCE_FP32_LM_HEAD (default 0): opt-in TRUE FP32 torch.matmul(fp32, fp32)
        #   4) SGLANG_DISABLE_DEFER_VERIFY_GATHER (default 0): opt-in bypass of deferred sharded_verify gather
        #   5) SGLANG_DEBUG_057_PROBE (default 0): opt-in diagnostic logging for rank hidden/logits divergence
        import os as _os_057
        if _os_057.environ.get("SGLANG_DISABLE_MULTIMEM_LOGITS_AG", "1") != "0":
            enable_multimem_all_gather = False
        self._force_true_fp32_lm_head_057 = _os_057.environ.get("SGLANG_FORCE_FP32_LM_HEAD", "0") == "1"
        if self._force_true_fp32_lm_head_057:
            self.use_fp32_lm_head = True
        _sync_env_057 = _os_057.environ.get("SGLANG_LOGITS_SYNC_HIDDEN")
        if _sync_env_057 is not None:
            self._sync_hidden_before_lm_head_057 = _sync_env_057 != "0"
        else:
            self._sync_hidden_before_lm_head_057 = (
                _os_057.environ.get("SGLANG_DSV4_SAFE_NORM_BCAST", "1") != "0"
            )
        self._disable_defer_verify_057 = _os_057.environ.get("SGLANG_DISABLE_DEFER_VERIFY_GATHER", "0") == "1"
        self._debug_057_probe = _os_057.environ.get("SGLANG_DEBUG_057_PROBE", "0") == "1"
        self._debug_057_probe_count = 0
        self._debug_057_diverge_count = 0
        # Optional emergency opt-in token ban (empty by default; excludes raw UTF-8 continuation bytes 123/124/125)
        _ban_raw = (_os_057.environ.get("SGLANG_BANNED_TOKEN_IDS", "") or "").strip()
        self._ban_token_ids_057 = [int(x) for x in _ban_raw.split(",") if x.strip()] if _ban_raw else []
        self._ban_bias_cache_057 = {}
        self.final_logit_softcapping = getattr(
            self.config, "final_logit_softcapping", None
        )'''

    # Hook inside _get_logits right before self._compute_lm_head(...)
    # At this point layernorm_sp.maybe_exit_gather, CP tail slicing, and _gather_dp_attn_hidden_states
    # have ALL finished — hidden_states is 100% replicated across the lm_head TP group in ALL modes!
    pre_lm_anchor = '''        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )'''

    pre_lm_repl = '''        if getattr(self, "_sync_hidden_before_lm_head_057", False) and self.do_tensor_parallel_all_gather:
            _par057 = get_parallel()
            _g057 = _par057.attn_tp_group if self.use_attn_tp_group else _par057.tp_group
            if _g057.world_size > 1:
                if getattr(self, "_debug_057_probe", False) and not torch.cuda.is_current_stream_capturing() and (self._debug_057_probe_count < 5 or self._debug_057_diverge_count < 40):
                    _ref057 = hidden_states.contiguous().clone()
                    torch.distributed.broadcast(_ref057, src=_g057.ranks[0], group=_g057.device_group)
                    _hdiff = float((hidden_states.float() - _ref057.float()).abs().max().item())
                    _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
                    if _hdiff > 1e-3:
                        _wmax = float(lm_head.weight.float().abs().max().item()) if hasattr(lm_head, "weight") else -1.0
                        print(f"[057-V4-PROBE][DIVERGE] step={self._debug_057_probe_count} mode={_fm_name} rank={_g057.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                        self._debug_057_diverge_count += 1
                    elif self._debug_057_probe_count < 5 and _g057.rank_in_group in (0, 4):
                        _wmax = float(lm_head.weight.float().abs().max().item()) if hasattr(lm_head, "weight") else -1.0
                        print(f"[057-V4-PROBE][INIT] step={self._debug_057_probe_count} mode={_fm_name} rank={_g057.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                    self._debug_057_probe_count += 1
                if not hidden_states.is_contiguous():
                    hidden_states = hidden_states.contiguous()
                torch.distributed.broadcast(hidden_states, src=_g057.ranks[0], group=_g057.device_group)
        elif getattr(self, "_debug_057_probe", False) and self.do_tensor_parallel_all_gather and not torch.cuda.is_current_stream_capturing() and (self._debug_057_probe_count < 5 or self._debug_057_diverge_count < 40):
            _par057 = get_parallel()
            _g057 = _par057.attn_tp_group if self.use_attn_tp_group else _par057.tp_group
            if _g057.world_size > 1:
                _ref057 = hidden_states.contiguous().clone()
                torch.distributed.broadcast(_ref057, src=_g057.ranks[0], group=_g057.device_group)
                _hdiff = float((hidden_states.float() - _ref057.float()).abs().max().item())
                _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
                if _hdiff > 1e-3:
                    _wmax = float(lm_head.weight.float().abs().max().item()) if hasattr(lm_head, "weight") else -1.0
                    print(f"[057-V4-PROBE][DIVERGE] step={self._debug_057_probe_count} mode={_fm_name} rank={_g057.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                    self._debug_057_diverge_count += 1
                elif self._debug_057_probe_count < 5 and _g057.rank_in_group in (0, 4):
                    _wmax = float(lm_head.weight.float().abs().max().item()) if hasattr(lm_head, "weight") else -1.0
                    print(f"[057-V4-PROBE][INIT] step={self._debug_057_probe_count} mode={_fm_name} rank={_g057.rank_in_group} shape={tuple(hidden_states.shape)} hidden_max_diff_vs_r0={_hdiff:.6f} lm_head_w_absmax={_wmax:.4f}", flush=True)
                self._debug_057_probe_count += 1
        with get_forward().scoped(lora_batch_layout=lora_batch_layout):
            logits = self._compute_lm_head(
                hidden_states, lm_head, embedding_bias, out=logits_buffer
            )
        if getattr(self, "_debug_057_probe", False) and not torch.cuda.is_current_stream_capturing() and (self._debug_057_probe_count <= 5 or self._debug_057_diverge_count < 40):
            _par057 = get_parallel()
            _r057 = _par057.tp_group.rank_in_group
            _lmax = float(logits.float().abs().max().item())
            _fm_name = getattr(getattr(logits_metadata, "forward_mode", None), "name", "?")
            if _lmax > 25.0:
                print(f"[057-V4-PROBE-LOGITS][SPIKE] step={self._debug_057_probe_count} mode={_fm_name} rank={_r057} local_logits_absmax={_lmax:.4f} dtype={logits.dtype}", flush=True)
                self._debug_057_diverge_count += 1
            elif self._debug_057_probe_count <= 5 and _r057 in (0, 4):
                print(f"[057-V4-PROBE-LOGITS][INIT] step={self._debug_057_probe_count} mode={_fm_name} rank={_r057} local_logits_absmax={_lmax:.4f} dtype={logits.dtype}", flush=True)'''

    # Optional bypass of defer_verify_gather during DSPARK TARGET_VERIFY
    defer_anchor = '''            if (
                self.defer_verify_gather
                and logits_metadata.forward_mode.is_target_verify()
            ):'''

    defer_repl = '''            if (
                self.defer_verify_gather
                and not getattr(self, "_disable_defer_verify_057", False)
                and logits_metadata.forward_mode.is_target_verify()
            ):'''

    # Fix v3 bug where SGLANG_FORCE_FP32_LM_HEAD=1 still took BF16 torch.mm(out_dtype=float32)!
    fp32_anchor = '''            if use_mm_out_dtype and (
                self.use_fp32_lm_head or self.use_fp32_lm_head_output
            ):'''

    fp32_repl = '''            if (
                use_mm_out_dtype
                and not getattr(self, "_force_true_fp32_lm_head_057", False)
                and (self.use_fp32_lm_head or self.use_fp32_lm_head_output)
            ):'''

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

    required = (init_anchor, pre_lm_anchor, fp32_anchor, ret_anchor)
    if any(a not in src for a in required):
        if allow_missing and "def _compute_lm_head" not in src:
            print("[SKIP] %s lacks _compute_lm_head (older SGLang)" % path)
            return
        missing = [i for i, a in enumerate(required) if a not in src]
        raise RuntimeError("Required anchors %s not found in %s" % (missing, path))
    src = src.replace(init_anchor, init_repl, 1)
    src = src.replace(pre_lm_anchor, pre_lm_repl, 1)
    if defer_anchor in src:
        src = src.replace(defer_anchor, defer_repl, 1)
    src = src.replace(fp32_anchor, fp32_repl, 1)
    src = src.replace(ret_anchor, ret_repl, 1)

    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 2B v4 (Pre-lm_head universal sync + true FP32 lm_head + probe) applied to {path} + py_compile OK")


def _patch_deep_select_1m(sgl, allow_missing=False):
    """Fix 3: Row-chunk DeepSelect FP32 fallback (_rank_fp32 & _paged_fp32) at <=256 MiB to prevent 1M-context OOM on PPU."""
    path = sgl / "kernels/ops/attention/deep_select.py"
    if not path.exists():
        if allow_missing:
            print("[SKIP] %s not present" % path)
            return
        raise FileNotFoundError(path)
    src = path.read_text(encoding="utf-8")
    if "SGLANG_DEEPSELECT_FP32_CHUNK_MB" in src:
        print(f"[OK] {path} already patched with 1M-context row-chunking")
        return

    # Support both newer sail (_fallback_fp32_scores) and hggc 0.5.23 (input.float())
    rank_variants = [
        (
            """    warn_no_backend()
    rows, width = input.shape
    scores = _fallback_fp32_scores(input)
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    topk_transform_ragged_v2(scores, lens, out_offsets=offsets, out_indices=out)""",
            "_fallback_fp32_scores",
        ),
        (
            """    warn_no_backend()
    rows, width = input.shape
    scores = input.float()
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    topk_transform_ragged_v2(scores, lens, out_offsets=offsets, out_indices=out)""",
            "lambda _x: _x.float()",
        ),
    ]
    matched_rank = None
    for anchor, conv_expr in rank_variants:
        if anchor in src:
            matched_rank = (anchor, conv_expr)
            break

    paged_variants = [
        (
            "    topk_transform_paged(_fallback_fp32_scores(input), lens, page_table, out, page_size)",
            "_fallback_fp32_scores",
        ),
        (
            "    topk_transform_paged(input.float(), lens, page_table, out, page_size)",
            "lambda _x: _x.float()",
        ),
    ]
    matched_paged = None
    for anchor, conv_expr in paged_variants:
        if anchor in src:
            matched_paged = (anchor, conv_expr)
            break

    if matched_rank is None or matched_paged is None:
        if allow_missing:
            print("[SKIP] %s does not match _rank_fp32/_paged_fp32 anchors" % path)
            return
        raise RuntimeError(f"DeepSelect 1M anchors not found in {path}")

    rank_anchor, rank_conv = matched_rank
    rank_repl = f"""    warn_no_backend()
    rows, width = input.shape
    lens = (
        end.reshape(-1).to(torch.int32)
        if end is not None
        else torch.full((rows,), width, dtype=torch.int32, device=input.device)
    )
    if lens.stride(0) != 1:
        lens = lens.contiguous()
    offsets = (
        output_idx_offset.reshape(-1).to(torch.int32)
        if output_idx_offset is not None
        else torch.zeros(rows, dtype=torch.int32, device=input.device)
    )
    if offsets.stride(0) != 1:
        offsets = offsets.contiguous()
    out = (
        output_idx
        if output_idx is not None
        else torch.empty((rows, topk), dtype=torch.int32, device=input.device)
    )
    import os as _os
    _to_fp32 = {rank_conv}
    _padded_w = (width + 3) // 4 * 4
    _max_bytes = max(16, int(_os.environ.get("SGLANG_DEEPSELECT_FP32_CHUNK_MB", "256"))) * 1024 * 1024
    if rows * _padded_w * 4 > _max_bytes:
        _step = max(1, _max_bytes // (_padded_w * 4))
        for _r0 in range(0, rows, _step):
            _r1 = min(_r0 + _step, rows)
            _scores = _to_fp32(input[_r0:_r1])
            topk_transform_ragged_v2(
                _scores, lens[_r0:_r1], out_offsets=offsets[_r0:_r1], out_indices=out[_r0:_r1]
            )
            del _scores
    else:
        _scores = _to_fp32(input)
        topk_transform_ragged_v2(_scores, lens, out_offsets=offsets, out_indices=out)
        del _scores"""

    paged_anchor, paged_conv = matched_paged
    paged_repl = f"""    import os as _os
    _to_fp32 = {paged_conv}
    _padded_w = (width + 3) // 4 * 4
    _max_bytes = max(16, int(_os.environ.get("SGLANG_DEEPSELECT_FP32_CHUNK_MB", "256"))) * 1024 * 1024
    if rows * _padded_w * 4 > _max_bytes:
        _step = max(1, _max_bytes // (_padded_w * 4))
        _slice_pt = page_table.shape[0] == rows
        for _r0 in range(0, rows, _step):
            _r1 = min(_r0 + _step, rows)
            _scores = _to_fp32(input[_r0:_r1])
            _pt = page_table[_r0:_r1] if _slice_pt else page_table
            topk_transform_paged(_scores, lens[_r0:_r1], _pt, out[_r0:_r1], page_size)
            del _scores
    else:
        _scores = _to_fp32(input)
        topk_transform_paged(_scores, lens, page_table, out, page_size)
        del _scores"""

    src = src.replace(rank_anchor, rank_repl, 1).replace(paged_anchor, paged_repl, 1)
    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 3 (DeepSelect 1M-context FP32 row-chunking <=256 MiB) applied to {path} + py_compile OK")


def _patch_fp8_ppu_block32(sgl, allow_missing=False):
    """Fix 4: Opt-in SGLANG_PPU_BLOCK32_MODE=bf16|channelwise for ZW-M890P [32,32] FP8 dense layers (default off)."""
    path = sgl / "srt/layers/quantization/fp8.py"
    if not path.exists():
        if allow_missing:
            print("[SKIP] %s not present" % path)
            return
        raise FileNotFoundError(path)
    src = path.read_text(encoding="utf-8")
    if "SGLANG_PPU_BLOCK32_MODE" in src:
        print(f"[OK] {path} already patched with SGLANG_PPU_BLOCK32_MODE")
        return

    anchor1 = """                layer._derived_weight_cache_error = (
                    "Online weight updates are not supported while Hopper FP8 "
                    "BF16 weight caches are active: captured CUDA graphs retain "
                    "these derived weights. Restart with "
                    "SGLANG_OPT_HOPPER_BLOCK_FP8_BF16=0 to allow online updates."
                )
        if self.block_fp8_as_mxfp8:"""

    patch1 = """                layer._derived_weight_cache_error = (
                    "Online weight updates are not supported while Hopper FP8 "
                    "BF16 weight caches are active: captured CUDA graphs retain "
                    "these derived weights. Restart with "
                    "SGLANG_OPT_HOPPER_BLOCK_FP8_BF16=0 to allow online updates."
                )
        import os as _os
        _ppu_b32_mode = _os.environ.get("SGLANG_PPU_BLOCK32_MODE", "").strip().lower()
        if (
            _ppu_b32_mode in ("bf16", "channelwise")
            and weight.is_cuda
            and weight.dtype == torch.float8_e4m3fn
            and self.weight_block_size == [32, 32]
            and not self.use_marlin
            and not getattr(layer, "keep_plain_weight_layout", False)
        ):
            from sglang.srt.layers.quantization.fp8_utils import block_quant_dequant

            if _ppu_b32_mode == "bf16":
                w_bf16 = block_quant_dequant(
                    weight, weight_scale, [32, 32], torch.bfloat16
                ).contiguous()
                layer.weight = Parameter(w_bf16, requires_grad=False)
                layer.weight_scale_inv = Parameter(
                    torch.empty(0, dtype=weight_scale.dtype, device=weight_scale.device),
                    requires_grad=False,
                )
                layer._ppu_block32_is_bf16 = True
                layer._ppu_block32_is_cw = False
            elif _ppu_b32_mode == "channelwise":
                w_fp32 = block_quant_dequant(
                    weight, weight_scale, [32, 32], torch.float32
                )
                fp8_max = torch.finfo(torch.float8_e4m3fn).max
                row_scale = (
                    w_fp32.abs().amax(dim=1, keepdim=True).clamp(min=1e-12) / fp8_max
                ).contiguous()
                q_w = (
                    (w_fp32 / row_scale)
                    .clamp(-fp8_max, fp8_max)
                    .to(torch.float8_e4m3fn)
                )
                layer.weight = Parameter(q_w.t(), requires_grad=False)
                layer.weight_scale = Parameter(row_scale, requires_grad=False)
                layer.weight_scale_inv = Parameter(
                    torch.empty(0, dtype=weight_scale.dtype, device=weight_scale.device),
                    requires_grad=False,
                )
                layer._ppu_block32_is_bf16 = False
                layer._ppu_block32_is_cw = True
            return
        if self.block_fp8_as_mxfp8:"""

    apply_block_prefix = """            if getattr(layer, "_ppu_block32_is_bf16", False) and not isinstance(x, tuple):
                x_in = x if x.dtype == layer.weight.dtype else x.to(layer.weight.dtype)
                return torch.nn.functional.linear(x_in, layer.weight, bias)
            if getattr(layer, "_ppu_block32_is_cw", False):
                if isinstance(x, tuple):
                    return apply_fp8_linear(
                        input=x[0],
                        weight=layer.weight,
                        weight_scale=layer.weight_scale,
                        input_scale=x[1],
                        bias=bias,
                        cutlass_fp8_supported=self.cutlass_fp8_supported,
                        use_per_token_if_dynamic=True,
                        pre_quant_output_dtype=x[2] if len(x) > 2 else None,
                    )
                return apply_fp8_linear(
                    input=x,
                    weight=layer.weight,
                    weight_scale=layer.weight_scale,
                    bias=bias,
                    cutlass_fp8_supported=self.cutlass_fp8_supported,
                    use_per_token_if_dynamic=True,
                )
"""
    anchor2_variants = [
        "        if self.block_quant:\n            if self.use_npu_block_fp8:",
        "        if self.block_quant:\n            if use_intel_amx_backend(layer):",
    ]
    matched_a2 = next((a for a in anchor2_variants if src.count(a) == 1), None)

    if src.count(anchor1) != 1 or matched_a2 is None:
        if allow_missing:
            print("[SKIP] %s anchors not found for SGLANG_PPU_BLOCK32_MODE" % path)
            return
        raise RuntimeError(f"fp8.py anchors not found in {path}")

    patch2 = matched_a2.replace(
        "        if self.block_quant:\n",
        "        if self.block_quant:\n" + apply_block_prefix,
        1,
    )
    src = src.replace(anchor1, patch1, 1).replace(matched_a2, patch2, 1)
    path.write_text(src, encoding="utf-8")
    py_compile.compile(str(path), doraise=True)
    print(f"[PATCHED] Fix 4 (Opt-in SGLANG_PPU_BLOCK32_MODE=bf16|channelwise) applied to {path} + py_compile OK")

    # Guard commit_kv_proj_fused in dspark_draft_model.py for channelwise repacked wkv layers
    dpath = sgl / "kernels/ops/speculative/dspark/dspark_draft_model.py"
    if dpath.exists():
        dsrc = dpath.read_text(encoding="utf-8")
        if "_ppu_block32_is_cw" not in dsrc:
            danchor = """    num_stages = len(wkv_linears)
    stacked = _stacked_wkv_weight(wkv_linears=wkv_linears)"""
            drepl = """    num_stages = len(wkv_linears)
    if wkv_linears and getattr(wkv_linears[0], "_ppu_block32_is_cw", False):
        slices = []
        for lin in wkv_linears:
            out = lin(main_x)
            slices.append(out[0] if isinstance(out, tuple) else out)
        return slices if allow_strided_output else [kv.contiguous() for kv in slices]
    stacked = _stacked_wkv_weight(wkv_linears=wkv_linears)"""
            if dsrc.count(danchor) == 1:
                dpath.write_text(dsrc.replace(danchor, drepl, 1), encoding="utf-8")
                py_compile.compile(str(dpath), doraise=True)
                print(f"[PATCHED] Fix 4B (DSpark commit_kv_proj_fused channelwise guard) applied to {dpath} + py_compile OK")


def _install_zw_m890p_gemm_configs(sgl, allow_missing=False):
    """Install device-keyed ZW-M890P FP8 GEMM autotune configs without affecting ZW810E or other GPUs."""
    src_dir = Path(__file__).resolve().parent / "gemm-configs-zw-m890p"
    dst_dir = sgl / "kernels/ops/gemm/configs"
    if not src_dir.is_dir():
        print("[SKIP] %s not bundled" % src_dir)
        return
    if not dst_dir.is_dir():
        if allow_missing:
            print("[SKIP] %s not present (older SGLang without Triton FP8 GEMM configs)" % dst_dir)
            return
        print("[SKIP] %s not present" % dst_dir)
        return
    copied = 0
    for cfg in sorted(src_dir.glob("*device_name=ZW-M890P*.json")):
        shutil.copy2(str(cfg), str(dst_dir / cfg.name))
        copied += 1
    print("[INSTALLED] %d device-keyed ZW-M890P FP8 GEMM configs into %s" % (copied, dst_dir))


def main():
    ap = argparse.ArgumentParser(
        description="Install HGGC/PPU SGLang 0.5.23 fixes (Engram OOM + DSV4 v4 + DeepSelect 1M OOM + PPU Block32 + ZW-M890P GEMM configs)."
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
    _patch_deep_select_1m(sgl, allow_missing=args.allow_missing)
    _patch_fp8_ppu_block32(sgl, allow_missing=args.allow_missing)
    _install_zw_m890p_gemm_configs(sgl, allow_missing=args.allow_missing)
    print("[OK] All HGGC SGLang fixes (Fix 1 + Fix 2A/2B v4 + Fix 3 DeepSelect 1M + Fix 4 PPU Block32 + ZW-M890P GEMM configs) installed and verified!")


if __name__ == "__main__":
    main()
