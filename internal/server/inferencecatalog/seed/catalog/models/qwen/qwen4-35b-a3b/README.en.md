# Qwen4-35B-A3B

The first open-weight model of the Qwen4 series, released by Qwen on 2026-12-03: a 35B-parameter MoE with about 3B active per token, plus a 20B-parameter n-gram embedding table (vLLM calls it Engram, SGLang calls it PLE) and a 2B MTP layer. The 40 layers repeat "3 Gated DeltaNet linear-attention layers + 1 Qwen Sparse Attention layer (with an indexer; each token attends to 2048 positions)"; 256 routed experts pick 8 per token, plus one shared expert. Native context is 1M tokens, image and video input are supported, and the model thinks before answering by default (`reasoning_effort` takes `xhigh` / `high` / `low` / `off`). Licensed Apache-2.0.

The images are the upstream launch images `vllm/vllm-openai:qwen4` and `lmsysorg/sglang:qwen4`: no released vLLM or SGLang supports the `qwen4_moe` architecture yet.

## Why it needs little GPU memory

The n-gram table is only looked up, never multiplied. vLLM keeps it in host RAM by default (`EngramConfig(cpu_offload=True)`), and SGLang does the same on small cards with `--ple-offload-embedding`. Only the backbone goes on the GPU:

| Weights | Repository size | On the GPU (measured) | Host RAM |
| --- | ---: | ---: | ---: |
| FP8 (`Qwen/Qwen4-35B-A3B-FP8`) | 56.0 GiB | 37.5 GiB (vLLM, one card); 18.15 GiB per card (TP2) | about 19 GiB |
| NVFP4 (`RadixArk/Qwen4-35B-A3B-NVFP4`: NVFP4 routed experts, FP8 n-gram table) | 43.7 GiB | 23.4 GB (SGLang) | about 19 GiB |
| BF16 (`Qwen/Qwen4-35B-A3B`) | 105.9 GiB | — | about 38 GiB |

Only 10 layers are full attention, with 2 KV heads each, and the KV cache is natively NVFP4 (quantization-aware training), so the rest of the memory holds very long contexts: about 5.7M tokens on a 96 GB card, enough for more than five 1M-token requests at once. Leave the matching host RAM free on the node.

## Recipes

