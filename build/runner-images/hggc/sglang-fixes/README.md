# HGGC / PPU SGLang 0.5.23 Reliability Fixes & Regression Suite

This directory packages production-hardening fixes for Ali PPU (HGGC) SGLang
0.5.23 runner images (verified on both `gpuworks-runner:hggc13.0-sglang0.5.23-r1`
and `0.5.23+qwen4` / `ZW-M890P` images) together with zero-dependency,
Python 3.6+ reproduction and 2K `c=8` functional/performance regression suites.

## 1. What the Bugs Actually Are

### Bug #1 — Engram Host Table `shmem_alloc_page` Host OOM (`engram.py`, Root Cause Confirmed)
- **Kernel stack:** `alixpu_lookup_user_memory -> alixpu_pin_pages -> get_user_pages(FOLL_WRITE) -> shmem_fault -> shmem_alloc_page -> out_of_memory -> oom_kill_process`
- **Root cause:** Under `shared` / `per_node` Engram `memfd` layout, SGLang skips checkpoint page-cache drop and pre-faulting, then all 8 TP ranks call `cudaHostRegister` concurrently after `group.barrier()`, causing an 8-rank non-swappable `shmem` page-fault storm.

### Bug #2 — DeepSeek-V4.1 Intermittent `¾ / ½ / ¼` & MCP Non-Digit Arguments (TP=8 Rank-4 Amplification)
- **Observation:** Numeric/decimal outputs and MCP `tool_calls.arguments` intermittently emit `¾ (69086)`, `½ (23951)`, `¼ (32223)` (~`1.0–3.6e-4/tok`), with failure-step logits `¾: 0.0 | 15: -20.25 | dead: -25.25 | deb: -26.50 | aaa: -26.75`.
- **Forensics:** On `head.weight (129280×5120)` sharded across `TP=8` (`16160` rows/rank), projecting normal digit vector `W['15']` onto **Rank 4 (`[64640..80800)`)** yields top-5 tokens `¾, aaa, dead, ccc, deb` verbatim. Only a **`3.0×–3.8×` single-rank amplification** reproduces that top-5 signature. Weights, tokenizer, and ECC are ruled out.

### Audit Post-Mortem — Three Eliminated Draft-Fix Pitfalls
1. **Unguarded final-norm `broadcast` breaks Prefill `CP=8` / DP-Attn:** Broadcasting Rank 0 unconditionally at `self.norm` overwrites Ranks 1..7's prompt token shards during `--enable-prefill-cp --attn-cp-size 8`, causing shorter decimal outputs and Round-2+ anomalies. Fixed by strictly gating broadcast to replicated non-CP, non-DP decode only and using `get_parallel().tp_group`.
2. **Hardcoded ban of `123/124/125` hits UTF-8 continuation bytes:** In DeepSeek-V4's byte-level BPE, `123/124/125` are raw bytes `0xBC/0xBD/0xBE` used by CJK/fullwidth fallbacks (`，：（）０-９`), not `¼/½/¾`. Removed from defaults; `SGLANG_BANNED_TOKEN_IDS` now defaults to empty (`""`).
3. **Heuristic cross-shard `std` rescaling corrupts Rank-0 digits:** Frequency-ordered BPE gives Rank 0 (ASCII/digits) naturally higher logit `std` than rare-token shards 4–7; live `8× PPU` testing caught naive rescaling turning `15.2500 -> 982.9829` and `289 -> 089`. Removed completely.

## 2. How We Fix It (`install_hggc_sglang_fixes.py`)

- **Fix 1 (`engram.py`, ON by default):** Drops stale checkpoint page cache on rank 0, enforces host `MemAvailable` + cgroup v1/v2 headroom check before `ftruncate`/pre-fault, pre-faults `memfd` in 64 MiB chunks on rank 0, and serializes `cudaHostRegister` across TP ranks (`SGLANG_ENGRAM_SHMEM_SAFE_REGISTER=1`, `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=1`).
- **Fix 2 — Lossless Full-Vocabulary Controls (Opt-In, 0 Hardcoded Default Bans, 0 Logit Warping):**
  - **L1 (`deepseek_v4.py`):** `SGLANG_DSV4_SAFE_FINAL_NORM=1` (FP32 final RMSNorm) + `SGLANG_DSV4_SAFE_NORM_BCAST=1` (CUDA-Graph-safe TP Rank-0 broadcast strictly gated to `is_decode_or_idle() and attn_cp_metadata is None and attn_dp_size == 1 and not enable_dp_lm_head`).
  - **L2 (`logits_processor.py`):** `SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1` (disables `MultimemAllGatherer(skip_entry_sync=True)` → standard PCCL `all_gather`) and `SGLANG_FORCE_FP32_LM_HEAD=1` (FP32 `lm_head` GEMM).

## 3. Functional & Performance Regression Verification

### Live `8× Ali PPU-ZW810E` (`DeepSeek-V4-Flash`, `TP=8`, `EP=8`, `CP=8`, `CUDA Graph`) 6-Round Results
Tested across 6 consecutive cold/warm rounds (`34` requests: `max_tokens=386` cold/warm, unspecified `max_tokens`, `c=8` & `c=1`):

| Config | `decimal_csv` (`12×6dp`) | `mcp_numeric` (`6` JSON numbers) | Empty (`R1->R6`) | Bad Chars | Warm `c=8` | Warm `c=1` |
|---|---|---|---:|---:|---:|---:|
| `CLEAN_STOCK_NORM` | `14/14` (`248` tok, exact) | `11/12` (`1` hit `386` length) | `0 / 0` | `0` | `145.5 tok/s` | `31.5 tok/s` |
| **`L1_B2 + L2a` (Final Lossless)** | **`14/14` (`248` tok, exact)** | **`12/12` (`157` tok, exact)** | **`0 / 0`** | **`0`** | **`164.2 tok/s (+12.9%)`** | **`32.0 tok/s (+1.6%)`** |

### Release Acceptance Gates (Functional + Performance)
1. **Offline & Py3.6 AST:** `make test-runner-image-scripts` (`23/23` PASS).
2. **2K `c=8` Multi-Round Functional (`bench_2k_c8_regression.py`):** Run with `none` and `386` — require `empty_total_hits=0`, `first_bad_round=None`, `avg_out_tok` within ±5% of baseline, `16/16` 6dp CSV rows, and `0` non-digit MCP fields.
3. **057 Long-Context Stress (`repro_057.py`):** `N=200`, `c=8` + bare `/generate` — require `0/200` hits and `0` errors.
4. **Throughput & DSPARK (`sglang.benchmark.serving` offline GSP `c=8`):** DSPARK ON, output `>= 340 tok/s` (vs `348.82` baseline), DSPARK accept `>= 3.1`, mean TPOT `<= 22 ms`.
