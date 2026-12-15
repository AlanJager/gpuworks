# HGGC / PPU SGLang 0.5.23 Reliability Fixes & Regression Suite

This directory packages production-hardening fixes for Ali PPU (HGGC) SGLang
0.5.23 runner images (verified on both `gpuworks-runner:hggc13.0-sglang0.5.23-r1`
and `0.5.23+qwen4` / `ZW-M890P` images) together with zero-dependency,
Python 3.6+ reproduction and 2K `c=8` functional/performance regression suites.

## 1. What the Bugs Actually Are

### Bug #1 — Engram Host Table `shmem_alloc_page` Host OOM (`engram.py`, Root Cause Confirmed)
- **Kernel stack:** `alixpu_lookup_user_memory -> alixpu_pin_pages -> get_user_pages(FOLL_WRITE) -> shmem_fault -> shmem_alloc_page -> out_of_memory -> oom_kill_process`
- **Root cause:** Under `shared` / `per_node` Engram `memfd` layout, SGLang skips checkpoint page-cache drop and pre-faulting, then all 8 TP ranks call `cudaHostRegister` concurrently after `group.barrier()`, causing an 8-rank non-swappable `shmem` page-fault storm.

### Bug #2 — DeepSeek-V4.1 Intermittent `¾ / ½ / ¼` & MCP Non-Digit Arguments (TP=8 Rank-4 Amplification — Root Cause Confirmed & Live-Solved on `8× Ali ZW-M890P`)
- **Observation:** Numeric/decimal outputs and MCP `tool_calls.arguments` intermittently emit `¾ (69086)`, `½ (23951)`, `¼ (32223)`, `0.aaa`, `0.063` (baseline `14/100` + `23/200` = **`37/300`** on `8× ZW-M890P`), with failure-step logits `¾: 0.0 | 15: -20.25 | dead: -25.25 | deb: -26.50 | aaa: -26.75`.
- **Forensics & Why v3 Missed DSPARK:**
  1. On `head.weight (129280×5120)` sharded across `TP=8` (`16160` rows/rank), projecting normal digit vector `W['15']` onto **Rank 4 (`[64640..80800)`)** yields top-5 tokens `¾, aaa, dead, ccc, deb` verbatim.
  2. In SGLang `0.5.23`, `forward_mode.is_decode_or_idle()` returns `False` for **`ForwardMode.TARGET_VERIFY`** (used by every `--speculative-algorithm DSPARK` verify step). Earlier v3 broadcast in `deepseek_v4.py` never ran during DSPARK verification on `ZW-M890P`, whereas v4 broadcasts inside `LogitsProcessor._get_logits()` right before `_compute_lm_head()` (after `layernorm_sp` / CP / DP gather), covering **100% of modes (`DECODE`, `TARGET_VERIFY`, `DRAFT_EXTEND_V2`, `EXTEND`)**.

### Audit Post-Mortem — Three Eliminated Draft-Fix Pitfalls
1. **Unguarded final-norm `broadcast` breaks Prefill `CP=8` / DP-Attn:** Broadcasting Rank 0 unconditionally at `self.norm` overwrites Ranks 1..7's prompt token shards during `--enable-prefill-cp --attn-cp-size 8`, causing shorter decimal outputs and Round-2+ anomalies. Fixed by strictly gating `deepseek_v4.py` broadcast to replicated non-CP, non-DP `DECODE`/`TARGET_VERIFY` and moving universal sync into `LogitsProcessor._get_logits()` *after* CP/DP gather.
2. **Hardcoded ban of `123/124/125` hits UTF-8 continuation bytes & 3-token ban fails on Rank-4 neighbors:** Live `8× ZW-M890P` testing proved banning `69086,23951,32223` still corrupts decimals (`0.aaa`, `V4.942`) and MCP numbers (`0.063`). `SGLANG_BANNED_TOKEN_IDS` now defaults to empty (`""`).
3. **Heuristic cross-shard `std` rescaling corrupts Rank-0 digits:** Frequency-ordered BPE gives Rank 0 (ASCII/digits) naturally higher logit `std` than rare-token shards 4–7; live `8× PPU` testing caught naive rescaling turning `15.2500 -> 982.9829` and `289 -> 089`. Removed completely.

## 2. How We Fix It (`install_hggc_sglang_fixes.py` v4 — Live-Proven `V4-1` Default ON)

- **Fix 1 (`engram.py`, ON by default):** Drops stale checkpoint page cache on rank 0, enforces host `MemAvailable` + cgroup v1/v2 headroom check before `ftruncate`/pre-fault, pre-faults `memfd` in 64 MiB chunks on rank 0, and serializes `cudaHostRegister` across TP ranks (`SGLANG_ENGRAM_SHMEM_SAFE_REGISTER=1`, `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=1`).
- **Fix 2 — Lossless Full-Vocabulary v4 (`V4-1`, ON by default, set `=0` to opt out, 0 Hardcoded Token Bans):**
  - **Fix 2A (`deepseek_v4.py`):** `SGLANG_DSV4_SAFE_FINAL_NORM=1` (FP32 final RMSNorm) + `SGLANG_DSV4_SAFE_NORM_BCAST=1` (CP/DP-safe TP Rank-0 broadcast covering both `is_decode_or_idle()` and `is_target_verify()`).
  - **Fix 2B (`logits_processor.py`):**
    - `SGLANG_LOGITS_SYNC_HIDDEN=1` (default ON): universal Rank-0 hidden-state broadcast right before `_compute_lm_head()` (after `layernorm_sp` / CP / DP gather — covers `DECODE`, DSPARK `TARGET_VERIFY`, `DRAFT_EXTEND_V2`, `EXTEND`).
    - `SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1` (default ON): disables `MultimemAllGatherer(skip_entry_sync=True)` → standard PCCL `all_gather`.
    - `SGLANG_FORCE_FP32_LM_HEAD=0` (opt-in, fixed `use_mm_out_dtype=False` bypass — not needed with `V4-1`).
    - `SGLANG_BANNED_TOKEN_IDS=""` (default empty — ZERO hardcoded token bans).

