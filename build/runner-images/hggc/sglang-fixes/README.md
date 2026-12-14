# HGGC / PPU SGLang 0.5.23 Reliability Fixes & Reproduction Suite

This directory packages two production-hardening fixes for Ali PPU (HGGC) SGLang
0.5.23 runner images (tested on both `gpuworks-runner:hggc13.0-sglang0.5.23-r1`
and `0.5.23+qwen4` / `ZW-M890P` images) together with a zero-dependency,
Python 3.6+ reproduction and acceptance suite.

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

### Fix 2 — DeepSeek-V4.1 Intermittent `¾ / ½ / ¼` Token Corruption (Zero Throughput Loss)

**Root Cause**:
Weight-shard analysis of `DeepSeek-V4.1-Flash` (`vocab_size=129280`, TP=8 shard
width `16160`) shows that failure-step logits (`¾: 0.0 | 15: -20.25 | dead: -25.25 |
deb: -26.50 | aaa: -26.75`) match a **TP=8 Rank-4 (`[64640..80800)`) 3.0x–3.8x
magnitude divergence** relative to Rank 0 (note: `½=23951` and `¼=32223` live on
Rank 1; IDs `123`/`124` decode to `U+FFFD`).

**Fix** (keeps DSPARK + CUDA Graph enabled at full 110+ tok/s):
- **Fix 2A (`sglang/srt/models/deepseek_v4.py`, `SGLANG_DSV4_SAFE_FINAL_NORM=1`)**:
  Computes final `RMSNorm` in FP32 and executes a CUDA-Graph-safe
  `torch.distributed.broadcast` from TP rank 0 so all TP ranks feed bit-identical
  `hidden_states` into `lm_head`.
- **Fix 2B (`sglang/srt/layers/logits_processor.py`, `SGLANG_BANNED_TOKEN_IDS`)**:
  Applies a pre-cached finite `-1e4` additive bias (no `-inf`, safe for Triton
  `sharded_verify` and CUDA Graph capture) to `69086,23951,32223,123,124,125`.
  Auto-enabled **only** when `"deepseek" in model_type` and `vocab_size == 129280`
  (or via explicit `SGLANG_BANNED_TOKEN_IDS` override), leaving Qwen/Llama/GLM
  models untouched.

## Reproduction & Acceptance (`repro_057.py`, Python 3.6+)

```bash
# 1. Baseline reproduction (~60K-char long-context numeric stress, c=8)
python3 repro_057.py \
  --base-url http://127.0.0.1:30000 --model deepseek-v4-flash \
  --mode all --num-requests 100 --concurrency 8 --sys-repeats 260 \
  --json-out /tmp/repro_baseline.json

# 2. Bare /generate bypass (excludes chat template & reasoning/tool parsers)
python3 repro_057.py \
  --base-url http://127.0.0.1:30000 --model deepseek-v4-flash \
  --mode raw --num-requests 100 --concurrency 1 --sys-repeats 260

# 3. Post-fix release gate (N=200, exits 0 only on 0 hits & 0 errors)
python3 repro_057.py \
  --base-url http://127.0.0.1:30000 --model deepseek-v4-flash \
  --mode all --num-requests 200 --concurrency 8 --sys-repeats 260 \
  --json-out /tmp/repro_gate200.json
```

## Installing Into an Existing HGGC SGLang Container

```bash
python3 build/runner-images/hggc/sglang-fixes/install_hggc_sglang_fixes.py
```
