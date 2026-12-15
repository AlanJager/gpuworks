# DeepSeek-V4.1-Flash-1214

DeepSeek's 2026-12-12 update of V4.1-Flash. The weights have exactly the same structure as [DeepSeek-V4.1-Flash-1017](../deepseek-v4.1-flash-1017/README.en.md) (identical `config.json`): 748B parameters (552B backbone + 196B Engram), 1M context, text and image input, MIT license. Compared with 1017, 1214 mainly improves agentic coding and long-horizon tasks and uses parallel tool calls to cut tool round trips. DeepSeek recommends `temperature=1.0` and `top_p=1.0`.

The weights are the original mixed FP8/FP4 checkpoint, 48 shards, 510.3 GB. The Hugging Face (`8108c1f`) and ModelScope (`71adb74`) copies have the same sizes; the template lists both.

## Recipes

| Recipe | Hardware | Notes |
| --- | --- | --- |
| `fp4-vllm-nvidia-b300-tp2` | B300 × 2 | vLLM 0.34 (`cuda13.0-vllm0.34.0-r1`): TP2, Engram tables in host memory (`--engram-config {"cpu_offload":true}`), FP8 KV, 1M context, up to 256 concurrent sequences; about 141 GiB of weights per GPU, and the placement script declares 166 GiB per GPU |
| `fp4-sglang-nvidia-b200-tp4` | B200 / B300 / GB300 × 4 | SGLang `dev-dsv41` (image `gpuworks/gpuworks-runner:cuda13.0-sglang0.5.19.dsv41.1214.20260911-r1`): the upstream Blackwell low-latency command, EP4, DSpark speculative decoding (block 5), 1M context |
| `fp4-vllm-nvidia-h200-tp4-engram-host` | H200 / H20 (141 GB) × 4 | vLLM 0.34: TP4, Engram tables in host memory, 1M context; about 79 GiB of weights per GPU. An 8-GPU machine can run two replicas |
| `fp4-sglang-nvidia-rtx-pro-6000-tp4-engram-host` | RTX PRO 6000 Blackwell (96 GB) × 4 | SGLang 1.0 nightly (`nightly-dev-20261214-42783e2d`, image `gpuworks/gpuworks-runner:cuda13.4-sglang1.0.0.dsv41.1214.20261214-r1`): EP4, Engram tables in host memory (`--engram-config {"placement":"cpu"}`), 128K context, up to 64 concurrent requests |
| `w4a8-sglang-hygon-bw-dp8-dspark` | Hygon BW1000 (64 GiB) × 8, single node | SGLang 0.5.23 (`dtk26.04-sglang0.5.23-r4`): W4A8 weights (`gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8`), 189 GiB Engram host offload, DP8+EP8 DeepEP/DeepGEMM + DSPARK block 5, 4 zero-extra-VRAM fused Triton kernels + pure single-stream graph folding, Radix prefix cache; see measurements below |
| `w4a8-sglang-ppu-810e-tp8-dspark` | T-Head PPU-ZW810E (96 GB) × 8 | SGLang 0.5.23 (`hggc13.0-sglang0.5.23-r5`): loads the official FP8/FP4 weights directly, uses the bundled SM 8.0 asset to dequantize `[32,32]` MXFP8 dense layers to BF16, convert routed experts at load time via MSE-optimal per-channel clipping to INT4 W4A8 (PPU DeepGEMM INT8×INT4), and optimize small-batch `wo_a` projections, Engram in host memory (`auto` registration), DSpark (block 5) + graph-overlap & mHC/FlashMLA sparse-prefill fusions (`--chunked-prefill-size 8192`), 13-bucket sparse decode CUDA Graphs up to `bs=256`, 256K context, ~10.27M pure-HBM KV tokens |
| `fp4-sglang-ppu-810e-tp8-1m` | T-Head PPU-ZW810E (96 GB) × 8 | Same image and official weights, keeps native MXFP4 W4A16 routed experts without speculative decoding, full 1M context, ~15.35M KV tokens |

The recipes that keep Engram in host memory need at least ~200–256 GiB of free host memory (≥ 384 GiB recommended for 8× Hygon BW1000; PPU recipes also request 256 GiB `/dev/shm` and `memlock_unlimited`). The vLLM recipes use a CUDA 13 image and need host driver 580 or newer.

## Measurements (2026-12-14, platform benchmarks)

Container nodes (RunPod / Vast, no docker, udocker runtime), server and agent on the same node, benchmark load sent from the node straight to the instance, with the model's own tokenizer. Long inputs are single-stream with natural-length output; the conversation workload is the built-in OASST multi-turn set; the random workload is 4K random input with natural-length output. Each point ran the minimum request count the platform allows, so every number is a single observation. All requests succeeded (on RTX PRO 6000, requests above 128K exceed the recipe's context, see below).