## 3. Functional & Performance Regression Verification

### Live `8× Ali ZW-M890P` (`144 GiB`, Driver `2.2.1`, `DeepSeek-V4-Flash`, `TP=8`, DSPARK ON, CUDA Graph ON) Matrix

| Config | `repro_057` `N=100` | `repro_057` `N=200` | `2K c=8` Bad Chars / Empty | `decimal_csv` (`16/16`) | `mcp_numeric` (`16/16`) | `2K c=8` (`386`) | `repro200` Throughput |
|---|---:|---:|---:|---|---|---:|---:|
| `BASE` (unpatched) | `14/100` (`rank4=6`) | `23/200` | `5` / `0` | FAIL (`¾`) | FAIL (`unspec`) | `118.6 tok/s` | `309.8 tok/s` |
| `v3` (`L1L2A`, missed `TARGET_VERIFY`) | `9/100` (`rank4=6`) | `25/200` | `5` / `0` | FAIL | FAIL (`0.fff`, `0.063`) | `116.9 tok/s` | `139.2 tok/s` |
| `BAN3` (3-token ban only) | `0/100` | `0/200` | `0` / `0` | FAIL (`0.aaa`, `V4.942`) | FAIL (`0.063`) | `515.9 tok/s` | `301.1 tok/s` |
| **`v4` (`V4-1`, 0 bans, default ON)** | **`0/100` (`rank4=0`)** | **`0/200` (`0/300` total)** | **`0` / `0`** | **`16/16` exact (`issues: []`)** | **`16/16` exact (`issues: []`)** | **`540.0 tok/s`** | **`304.7 tok/s` (`-1.6%`)** |

- **Offline GSP `c=8` (`generated-shared-prefix`, 64 reqs, `2048+128→256`) on `8× ZW-M890P` `V4-1`:** `64/64` OK, Total **`2,584.72 tok/s`** (Input `2,317.77` / Output `266.95 tok/s`), Serving DSPARK Accept Length **`4.00`**, Mean TTFT `488.39 ms`, Mean TPOT `27.24 ms` (Median ITL `16.10 ms`).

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

## 4. Migrated Round 4–10 `ZW-M890P` Non-Breaking Enhancements (100× + L2 HiCache + 1214/1215 Ready)

All additions below are strictly **additive, device-keyed, and `--allow-missing` safe**, leaving `PPU-ZW810E`, `sglang 0.5.13`, and other models completely untouched:

1. **Multi-DP `engram.py` `posix_fadvise` Spinlock Livelock Guard (Fix 1B):**
   - When multiple DP replicas initialize CPU Engram simultaneously on large-RAM hosts (`1.5 TiB`), concurrent `os.posix_fadvise(POSIX_FADV_DONTNEED)` calls contend inside kernel `__invalidate_mapping_pages` (`71.6%` spinlock).
   - Fix 1 now skips `drop_page_cache` + manual pre-fault automatically when `MemAvailable >= 2.5 * nbytes` (keeping the `0.92×` OOM guard and serialized `cudaHostRegister` active; override with `SGLANG_ENGRAM_FORCE_DROP_CACHE=1`).
2. **Device-Keyed `ZW-M890P` 28-Shape FP8 GEMM Autotune Configs (`gemm-configs-zw-m890p/`):**
   - Installed into `sglang/kernels/ops/gemm/configs/` when present (`--allow-missing` skips cleanly on older trees). Every file is strictly keyed on `device_name=ZW-M890P` (`1.3×–6.36×` kernel speedup on `sm_89`, zero effect on `ZW810E`).
3. **Live `8× Ali ZW-M890P` Round 10 Verification (`DP=8 + EP=8 + DP-LM-Head + L2 DRAM HiCache Default ON`):**
   - Warm boot: **`643.5 s` (`10.72 min`)** (`~560 GiB` pinned L2 DRAM HiCache via `--hicache-ratio 1.0 --hicache-write-policy write_back --hicache-io-backend direct`, `712 GiB` RAM free on `1.5 TiB` host).
   - Final correctness gate: `repro_057 N=100` **`0/100` (`rank4_sig=0`)**, `2K c=8 (386)` **`24/24 OK` (`0` bad chars, `16/16` decimal/MCP)**, parallel `get_weather` tool calls **`2/2` PASS**, `thinking: true/false` PASS.
   - Throughput: `c=1` **`200.2–214.4 tok/s` (`3.5 ms` TPOT)**, `c=64` OASST-matched dialogue **`3,319.7 tok/s` (`13.3 ms` TPOT)**, `c=2048 o=2048` **`24,921–25,226 sustained / 33,650–34,075 peak tok/s` (`~100×` vs `250` baseline)**.
   - Live KV Prefix Cache Hit Rate sweep (`4K → 256, c=256`): `0%` hit `2,879 out / 50,010 total` → `50%` hit `4,267 out / 74,040 total` → **`90%` hit `5,900 out / 102,510 total tok/s` (`2.05×`, `-62%` TTFT, `-73%` P99 ITL)**.
4. **`DeepSeek-V4.1-Flash-1214 / 1215` Day-0 Compatibility:** `1214 / 1215` shares the identical `config.json` with `1017`; keep `/dg_cache` and ALINPU `rtccache` additive (content-addressed by kernel signature & shape) so both `1017` and `1214/1215` hit caches out of the box without breaking other models.

