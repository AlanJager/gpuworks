# DeepSeek-V4.1-Flash

Sources: the [SGLang cookbook](https://docs.sglang.io/cookbook/autoregressive/DeepSeek/DeepSeek-V4_1)
and the [vLLM-Ascend DeepSeek-V4.1-Flash guide](https://docs.vllm.ai/projects/ascend/en/latest/tutorials/models/DeepSeek-V4.1-Flash.html).
The NVIDIA profiles use 8 H200/H20 or 4 B200/B300/GB300 GPUs. The mixed FP8/FP4 checkpoint
occupies about 510.3 GB on disk; allow additional VRAM, host RAM and download space.
They require the dedicated dev-dsv41 image. Hopper and Blackwell use different kernels.

The 96 GB and 141 GB H20 variants share the 8-GPU profile; admission uses the
capacity reported by the node. H20 matching and resource admission have offline
coverage, but H20 inference has not been validated on hardware.

The Ascend A3 profile uses `Eco-Tech/DeepSeek-V4.1-Flash-w8a8` (about 797.6 GB) on one
64 GB × 16-logical-device server with DP4 × TP4. Engram tables stay in host memory and
the default context is 150K. The profile declares 512 GiB of `/dev/shm` and
`memlock_unlimited` so both shared Engram tables can be registered and pinned. Because
the checkpoint nearly fills the node's HBM, it allows up to 36,000 seconds for readiness.

Upstream marks the NVIDIA recipes verified. This platform measured the 4× B200 profile
(below); 8× H200 has not been measured. On 2026-10-23 the A3 profile passed platform
health, `/v1/models` and a real chat request on 16× 910C with native Docker. That result
does not extend to runveil.

AMD, Hygon, PPU and Apple are outside this template's coverage.

## Measured (4× B200, TP4, DSPARK, 2026-10-19)

Vast container node, runveil runtime. Chat, thinking mode (`chat_template_kwargs.thinking=true`) and tool calls passed; single stream ~258 tok/s over 964 output tokens, TTFT 0.49 s through the gateway, DSPARK accept length 2.0–3.7; ~21 minutes from start to ready (JIT kernel compile). No multi-concurrency run yet; 8× H200 not measured.

## Ali PPU ZW-M890P High-Performance (`8× 144 GiB`, DP8+EP8 + DSPARK + L2 HiCache + 1M Context)

`fp8-sglang-ppu-m890p-dp8-dspark-1m` targets a single node with 8 × 144 GiB Ali PPU ZW-M890P (`sm_89`, >= 1 TiB host RAM recommended for 189 GiB host Engram tables + L2 DRAM HiCache) running `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r5`.

Key optimizations enabled by default:
- **Track B load-time channelwise FP8 (`SGLANG_PPU_BLOCK32_MODE=channelwise`)**: converts the 355 non-expert `[32, 32]` block-FP8 linear projections at load time into device-tuned ZW-M890P channelwise FP8 with zero extra HBM (`20.6 GiB/GPU` free at `--mem-fraction-static 0.76`) and zero offline weight conversion (`SGLANG_PPU_BLOCK32_MODE=bf16` is also available for bit-exact lossless mode).
- **1M-context sparse prefill OOM protection**: `SGLANG_SPARSE_INDEXER_MAX_LOGITS_MB=512` + `SGLANG_DEEPSELECT_FP32_CHUNK_MB=256` caps `deep_select.py` peak scratch from `12 GiB` to `<= 768 MiB`, passing `400K` (`15.88 s`, `25,182 tok/s`), `800K` (`66.52 s`, `12,026 tok/s`), and full `1,027,066`-token (`99.41 s`, `10,332 tok/s`) needle-in-a-haystack probes with zero OOM.
- **v4 lossless full-vocabulary `lm_head` sync**: eliminates intermittent TP=8 Rank-4 fraction (`¾/½/¼`) and MCP non-digit errors (`0/100` `repro_057`, `16/16` decimal/MCP, `2/2` parallel tool calls, `thinking=true/false` verified).

Measured on 2026-12-15 (8 × Ali ZW-M890P 144 GiB, Driver `2.2.1`, 1.5 TiB RAM, `DeepSeek-V4.1-Flash-1214`):

| Workload | Output Throughput | Peak / Total | Median TTFT | Median TPOT | P99 ITL |
| --- | ---: | ---: | ---: | ---: | ---: |
| Dialogue `~280→785` (`c=1`) | **196.9 tok/s** | Peak 309 | 172.8 ms | 4.43 ms | 12.94 ms |
| Dialogue `~280→785` (`c=16`) | **1,489.9 tok/s** | Peak 2,730 | 232.5 ms | 7.07 ms | 29.14 ms |
| Dialogue `~280→785` (`c=64`) | **3,084.9 tok/s** | Peak 7,295 | 302.4 ms | 14.92 ms | 64.97 ms |
| Dialogue `~280→785` (`c=256`) | **6,711.8 tok/s** | Peak 16,915 | 842.2 ms | 27.98 ms | 112.81 ms |
| Random `4K→512` (`c=64`) | **1,821.3 tok/s** | Total 16,414 | 617.1 ms | 27.57 ms | 133.61 ms |
| Long prefill `209.5K→64` (0% hit) | — | **18,432 tok/s/card** | 10.34 s (mean) | 15.90 ms | 18.97 ms |
| GSP `2K→256` (`c=2048`) | **11,347.5 tok/s** | Total 110,010 / Peak 31,862 | 7.89 s | 96.04 ms | 566.21 ms |
| GSP `192→2048` (`c=2048`, 8.39M out, accept 4.98) | **24,641.5 tok/s** | **Peak 34,366** | 3.01 s | 61.04 ms | 212.55 ms |

### Low-TTFT / Long-Context Interactive Profile: `fp8-sglang-ppu-m890p-tp8-cp8-dspark-1m` (TP8+EP8 + Prefill CP8, No DP)

- Designed for interactive / agentic / coding multi-turn traffic (`c <= 32–64`, `32K–1M` contexts, `scenario: balanced`), combining 8-GPU parallel `Prefill CP=8` + a single unified Radix prefix cache (eliminating DP=8's `7/8` cross-rank prefix misses) with `--prefill-decode-interval 4 --chunked-prefill-size 32768`.
- On a 100-request real long-context production replay (`c=8`, prompt `p90=66.4K / max=737.3K`, cold KV start) vs `DP=8 (PDI=4, C=32K)`: wall time **`564.4 s → 103.9 s` (`5.43×` faster)**, **TTFT `p50` `15.27 s → 1.27 s` (`12.0×` lower)**, **TTFT `p90` `73.07 s → 10.19 s` (`7.17×` lower)**, **TTFT `p99` `244.62 s → 22.60 s` (`10.83×` lower)**, real-workload per-request decode `p50` **`45.9 → 83.8 tok/s` (`1.83×` faster)**; pure cold `917K` prefill **`18.42 s` (`49,772 tok/s`, `4.72×` faster)** with mixed `MAX_FREEZE = 1.01 s` (`74×` lower than `DP=8 PDI=0`'s `74.6 s`).
- For ultra-high-concurrency short/medium-context serving (`c = 64–2048`), use `fp8-sglang-ppu-m890p-dp8-dspark-1m` (now also configured with `--prefill-decode-interval 4 --chunked-prefill-size 32768`, cutting mixed freeze from `74.6 s` to `912 ms`).