**Long-input time to first token (single stream)**

| Recipe | 33.5K | 134K | 209.5K | TPOT |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 0.46 s | 1.87 s | **3.04 s** | 4.6 ms |
| B300 × 4 · SGLang + DSpark | 1.13 s | 4.62 s | 7.28 s | 3.1 ms |
| H200 × 4 · vLLM 0.34 | 0.93 s | 3.42 s | 5.57 s | 7.2 ms |
| RTX PRO 6000 × 4 · SGLang | 2.5 s | exceeds the 128K context | exceeds the 128K context | 10.4 ms |

**Multi-turn conversation (OASST) output throughput**

| Recipe | 1 stream | 16 streams | 64 streams | 64-stream TPOT P50 |
| --- | ---: | ---: | ---: | ---: |
| B300 × 2 · vLLM 0.34 | 210 tok/s | 1,571 tok/s | **3,360 tok/s** | 17.0 ms |
| B300 × 4 · SGLang + DSpark | **294 tok/s** | 1,570 tok/s | 2,889 tok/s | 19.8 ms |
| H200 × 4 · vLLM 0.34 | 137 tok/s | 1,174 tok/s | 2,756 tok/s | 20.7 ms |
| RTX PRO 6000 × 4 · SGLang (two PIX pairs) | 90 tok/s | 494 tok/s | 1,025 tok/s | 56.6 ms |

**4K random input, 64 streams**: total throughput 35,257 tok/s on B300 × 2 vLLM, 27,456 tok/s on B300 × 4 SGLang, 23,333 tok/s on H200 × 4 vLLM.

- KV capacity: 51.2M tokens on B300 × 2 vLLM (48.9 concurrent 1M requests); 47.7M on B300 × 4 SGLang; 13.6M on H200 × 4 vLLM.
- Start to ready: about 13 minutes for B300 × 4 SGLang, 17 minutes for B300 × 2 vLLM, 30 minutes for H200 × 4 vLLM (compilation is slower under udocker), 13 minutes for RTX PRO 6000. The vLLM recipes set `VLLM_ENGINE_READY_TIMEOUT_S` to 3600.
- Choosing: on Blackwell, two-GPU vLLM has the better prefill and high-concurrency throughput, and four-GPU SGLang with DSpark is fastest for a single stream. On Hopper, use vLLM.
- RTX PRO 6000 concurrent throughput depends on the GPU interconnect topology: the table comes from a machine whose four GPUs sit in pairs behind the same PCIe switch (`nvidia-smi topo -m` shows PIX). On machines where each GPU connects to the CPU directly (NODE) or across sockets (SYS), 16 streams reached only about 190–220 tok/s. Check the topology when choosing a machine.

## Features

- Thinking: SGLang does not think by default; send `chat_template_kwargs: {"thinking": true}` to turn it on, and the reasoning comes back in `reasoning_content`. vLLM thinks by default; `{"thinking": false}` turns it off, and the reasoning comes back in the `reasoning` field.
- Tool calls: both engines use the DeepSeek-V4.1 tool parser. "What's the weather in Beijing and Shanghai right now?" returns two parallel calls in one response, and the model summarizes both results after they are filled in.

## T-Head PPU-ZW810E measurements (2026-12-15)

Measured on 8 × PPU-ZW810E (96 GiB HBM3 each, single CPU socket ICN fabric, driver 1.6.1, unified `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r5` runner) directly on the official `DeepSeek-V4.1-Flash-1214` checkpoint (warm startup ready in **6.18 min / 371 s** with `auto` Engram registration):

**Decode, concurrency, and ultra-high concurrency workloads**

| Workload | `fp4-sglang-ppu-810e-tp8-1m` (Native FP4, 1M) | `w4a8-sglang-ppu-810e-tp8-dspark` (Load-time W4A8 + DSpark, `bs=256`) |
| --- | ---: | ---: |
| Cold single-stream coding (1024 out) | 61.3 tok/s (TPOT 16.3 ms) | **199.8–201.2 tok/s (TPOT 4.97 ms, peak 220.1 tok/s, TTFT 0.19 s)** |
| Single-stream coding (thinking on) | 61.3 tok/s (TPOT 16.3 ms) | **173.8 tok/s (TPOT 5.75 ms)** |
| Hot agent code edit (B=1 / B=8 / B=32) | — | **171.7 / 754.6 (TTFT 436 ms) / 1,542.8 tok/s (E2E 1,243.9 tok/s)** |
| Code generation C=16 / C=64 (512 out) | 381.4 / — tok/s | **1,091.9 (peak 1,394.2, TPOT 13.25 ms) / 1,839.9 tok/s (peak 2,360.7, TTFT 0.83 s)** |
| High-concurrency C=256 (512 out) | — | **2,587.6 tok/s (peak 3,074.2, TTFT 2.92 s, 256/256 OK)** |
| Ultra-high concurrency C=2048 (512 out, 1.05M tok) | — | **2,448.2 tok/s sustained (peak 3,090.7, 2048/2048 HTTP 200, 0 OOM)** |
| Built-in OASST1 multi-turn (C=1 / 16 / 32 / 64, natural EOS) | — | **103.6 / 419.6 / 615.3 / 822.9 tok/s** (peak 1,019.8, C=64 TPOT P50 61.9 ms, 427/427 OK) |
| Accuracy & feature verification | Thinking, 3-city parallel tools, `carrots.jpeg` pass | **GSM8K-20 20/20 (100%)**, **NIAH 1K–256K 100% pass**, non-greedy `temp=1.0` C=16 **32/32**, `2K c=8` `decimal_csv` / `mcp_numeric` 0 bad chars, thinking, parallel tools, vision pass |

