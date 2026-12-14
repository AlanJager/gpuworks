# HGGC / PPU SGLang 0.5.23 Reliability Fixes & Regression Suite

This directory packages production-hardening fixes for Ali PPU (HGGC) SGLang
0.5.23 runner images (verified on both `gpuworks-runner:hggc13.0-sglang0.5.23-r1`
and `0.5.23+qwen4` / `ZW-M890P` images) together with zero-dependency,
Python 3.6+ reproduction and 2K `c=8` regression suites.

## Fixes Included (`install_hggc_sglang_fixes.py`)

### Fix 1 — Engram Host Table `shmem_alloc_page` OOM Guard (`sglang/srt/layers/engram.py`)

**Symptom / Kernel Stack**:
```text
alixpu_lookup_user_memory -> alixpu_pin_pages -> get_user_pages(FOLL_WRITE)
  -> shmem_fault -> shmem_alloc_page -> out_of_memory -> oom_kill_process
```

**Root Cause**:
Under `shared` / `per_node` Engram host-table layout (backed by `os.memfd_create`
+ `ftruncate` + `mmap(MAP_SHARED)`), SGLang skips checkpoint page-cache dropping
and pre-faulting, then all TP ranks concurrently call `cudaHostRegister` right
after `group.barrier()`. Because the `memfd` pages are sparse holes until faulted,
`alixpu_pin_pages` triggers an 8-rank `shmem_alloc_page` burst of pinned,
non-swappable pages while stale checkpoint page cache is still resident.

**Fix** (enabled by default; opt-out via `SGLANG_ENGRAM_SHMEM_SAFE_REGISTER=0` /
`SGLANG_ENGRAM_SERIAL_HOST_REGISTER=0`):
1. Drops stale checkpoint page cache on rank 0 before allocating/faulting `memfd`.
2. Checks both host `MemAvailable` and cgroup v1/v2 remaining memory before
   `ftruncate` / pre-fault and raises a clear `RuntimeError` instead of triggering
   Linux `oom_kill_process`.
3. Pre-faults `memfd` in bounded 64 MiB chunks on rank 0 before the TP barrier so
   `alixpu_pin_pages` hits already-resident pages.
4. Serializes `cudaHostRegister` one TP rank at a time to prevent an 8-rank kernel
   GUP stampede.

> Note: When host RAM is tight or `shmem_enabled` THP is disabled, setting
> `SGLANG_DSV41_ENGRAM_HOST_TABLE_LAYOUT=per_rank` (as used in the Hygon BW DTK
> template `w4a8-sglang-hygon-bw-dp8-dspark`) switches to sharded anonymous
> mappings and avoids `shmem_fault` entirely.

### Fix 2 — Lossless Full-Vocabulary DeepSeek-V4/V4.1 Controls (Opt-In, Zero Hardcoded Token IDs)

Provides clean, lossless runtime controls for diagnosing and mitigating TP=8
cross-rank magnitude divergence (`¾ / ½ / ¼`, Rank-4 `3.0x–3.8x` amplification)
without corrupting Prefill Context Parallelism (`CP=8`), DP-Attention, or CJK
UTF-8 byte-fallback tokens:

- **L1 (`sglang/srt/models/deepseek_v4.py`, default OFF):**
  - `SGLANG_DSV4_SAFE_FINAL_NORM=1` (`A2`): computes final `RMSNorm` in FP32.
  - `SGLANG_DSV4_SAFE_NORM_BCAST=1` (`B2`): adds a CUDA-Graph-safe TP Rank-0
    broadcast **strictly guarded to replicated decode only**
    (`forward_batch.forward_mode.is_decode_or_idle()`, `attn_cp_metadata is None`,
    `attn_dp_size == 1`, `not enable_dp_lm_head`). Prefill CP=8 and DP-Attn shards
    are never overwritten.
- **L2 (`sglang/srt/layers/logits_processor.py`, default OFF):**
  - `SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1` (`L2a`): disables PPU symmetric-memory
    `MultimemAllGatherer(skip_entry_sync=True)` and uses standard PCCL `all_gather`.
  - `SGLANG_FORCE_FP32_LM_HEAD=1` (`L2b`): computes `lm_head` in FP32 instead of
    BF16 `acblasLt`.
  - Optional emergency symptom mask `SGLANG_BANNED_TOKEN_IDS` (empty by default;
    never includes raw UTF-8 continuation bytes `123/124/125`).

## Live Verification Summary (`8× Ali PPU-ZW810E`, `TP=8`, `EP=8`, `CP=8`, `CUDA Graph`)

Tested on `DeepSeek-V4-Flash` across 6 consecutive cold/warm rounds (`34`
requests covering `max_tokens=386`, unspecified `max_tokens`, `c=8`, and `c=1`):

- `L1_B2 + L2a` (`SGLANG_DSV4_SAFE_FINAL_NORM=1 SGLANG_DSV4_SAFE_NORM_BCAST=1 SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1`):
  - `14/14` exact 6-decimal CSV outputs (`248` tokens, `0` truncation)
  - `12/12` exact strict numeric MCP `tool_calls` (all 6 fields JSON numbers)
  - `0` empty outputs (`R1 -> R6`), `0` bad/control characters
  - Warm `c=8`: `164.2 tok/s` (`+12.9%` vs `145.5 tok/s` stock baseline)

## Reproduction & 2K `c=8` Regression Suites (Python 3.6+)

```bash
# 1. Long-context 057 stress & release gate (N=200, exits 0 only on 0 hits & 0 errors)
python3 repro_057.py \
  --base-url http://127.0.0.1:30000 --model deepseek-v4-flash \
  --mode all --num-requests 200 --concurrency 8 --sys-repeats 260 \
  --json-out /tmp/repro_gate200.json

# 2. 2K c=8 multi-round decimal precision, output-length & MCP numeric regression
python3 bench_2k_c8_regression.py http://127.0.0.1:30000 GATE_UNSPEC deepseek-v4-flash 8 24 none
python3 bench_2k_c8_regression.py http://127.0.0.1:30000 GATE_386 deepseek-v4-flash 8 24 386
```

## Installing Into an Existing HGGC SGLang Container

```bash
python3 build/runner-images/hggc/sglang-fixes/install_hggc_sglang_fixes.py
```
