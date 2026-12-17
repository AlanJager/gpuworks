# HGGC / PPU SGLang 0.5.23 Reliability Fixes & Regression Suite

This directory packages production-hardening fixes for Ali PPU (HGGC) SGLang
0.5.23 runner images (verified on both `gpuworks-runner:hggc13.0-sglang0.5.23-r1`
and `ZW-M890P` SGLang `0.5.23` images) together with zero-dependency,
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

- **Fix 1 (`engram.py`, ON by default):** Accounts for reclaimable cgroup file cache (`inactive_file` on cgroup v2, `total_inactive_file` on cgroup v1, capped at cgroup limit), drops stale checkpoint page cache on rank 0 BEFORE the final OOM check (auto-skipped when `MemAvailable >= 2.5× nbytes`), coordinates rank-0 OOM/registration errors across the TP group to prevent `group.barrier()` deadlocks, pre-faults `memfd` in 64 MiB chunks on rank 0 when RAM is tight, and sets `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=auto` (rank-consistent static `MemTotal`/cgroup check: serializes `cudaHostRegister` on tight-RAM hosts `< 4× nbytes` and auto-parallelizes on large-RAM hosts `>= 4× nbytes`).
- **Fix 2 — Lossless Full-Vocabulary v4.1 (`V4-1`, ON by default, set `=0` to opt out, 0 Hardcoded Token Bans):**
  - **Fix 2A (`deepseek_v4.py`):** `SGLANG_DSV4_SAFE_FINAL_NORM=1` (FP32 final RMSNorm) + decoupled opt-in `SGLANG_DSV4_SAFE_NORM_BCAST=0` (set `=1` to also broadcast at `self.norm` for non-CP/non-DP `DECODE`/`TARGET_VERIFY`).
  - **Fix 2B (`logits_processor.py`):**
    - `SGLANG_LOGITS_SYNC_HIDDEN=1` (default ON, independent of `SGLANG_DSV4_SAFE_NORM_BCAST`): universal Rank-0 hidden-state broadcast right before `_compute_lm_head()` (after `layernorm_sp` / CP / DP gather — covers `DECODE`, DSPARK `TARGET_VERIFY`, `DRAFT_EXTEND_V2`, `EXTEND`).
    - `SGLANG_DISABLE_MULTIMEM_LOGITS_AG=1` (default ON): disables `MultimemAllGatherer(skip_entry_sync=True)` → standard PCCL `all_gather`.
    - `SGLANG_FORCE_FP32_LM_HEAD=0` (opt-in, fixed `use_mm_out_dtype=False` bypass — not needed with `V4-1`).
    - `SGLANG_DEBUG_057_PROBE=0` (opt-in, rank-consistent collective cadence via `_debug_057_probe_count`).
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
1. **Offline & Py3.6 AST:** `make test-runner-image-scripts` (all unit & behavioral gates PASS).
2. **2K `c=8` Multi-Round Functional (`bench_2k_c8_regression.py`):** Run with `none` and `386` — require `empty_total_hits=0`, `first_bad_round=None`, `avg_out_tok` within ±5% of baseline, `16/16` 6dp CSV rows, and `0` non-digit MCP fields.
3. **057 Long-Context Stress (`repro_057.py`):** `N=200`, `c=8` + bare `/generate` — require `0/200` hits and `0` errors.
4. **Throughput & DSPARK (`sglang.benchmark.serving` offline GSP `c=8`):** DSPARK ON, output `>= 340 tok/s` (vs `348.82` baseline), DSPARK accept `>= 3.1`, mean TPOT `<= 22 ms`.

## 4. Migrated Round 4–10 `ZW-M890P` Non-Breaking Enhancements (L2 HiCache + 1214/1215 Ready)

All additions below are strictly **additive, device-keyed, and `--allow-missing` safe**, leaving `PPU-ZW810E`, `sglang 0.5.13`, and other models completely untouched:

1. **Multi-DP `engram.py` `posix_fadvise` Spinlock Livelock Guard & Auto-Parallel Host Register (Fix 1B):**
   - When multiple DP replicas initialize CPU Engram simultaneously on large-RAM hosts (`1.5–2.0 TiB`), concurrent `os.posix_fadvise(POSIX_FADV_DONTNEED)` calls contend inside kernel `__invalidate_mapping_pages` (`71.6%` spinlock), and hardcoded `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=1` serializes `cudaHostRegister` across 8 ranks (`~16 min`).
   - Fix 1 now skips `drop_page_cache` + manual pre-fault when `MemAvailable >= 2.5 * nbytes` (`SGLANG_ENGRAM_FORCE_DROP_CACHE=1` to override) and defaults `SGLANG_ENGRAM_SERIAL_HOST_REGISTER=auto` (rank-consistent static `MemTotal`/cgroup check: serial on `< 4× nbytes`, parallel on `>= 4× nbytes`).