**Prefill and long-context workloads (`w4a8-sglang-ppu-810e-tp8-dspark`, 10.27M pure-HBM KV tokens + 9.39 GB/card headroom at `bs=256`, 0 OOM)**

| Long-context / Prefill workload | Measured |
| --- | ---: |
| 32K / 64K cold prefill + NIAH (100% pass) | 32K **3.27 s (9,811.3 tok/s, decode 194.1 tok/s)**; 64K **6.33 s (10,116.9 tok/s, decode 196.1 tok/s)** |
| 128K / 245K cold prefill + NIAH (100% pass) | 128K **13.20 s (9,704.4 tok/s, decode 193.8 tok/s)**; 245K **27.05 s (8,967.0 tok/s, decode 183.8 tok/s)** |
| Concurrent cold prefill (`8K×16` / `16K×8`) | **6,894 tok/s** / **8,377 tok/s** |
| 5×5 long-context × concurrency matrix (1K–128K × B=1–32, 25/25 pass) | 128K retention **95.4%–104.4%**; **128K B=32** stream agg **1,045.9 tok/s** (E2E **709.5 tok/s**, **99.9%** prefix cache hit) |
| `fp4-sglang-ppu-810e-tp8-1m` 29.6K / 98.7K TTFT | 7.72 s / **9.20 s (10,732 tok/s)** |

- `w4a8-sglang-ppu-810e-tp8-dspark` sets `--max-running-requests 256` to match its 13-bucket sparse `--cuda-graph-bs-decode` ceiling (`256`), queueing overload bursts up to `C=2048` cleanly without falling back to eager decode.
- Place all 8 cards within a single CPU socket's ICN domain when deploying on 16-card hosts.

## T-Head PPU ZW-M890P (8 × 144 GiB · TP8+CP8 Low-TTFT & DP8 High-Throughput)

Targeting single-node 8 × 144 GiB T-Head **ZW-M890P** (`sm_89`, driver `2.2.1`, ≥ 1 TiB host RAM recommended), running official `DeepSeek-V4.1-Flash-1214` directly on `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r5` (zero offline weight conversion, 189.1 GiB Engram host offload, Track B load-time channelwise FP8, 28 device-keyed `ZW-M890P` FP8 GEMM configs, v4 lossless pre-`lm_head` sync, and 1M sparse-prefill OOM fix) with two complementary recipes:

| Recipe & Target Workload | Key Topology | Measured Results (`8 × ZW-M890P`, cold KV start) |
| --- | --- | --- |
| **`fp8-sglang-ppu-m890p-tp8-cp8-dspark-1m`** (`balanced`, recommended for interactive / Agent / long-context `c ≤ 64`) | `TP8 + EP8 + Prefill CP8` (no DP, unified Radix prefix cache) + `PDI=4, C=32K` + DSPARK + L2 HiCache + 1M | Real 100-req long-context production replay (`tiygate-59`, `p90=66K / max=737K`, `c=8`): total wall **`99.3 s`** (**`5.68×`** faster than DP8), TTFT `p50 1.53 s` (`9.98×` lower) / `p90 10.76 s` (`6.79×` lower), real per-request decode `p50 74.4 / p90 126.9 tok/s`; cold prefill **`73K: 1.38 s` (`53.0K/s`) / `459K: 8.34 s` (`55.0K/s`) / `917K: 19.04 s` (`48.1K/s`)**; single-stream coding `183.5 tok/s`, `c=128` `2,842.3 tok/s` |
| **`fp8-sglang-ppu-m890p-dp8-dspark-1m`** (`throughput`, recommended for ultra-high concurrency `c = 64–2048`) | `DP8 + EP8 + DP-LM-Head` + `PDI=4, C=32K` (cuts mixed-load stall from 74.6 s to 912 ms) + DSPARK + L2 HiCache + 1M | OASST multi-turn `c=1` **`196.9 tok/s`** (peak 309), `c=16` **`1,489.9 tok/s`**, `c=64` **`3,084.9 tok/s`** (TPOT `14.92 ms`); high-concurrency `c=256` `6,712 tok/s`, `c=2048` sustained **`24,642 tok/s`** (peak **`34,366 tok/s`**) |