| Recipe | Hardware | Notes |
| --- | --- | --- |
| `fp8-vllm-nvidia-tp1` | One card with at least 80 GB (H100/H200, B200/B300, RTX PRO 6000, …) | The vLLM recipe as published: FP8 weights, NVFP4 KV cache, FP8 indexer cache, MTP with 3 draft tokens, the `qwen4` reasoning and tool-call parsers, prefix caching; the native 1M context |
| `fp8-vllm-nvidia-24g-tp2` | Two 24 GB cards (RTX 4090, …) on one node | The same FP8 weights, tensor parallel 2, no MTP. Each card holds 18.15 GiB of weights; at the deployment default memory utilization of 0.9 only 0.13 GiB of KV cache is left and the engine exits, so the recipe raises utilization to 0.95, drops the vision encoder (text only), caps the context at 32K and allows 16 sequences: 207,842 KV tokens, 6.3 concurrent 32K requests |
| `nvfp4-sglang-nvidia-rtx5090` | One RTX 5090 32 GB (consumer / workstation Blackwell, sm120) | The SGLang cookbook's RTX 5090 setting: RadixArk's NVFP4 weights, the n-gram table offloaded to host RAM (`--ple-offload-embedding`), a 32K token pool and context, no MTP; the Mamba state cache caps it at 6 running requests. The first start compiles FlashInfer and TileLang kernels (about 19 minutes on a udocker node), so the start timeout is one hour |
| `nvfp4-sglang-nvidia-rtx5090-tp2` | Two RTX 5090s on one node | The same, tensor parallel 2: about 11.7 GB of weights per card, the native 1M context and a 1M-token KV pool (sized from the one-card measurement) |
| `bf16-sglang-ppu-810e` | T-Head PPU 810E 96 GB × 1 or 2 (one node) | The SGLang cookbook's PPU setting with its PPU image (SGLang 0.5.23+qwen4, PPU SDK 2.2.1): BF16 weights, the FA3 attention backend, 128K context, tensor parallel over the cards given; the n-gram table goes to pinned host memory by default; the image has no `qwen4` tool-call parser, so the recipe uses `auto`; the first start takes about 9 minutes, so the start timeout is one hour |
| `bf16-sglang-ppu-810e-mtp` | Same | The same with MTP (NEXTN, 3 steps, 4 draft tokens); one card then serves at most 9 requests and the first start takes about 12 minutes |
| `bf16-sglang-ppu-810e-tp2-1m` | T-Head PPU 810E 96 GB × 2 (one node) | The first PPU recipe on exactly two cards with the native 1M context: a measured 2.43M-token KV pool, so two 1M requests run at once |
| `fp8-vllm-h20-3e-tp1-1m-dflash2` | 1 × H20-3e 140 GiB | vLLM, FP8 weights and KV, native 1M context, RadixArk DFlash2 with seven proposals per step. |
| `nvfp4-sglang-nvidia-dflash2` | One Blackwell card with at least 80 GB (RTX PRO 6000, B200/B300, …) | SGLang, NVFP4 and DFlash2 speculative decoding: RadixArk's block-diffusion draft `RadixArk/Qwen4-35B-A3B-Dflash2` (5 layers, 395M parameters) mounted as a component at `/models/draft`, block size 8; the native 1M context. The draft and each request's linear-attention state take memory: capped at 8 running requests the card keeps a 1.14M-token KV pool (uncapped about 21 requests and 790K tokens; 59 without speculation); it suits per-user speed |
| `nvfp4-sglang-nvidia-rtx5090-dflash2` | One RTX 5090 | The same with 32K context and the n-gram table in host RAM; memory fits **one running request** (`--max-running-requests 1`, decode CUDA graphs for batch 1 only) with 2048-token prefill chunks |
| `nvfp4-sglang-nvidia-rtx5090-dflash2-tp2` | Two RTX 5090s on one node | The same, tensor parallel 2: 128K context, **up to 8 running requests**, a 256K-token KV pool (sized from the one-card measurement) |
| `bf16-sglang-ppu-810e-dflash2` | T-Head PPU 810E 96 GB × 1 or 2 | The PPU image with DFlash2, block size 8. The image's SGLang lacks two fixes from SGLang's `qwen4` branch (the source of `lmsysorg/sglang:qwen4`), and the recipe's `pre_start_script` backports them before the engine starts: the Qwen4 model hands the draft the target-layer hidden states, and the sparse-attention pending key ring is sized from the draft-token count (otherwise at most 4 draft tokens per step). Each edit must match the image text exactly or the container exits before the engine starts; a fixed image skips them. One card serves at most 7 requests; the first start takes about 20 minutes |
| `w8a8-sglang-ppu-810e-dflash2` | T-Head PPU 810E 96 GB × 1 or 2 | The same with the W8A8 INT8 checkpoint `gpuworks/Qwen4-35B-A3B-W8A8-INT8` (ModelScope): routed experts in 36 layers are per-channel INT8 with dynamic per-token INT8 activations, everything else stays BF16, and the PPU image runs them on its INT8 MoE kernel. The weights take 39.8 GB instead of about 70 GB, so one card serves up to 23 requests |
| `w8a8-sglang-ppu-810e-dflash2-tp2-1m` | T-Head PPU 810E 96 GB × 2 (one node) | The same over exactly two cards with tensor parallel 2 and the native 1M context: a KV pool of about 2.95M tokens and up to 48 running requests |

## Measured (RTX PRO 6000 Blackwell Server 96 GB, FP8, vLLM)

2026-12-03, rented on Vast, driver 615.71, runveil container runtime. With the image and weights already local, the container is ready in about 2.5 minutes (weights load in 28 s, CUDA graphs in 10 s). Load from the platform's benchmarks, sent from the node itself straight to the instance, random input 2048 / output 512 (`ignore_eos`); every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 164 tok/s | 846 tok/s | 174 tok/s | 86 ms | 5.7 ms |
| 8 | 582 tok/s | 2,991 tok/s | 80 tok/s | 139 ms | 12.5 ms |
| 32 | 1,282 tok/s | 6,592 tok/s | 43 tok/s | 240 ms | 23.2 ms |
| 64 | 1,800 tok/s | 9,255 tok/s | 30 tok/s | 398 ms | 33.0 ms |

Each point ran once (concurrency × 4 requests): single observations. Per-user output follows the platform's benchmark definition, 1000 / TPOT P50, excluding time to first token.

Long inputs (256 output tokens, one stream): TTFT 1.07 s at 33.6K input and 4.47 s at 134K (prefill about 30K tok/s); TPOT stays at 5.7–6.0 ms.

## Measured (2 × RTX 4090 24 GB, FP8, vLLM TP2)