2. **Device-Keyed `ZW-M890P` 28-Shape FP8 GEMM Autotune Configs (`gemm-configs-zw-m890p/`):**
   - Installed into `sglang/kernels/ops/gemm/configs/` when present (`--allow-missing` skips cleanly on older trees). Every file is strictly keyed on `device_name=ZW-M890P` (`1.3×–6.36×` kernel speedup on `sm_89`, zero effect on `ZW810E`).
3. **Live `8× Ali ZW-M890P` Round 10 Verification (`DP=8 + EP=8 + DP-LM-Head + L2 DRAM HiCache Default ON`):**
   - Warm boot: **`643.5 s` (`10.72 min`)** (`~560 GiB` pinned L2 DRAM HiCache via `--hicache-ratio 1.0 --hicache-write-policy write_back --hicache-io-backend direct`, `712 GiB` RAM free on `1.5 TiB` host).
   - Final correctness gate: `repro_057 N=100` **`0/100` (`rank4_sig=0`)**, `2K c=8 (386)` **`24/24 OK` (`0` bad chars, `16/16` decimal/MCP)**, parallel `get_weather` tool calls **`2/2` PASS**, `thinking: true/false` PASS.
   - Throughput: `c=1` **`200.2–214.4 tok/s` (`3.5 ms` TPOT)**, `c=64` OASST-matched dialogue **`3,319.7 tok/s` (`13.3 ms` TPOT)**, `c=2048 o=2048` **`24,921–25,226 sustained / 33,650–34,075 peak tok/s`** (`35×` higher cluster ceiling vs stock `TP=8` saturation at `~703 tok/s`).
   - Live KV Prefix Cache Hit Rate sweep (`4K → 256, c=256`): `0%` hit `2,879 out / 50,010 total` → `50%` hit `4,267 out / 74,040 total` → **`90%` hit `5,900 out / 102,510 total tok/s` (`2.05×`, `-62%` TTFT, `-73%` P99 ITL)**.
4. **`DeepSeek-V4.1-Flash-1214 / 1215` Day-0 Compatibility:** `1214 / 1215` shares the identical `config.json` with `1017`; keep `SGLANG_CACHE_DIR` (`deep_gemm`, `triton`, `inductor`, `tilelang`, `flashinfer`) and ALINPU `rtccache` (`PPU0010` / `PPU0015`) additive (content-addressed by arch, kernel signature, and sharded shapes) so topology changes (`TP` / `DP` / `EP`) auto-rebuild missing kernels cleanly without wiping.

## 5. `r5` / `r6` Additions — 1M-Context Prefill OOM Fix & `1214/1215` Track B `[32, 32]` FP8 Acceleration

> **Tag note:** `hggc13.0-sglang0.5.23-r5` was already published externally (`sha256:68d07007...`) from the earlier overlay build. Per the immutable-tag rule, the hardened `Dockerfile.sglang` build (modular installers, `hggc_sglang_fixes` `assert_requires.sh` gate, `ENTRYPOINT ["tini", "--"]`, and `bf16` pre-quantized tuple + DSpark fixes) targets **`hggc13.0-sglang0.5.23-r6`** (OCI build verified on `r1`, manifest digest `sha256:b02f861e8c213598da18c73fc989e568c63bd99cda3cd21187be591b9cb6ba5d`).

1. **Fix 3 — 1M-Context Sparse Prefill OOM Protection (`deep_select.py`, ON by default):**
   - **Root cause:** `environ.py` defaults `SGLANG_SPARSE_INDEXER_MAX_LOGITS_MB=4096` (`4 GiB` BF16 tile), and PPU's `deep_select.py` `_fallback_fp32_scores` copied the entire tile to FP32 (`+8 GiB` = `12 GiB` peak scratch), triggering CUDA OOM at `~392K` prompt tokens under `--context-length 1048576` and `MEM_FRAC=0.80`.
   - **Fix:** Row-chunk `_rank_fp32` and `_paged_fp32` in `deep_select.py` capped by `SGLANG_DEEPSELECT_FP32_CHUNK_MB` (default `256 MiB`) paired with `SGLANG_SPARSE_INDEXER_MAX_LOGITS_MB=512` in launch configs (`12 GiB → <= 768 MiB`, `16×` lower peak scratch).
   - **Regression suite (`test_long_context_oom_regression.py`):** Verified `3/3` PASS on `8× Ali ZW-M890P` (`400,008` tok `15.88 s / 25,182 tok/s`, `800,015` tok `66.52 s / 12,026 tok/s`, and full **`1,027,066` tok `99.41 s / 10,332 tok/s`** — 100% needle recall, `0` OOM).