- Correctness & 1M gate: `repro_057` **`0/100`**, `2K c=8` decimal/MCP regression **`24/24`**, parallel tool calling `2/2`, thinking switch pass, and **`400K / 800K / 1,027,066` token 1M NIAH `3/3` (100% exact recall, 0 OOM)**.

## Notes

- This template only lists recipes measured on the 1214 weights. The 1017 template's 8-GPU H200 SGLang, DeepInfer, Hyperflare, pico, and Ascend recipes depend on 1017-specific converted weights or have not been verified on 1214, so they are not copied here.
- On docker-less udocker nodes, eight ranks loading weights at once are slowed down by PRoot's system-call overhead (8-GPU TP did not finish loading within 30 minutes), so H200 uses the 4-GPU recipe; standard Docker nodes are not affected.
- vLLM 0.31 (`cuda12.9-vllm0.31.0-r2`) lacks the B300 (SM103) `cooperative_topk` kernel and fails on B300 with `no kernel image is available`; use the 0.34 image.

## Hygon BW1000 (8 cards · W4A8 · Engram offload · DSPARK)

`w4a8-sglang-hygon-bw-dp8-dspark` targets single-node 8 × 64 GiB Hygon BW1000 (`gfx936`, full HSW interconnect, ≥ 384 GiB host RAM recommended) using the published W4A8 ModelScope weights `gpuworks/DeepSeek-V4.1-Flash-1214-Channel-INT4-w4a8` (492.60 GB / 458.77 GiB, with 189.13 GiB Engram tables offloaded to host RAM and 48.34 GiB backbone + 1.68 GiB DSPARK draft weights resident per card). Runner image `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5` bundles zero-extra-VRAM Triton kernels (1-warp VL sqrtsoftplus MoE gate, non-power-of-2 `D=2304` fused SwiGLU-clamp + INT8 quant across all 43 shared-expert and draft MLP layers, unlimited-M 358–370 INT8 TOPS `wo_a` and tuned `lm_head`/`markov_head`, BF16 extra-KV fold, fused inverse RoPE + INT8 quant, and sparse MQA prefill chunk guard) together with a 48-SM DeepEP configuration and `--mem-fraction-static 0.87 --max-total-tokens 327680 --chunked-prefill-size 16384` (2.62M total HBM KV tokens, ~1.84 GiB free VRAM headroom per card).

Measured on 2026-12-15 (8 × Hygon BW1000 64 GiB, driver `6.3.31-V1.5.3.beta`, 503 GiB host RAM):

| Workload | Metric | Result |
| --- | --- | ---: |
| Single-stream chat / code / math / math-long (256 out) | Decode speed | **78.8 / 122.3 / 114.9 / 142.6 tok/s** |
| Agent code-edit hot steady-state (B=1 / B=8 / B=32) | Stream / aggregate throughput (E2E) | **184.5 / 1,189.5 / 3,750.1 tok/s** (B=32 E2E **2,924.3**) |
| 16 / 32 / 64 concurrent (256 out) | Aggregate output / TTFT P50 | **1,339.3 / 2,321.5 / 3,489.3 tok/s** (707–751 ms) |
| 32 / 64 concurrent sustained (512 out) | Aggregate output / per-user P50 / TTFT P99 | **2,529.9 / 3,546.8 tok/s** / 87.1 & 59.3 tok/s / 618 ms |
| Cold single-stream prefill (8K / 16K / 32K / 64K / 190K) | Prefill throughput | **4,352 / 4,602 / 4,768 / 4,800 / 4,364 tok/s** |
| Cold concurrent prefill (8K×8 / 8K×16 / 16K×8) | Aggregate prefill throughput | **23,645 / 26,114 / 25,118 tok/s** (0 errors) |

- Verification: GSM8K first 100 problems (32 concurrent, thinking enabled, greedy) completed with 0 errors and **98/100 (98.0%)** verified math accuracy; cold NIAH passed **100% from 4K up to 190K tokens** with 30K hot prefix cache hit at **99.52%** (TTFT 5,931 ms → **331.2 ms**, **17.9×**); parallel tool calling (3/3), executable Python generation (3/3), and reasoning parser (3/3) all passed.
- Runtime recommendation: standard Docker/containerd gives the fastest 8-rank cold weight load for the 458.8 GiB shards and 189.1 GiB Engram tables; unprivileged `runveil` is compatible with slightly longer load times due to PRoot syscall overhead.