2026-12-03, rented on Vast, driver 610.57, 62 GB of host RAM (about 39 GiB in use while serving), runveil. First start takes about 6 minutes (56 s of weight loading; the rest is kernel compilation and CUDA graphs). Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 132 tok/s | 676 tok/s | 148 tok/s | 443 ms | 6.8 ms |
| 4 | 285 tok/s | 1,463 tok/s | 93 tok/s | 847 ms | 10.8 ms |
| 8 | 426 tok/s | 2,188 tok/s | 64 tok/s | 1,056 ms | 15.6 ms |
| 16 | 705 tok/s | 3,620 tok/s | 48 tok/s | 1,065 ms | 20.7 ms |

## Measured (RTX 5090 32 GB, NVFP4, SGLang)

2026-12-03, rented on Vast, driver 610.57, runveil (udocker). 23.4 GB of weights on the card, 30.4 GB of GPU memory in use while serving. Same random 2048 / 512 load; every request succeeded:

| Concurrency | Output throughput | Total throughput | Per-user output | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 160 tok/s | 824 tok/s | 183 tok/s | 130 ms | 5.5 ms |
| 6 | 689 tok/s | 3,548 tok/s | 135 tok/s | 662 ms | 7.4 ms |

## Measured (T-Head PPU 810E 96 GB, BF16, SGLang)

2026-12-04, our own 16 × PPU-ZW810E node (driver 1.6.1), Docker runtime. One card: 66.7 GB of weights, a BF16 KV pool of 394,112 tokens, up to 22 requests; two cards: 34 GB per card, 2.43M KV tokens, up to 148 requests. Random 2048 / 512; every request succeeded:

| Setup | Concurrency | Output throughput | Per-user output | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 card | 1 | 109 tok/s | 120 tok/s | 234 ms | 8.3 ms |
| 1 card | 22 | 682 tok/s | 38 tok/s | 2,918 ms | 26.1 ms |
| 1 card · MTP | 1 | 131 tok/s | 149 tok/s | 257 ms | 6.7 ms |
| 2 cards | 1 | 130 tok/s | 138 tok/s | 159 ms | 7.2 ms |
| 2 cards | 64 | 1,433 tok/s | 30 tok/s | 4,654 ms | 33.6 ms |

- Long inputs (256 output tokens, one stream): TTFT 3.2 s / 12.7 s at 33.6K / 123K input on one card, 2.2 s / 9.0 s on two.
- MTP accepts about 2.9 tokens on real text (GSM8K), about 210 tok/s single-stream against about 124 tok/s without it; about 2.0 on random tokens.
- GSM8K, all 1,319 questions (temperature 0): 97.65% thinking, 0-shot; 94.09% without thinking, 5-shot.

## Measured (DFlash2 speculative decoding)

2026-12-04. Speculative decoding has to be measured on real text: random tokens are almost never guessed and turn the result around. "Real text" below is 240 mixed prompts imported into the platform benchmark (80 each from GSM8K, HumanEval and the first turn of MT-Bench, thinking on, natural stop), concurrency 1; per-user output speed = 1000 / TPOT P50.

| Hardware | Setup | Mean accept length (GSM8K) | Per-user output speed, real text | GSM8K accuracy |
| --- | --- | ---: | ---: | ---: |
| RTX PRO 6000 | SGLang NVFP4, no speculation | — | 166 tok/s | 97.5% (all) |
| RTX PRO 6000 | SGLang NVFP4, DFlash2 (1M context, 8 requests) | 5.6–5.9 | **461 tok/s** (495–535 single-stream on GSM8K) | 97.73% (all) |
| RTX 5090 | SGLang NVFP4, DFlash2 | 5.45 | **502 tok/s** | 98.5% (first 200) |
| PPU 810E, 1 card | no speculation | — | 124 tok/s | 97.65% (all) |
| PPU 810E, 1 card | MTP | 2.91 | about 210 tok/s (single-stream on GSM8K) | 98.5% (first 200) |
| PPU 810E, 1 card | DFlash2 block 8 (patched) | 5.65 | **328 tok/s** (peak 425 on GSM8K) | 97.65% (all) |

- All of GSM8K at 21 concurrent requests on the PRO 6000: 139.7 s with DFlash2, 300.9 s without speculation.
- PPU 810E, one card, DFlash2 on real text at concurrency 4 / 7: 430 / 540 tok/s output, 174 / 138 tok/s per user.
- The cost is the concurrency cap: 59 to 8 requests on the PRO 6000 (to keep the 1M context; 21 without it), 22 to 7 on one PPU card, one request on one 5090. For batch throughput beyond a few dozen requests, use the recipes without speculation or with MTP.

## Measured (PPU 810E, W8A8 INT8 + DFlash2)