2. **Fix 4 & 4B — Load-Time `[32, 32]` FP8 Acceleration (`fp8.py` + `dspark_draft_model.py`, opt-in via `SGLANG_PPU_BLOCK32_MODE=channelwise|bf16`, default `""`):**
   - Official `DeepSeek-V4.1-Flash-1214` uses `[32, 32]` block-FP8 on 355 non-expert dense projections, which falls back to slow `BLOCK_SIZE_K=32` Triton GEMM on PPU.
   - `SGLANG_PPU_BLOCK32_MODE=channelwise` (Track B winner) converts those 355 weights at load time to ZW-M890P tuned channelwise FP8 with zero extra VRAM (`20.6 GiB/GPU` free at `MEM_FRAC=0.76`) and dispatches DSpark `commit_kv_proj_fused` cleanly via `lin(main_x)`. (`bf16` mode is also available for lossless weight dequantization, supporting plain tensors, exact `weight_block_size`-validated `(x_q, x_scale)` tuples, and DSpark `commit_kv_proj_fused`; for strictly bit-exact activation precision without upstream FP8 pre-quantization, set `SGLANG_OPT_FUSED_Q_A_RMSNORM_QUANT=0`.)
   - **Live `8× Ali ZW-M890P` Track B (`1214`) results:** `dial_c1` **`196.9 tok/s`** (`+18.5%` vs Track A), `dial_c16` **`1,489.9`**, `dial_c256` **`6,711.8` (Peak `16,915`)**, `long_209k` **`18,432 tok/s/card`** (`+49.1%` vs `1214` baseline), `gsp_c2048_o2048` **`24,641.5 sustained / 34,366 peak tok/s`** (`accept_len=4.98`), with `0/100` `repro_057`, `16/16` decimal/MCP, and `2/2` parallel tool calls.

## 6. Live `8× Ali PPU-ZW810E` (`sm_80`, `DeepSeek-V4.1-Flash-1214`) No-Regression, Speedup & Cache Auto-Rebuild Verification

Verified `gpuworks-runner:hggc13.0-sglang0.5.23-r5` on an `8× Ali PPU-ZW810E` (`96 GiB/card`, `sm_80`, 2.0 TiB RAM, GPUWorks `dsv41-ppu-sm80` `A8W4` MoE + `BF16` dense hooks, NFS-backed `DeepSeek-V4.1-Flash-1214`):

| Config (`8× PPU-ZW810E`, `1214`) | Boot Time | `c=1` | `c=8` | `c=16` | `c=64` (Internal Peak) | Correctness Gate |
|---|---:|---:|---:|---:|---:|---|
| `hggc-r1` (`TP=8, EP=8`, GPUWorks baseline) | `~20+ min` | `147–151 tok/s` | `408–461 tok/s` | `488–598 tok/s` | — | Baseline |
| `hggc-r5` (`TP=8, EP=8`, stock `r1` env vars) | `~25 min` (before `auto` fix) | **`159.1 tok/s`** | **`604.1 tok/s`** | **`836.2 tok/s`** | `1,429.9` (`1,818.4`) | `24/24` 2K `c=8`, `0/40` `repro_057`, `2/2` tools |
| **`hggc-r5` (`TP=8, EP=8` + `auto` Engram + 5 graph flags + `bs=64`)** | **`6.55 min` (`393 s`, `143 s` load)** | `153.8–217.2` (peak) | `592.4 tok/s` | **`963.7 tok/s`** (`+15.2%`) | **`1,572.9` (`2,042.4 tok/s` peak, `+12.3%`)** | **`24/24` 2K `c=8` (`issue_count: 0`), `2/2` tools, `thinking` PASS** |
| `hggc-r5` (`DP=8, EP=8 + DeepEP`, same cache dir) | **`5.55 min` (`333 s`)** | `6.1 tok/s` | `35.0 tok/s` | `77.7 tok/s` | `285.5` (`c=128`: `520.1`) | `2/2` tools, `thinking` PASS (slower due to `sm_80` DeepEP masked `A8W4` padding) |

- **810E Startup Findings:** Switching `SGLANG_ENGRAM_SERIAL_HOST_REGISTER` default to `auto` + enabling host `THP shmem_enabled=advise` cut `810E` Engram init from `~21 min` to `~2.4–3.5 min` (total boot `~5.5–6.5 min`). Keep `SGLANG_ENABLE_WEIGHT_LOADER_V2` OFF on NFS-mounted checkpoints (V2 random mmap faults across 8 ranks take `14m41s` vs `~2.4 min` sequential loader).
- **Automatic Additive Cache Rebuild Verified Live (`TP=8 -> DP=8 -> TP=8_OPT` on shared cache dir):** Switching parallelism and runtime graph flags without wiping cache appended only missing kernels (`deep_gemm: 72 -> 74`, `triton: 461 -> 479 -> 506 -> 524`, `inductor: 22`, `rtccache/PPU0010: 28`), with zero stale-cache errors.