2026-12-05, GSM8K test set, thinking on, 0-shot. Single-stream speed is the engine's generation rate while one request runs; throughput is total output tokens over wall time with all 1,319 questions in flight at the concurrency cap.

| Setup | Single-stream mean / peak | Accept length | GSM8K accuracy (all) | Max running requests | Throughput |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 card, BF16 + DFlash2 | 323 / 425 tok/s | 5.65 | 97.65% | 7 | 930 tok/s |
| 1 card, W8A8 + DFlash2 | 361 / 489 tok/s | 5.65 | 97.42% | 23 | 1,751 tok/s |
| 2 cards, W8A8 + DFlash2 | 439 / 608 tok/s | 5.58 | 97.35% | 48 | 2,515 tok/s |
| 1 card, W8A8 + MTP | 212 / 258 tok/s | 2.91 | 97.50% | 32 | 1,199 tok/s |

- Quantization mostly buys memory: one card's KV pool grows from 298K to 884K tokens and the cap from 7 to 23 requests; single-stream is only about 12% faster.
- Quantizing linear attention, the shared expert and the attention projections to INT8 as well keeps the accuracy and adds no speed (365 tok/s single-stream, 1,770 tok/s throughput), so the recipes quantize only the routed experts.
- The 810E has no FP8 (the official FP8 checkpoint runs only on the M890P).

## Single H20-3e benchmark · vLLM DFlash2 and MTP

On 2026-12-06, two H20-3e GPUs on the same host each served one TP1 instance. Both used the same vLLM build, official Qwen FP8 target weights, FP8 KV and FP8 QSA index cache. Each allowed 1,048,576 context tokens, eight concurrent sequences, 8,192 batched tokens and 0.88 GPU memory utilization. MTP proposed three tokens per step with index sharing. DFlash2 used BF16 draft weights and proposed seven tokens per step. Its 12-token QSA ring requires an attention block size divisible by 12, so the recipe sets `--block-size 2304`.

The node-local `benchmark-a-fixed.py` client sent identical random text and checked each prompt hash and the actual token counts. Each case had one warm-up and two measured rounds. All 52 measured requests per method succeeded with prefix caching enabled and zero hits. TTFT and TPOT are request means. Output throughput includes prefill and waiting time.

| Input tokens | Output tokens | Concurrency | MTP TTFT (s) | DFlash2 TTFT (s) | MTP TPOT (ms) | DFlash2 TPOT (ms) | MTP output (tok/s) | DFlash2 output (tok/s) | Throughput change |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 5.62 | 5.49 | 2.63 | 2.31 | 35.49 | 36.70 | +3.40% |
| 100000 | 220 | 4 | 14.56 | 14.01 | 41.53 | 39.41 | 36.99 | 38.60 | +4.37% |
| 100000 | 220 | 8 | 26.31 | 25.24 | 91.37 | 81.31 | 37.24 | 38.90 | +4.45% |
| 200000 | 220 | 1 | 11.47 | 11.14 | 2.79 | 2.59 | 18.21 | 18.79 | +3.18% |
| 200000 | 220 | 4 | 29.46 | 28.37 | 81.91 | 73.84 | 18.43 | 19.15 | +3.93% |
| 200000 | 220 | 8 | 53.67 | 51.26 | 122.48 | 108.76 | 18.34 | 19.20 | +4.66% |

Across the six equally weighted cases, DFlash2 increased the geometric mean output throughput by 4.00%, reduced TTFT by 3.56% and reduced TPOT by 9.44%. Both servers also returned HTTP 200 for 1,048,000 input and 16 output tokens. DFlash2 produced the first token in 67.60 s and MTP in 70.44 s. The measurements cover text generation.

The recipe pins the official `vllm/vllm-openai:qwen4` linux/amd64 image digest. GPUWorks mounts the target at `/model` and the draft at `/models/draft`. A bundled pre-start patch enables DFlash for Qwen4 and passes five intermediate target states to the drafter. The installer checks the source and result SHA-256 hashes, skips files already patched on restart and rejects an unrecognized build. [Upstream patch](https://github.com/tonyd2wild/Qwen4-35B-A3B-RTX3090/blob/2cab4a319078d730eb09f601e558484822339f45/patches/qwen4_dflash2_taps.diff)

## Domestic accelerators

On 2026-12-03 we tried Ascend 910B2 (vLLM-Ascend 0.30.0) and MetaX C500 (vLLM-MACA 0.26.0) on Gitee AI: neither recognises the `qwen4_moe` architecture yet, so no recipe is included.
