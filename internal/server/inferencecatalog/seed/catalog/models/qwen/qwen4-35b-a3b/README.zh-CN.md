# Qwen4-35B-A3B

通义千问 2026-12-03 开源的 Qwen4 系列首个开放权重模型：35B 总参数、每 token 激活约 3B 的 MoE，另有 20B 参数的 N-gram 嵌入表（vLLM 叫 Engram，SGLang 叫 PLE）和 2B 的 MTP 层。40 层按「3 层 Gated DeltaNet 线性注意力 + 1 层 Qwen 稀疏注意力（带索引器，每 token 只看 2048 个 token）」排布，256 个路由专家每 token 选 8 个，外加 1 个共享专家。原生上下文 1M token，支持图像和视频输入，默认先思考再回答（`reasoning_effort` 可选 `xhigh` / `high` / `low` / `off`）。许可证 Apache-2.0。

镜像用上游随模型发布的 `vllm/vllm-openai:qwen4` 与 `lmsysorg/sglang:qwen4`：vLLM 与 SGLang 的正式版都还不支持 `qwen4_moe` 架构。

## 为什么占显存少

N-gram 嵌入表只做查表，不参与矩阵运算。vLLM 默认把它放在主机内存（`EngramConfig(cpu_offload=True)`），SGLang 在小显存卡上用 `--ple-offload-embedding` 做同样的事。所以显存里只需要放主干权重：

| 权重 | 仓库大小 | 卡上权重（实测） | 主机内存 |
| --- | ---: | ---: | ---: |
| FP8（`Qwen/Qwen4-35B-A3B-FP8`） | 56.0 GiB | 37.5 GiB（vLLM，单卡）；每卡 18.15 GiB（TP2） | 约 19 GiB |
| NVFP4（`RadixArk/Qwen4-35B-A3B-NVFP4`，路由专家 NVFP4、N-gram 表 FP8） | 43.7 GiB | 23.4 GB（SGLang） | 约 19 GiB |
| BF16（`Qwen/Qwen4-35B-A3B`） | 105.9 GiB | — | 约 38 GiB |

只有 10 层全注意力、每层 2 个 KV 头，KV cache 又是原生 NVFP4（量化感知训练），所以剩下的显存能放很长的上下文：96 GB 卡上约 572 万 token，1M 满长请求可同时跑 5 个以上。部署节点要留出对应的主机内存。

## 档位

| 档位 | 硬件 | 说明 |
| --- | --- | --- |
| `fp8-vllm-nvidia-tp1` | 单卡 ≥ 80 GB（H100/H200、B200/B300、RTX PRO 6000 等） | vLLM 配方原样：FP8 权重、NVFP4 KV cache、FP8 索引器缓存、MTP 3 个草稿 token、`qwen4` 推理与工具调用解析器、前缀缓存；上下文保持原生 1M |
| `fp8-vllm-nvidia-24g-tp2` | 2 × 24 GB（RTX 4090 等），单机 | 同一份 FP8 权重，张量并行 2，不开 MTP；每卡权重 18.15 GiB，按部署默认的显存使用率 0.9 只剩 0.13 GiB KV、引擎起不来，所以模板把使用率提到 0.95、关掉视觉编码器（纯文本）、上下文限 32K，最多 16 个并发序列：KV cache 207,842 token，32K 请求可并发 6.3 个 |
| `nvfp4-sglang-nvidia-rtx5090` | 单张 RTX 5090 32 GB（消费级 / 工作站 Blackwell，sm120） | SGLang cookbook 的 RTX 5090 配置：RadixArk 的 NVFP4 权重，N-gram 表卸载到主机内存（`--ple-offload-embedding`），32K token 池与上下文，不开 MTP；Mamba 状态缓存把并发上限压到 6。首次启动要编译 FlashInfer / TileLang 内核，udocker 节点上约 19 分钟，启动超时设为 1 小时 |
| `nvfp4-sglang-nvidia-rtx5090-tp2` | 2 × RTX 5090，单机 | 同上，张量并行 2：每卡约 11.7 GB 权重，原生 1M 上下文，KV 池 1M token（按单卡实测推算） |
| `bf16-sglang-ppu-810e` | 平头哥 PPU 810E 96 GB × 1 或 2（单机） | SGLang cookbook 的 PPU 配置与 PPU 专用镜像（SGLang 0.5.23+qwen4、PPU SDK 2.2.1）：BF16 权重、FA3 注意力、128K 上下文，张量并行度等于卡数；N-gram 表默认放在主机 pinned 内存；该镜像没有 `qwen4` 工具解析器，用 `auto`；首次启动约 9 分钟，启动超时设为 1 小时 |
| `bf16-sglang-ppu-810e-mtp` | 同上 | 同上，加 MTP（NEXTN，3 步、4 个草稿 token）；单卡并发上限降到 9，首次启动约 12 分钟 |
| `bf16-sglang-ppu-810e-tp2-1m` | 平头哥 PPU 810E 96 GB × 2（单机） | 同第一个 PPU 档位，固定两卡张量并行，原生 1M 上下文：实测 KV 池 243 万 token，两个 1M 请求可以同时跑 |
| `fp8-vllm-h20-3e-tp1-1m-dflash2` | H20-3e 140 GiB × 1 | vLLM，FP8 权重与 KV，原生 1M 上下文，RadixArk DFlash2 每步提议 7 个 token。 |
| `nvfp4-sglang-nvidia-dflash2` | 单卡 ≥ 80 GB 的 Blackwell（RTX PRO 6000、B200/B300 等） | SGLang + NVFP4 + DFlash2 投机解码：RadixArk 的块扩散草稿模型 `RadixArk/Qwen4-35B-A3B-Dflash2`（5 层、3.95 亿参数）作为组件挂到 `/models/draft`，块大小 8；原生 1M 上下文。草稿和每个请求的线性注意力状态占显存：并发上限压到 8 路，KV 池才有 114 万 token（不限并发约 21 路、79 万 token；不开投机 59 路），适合看重单用户速度的场景 |
| `nvfp4-sglang-nvidia-rtx5090-dflash2` | 单张 RTX 5090 | 同上，32K 上下文，N-gram 表放内存；显存只够 **1 路并发**（`--max-running-requests 1`，CUDA graph 只抓 batch 1），分块预填 2048 |
| `nvfp4-sglang-nvidia-rtx5090-dflash2-tp2` | 2 × RTX 5090，单机 | 同上，张量并行 2：上下文 128K，**最多 8 路并发**，KV 池 256K token（按单卡实测推算） |
| `bf16-sglang-ppu-810e-dflash2` | 平头哥 PPU 810E 96 GB × 1 或 2 | PPU 镜像 + DFlash2，块大小 8。该镜像的 SGLang 缺少 SGLang 官方 `qwen4` 分支（`lmsysorg/sglang:qwen4` 镜像的来源）上的两处修复，模板的 `pre_start_script` 在引擎启动前回移它们：Qwen4 模型把主模型中间层 hidden states 交给草稿；稀疏注意力的待压缩 key 环形缓冲按草稿 token 数扩容（否则每步最多 4 个草稿 token）。每处都要原文精确匹配，对不上容器就在引擎启动前退出；镜像修好后自动跳过。单卡并发上限 7，首次启动约 20 分钟 |
| `w8a8-sglang-ppu-810e-dflash2` | 平头哥 PPU 810E 96 GB × 1 或 2 | 同上，主模型换成 W8A8 INT8 权重 `gpuworks/Qwen4-35B-A3B-W8A8-INT8`（ModelScope）：36 层路由专家逐通道 INT8、激活按 token 动态 INT8，其余保持 BF16，PPU 镜像用自带的 INT8 MoE 内核。权重显存从约 70 GB 降到 39.8 GB，单卡并发上限 23 |
| `w8a8-sglang-ppu-810e-dflash2-tp2-1m` | 平头哥 PPU 810E 96 GB × 2（单机） | 同上，固定两卡张量并行，原生 1M 上下文：KV 池约 295 万 token，并发上限 48 |

## 实测（RTX PRO 6000 Blackwell Server 96 GB，FP8，vLLM）

2026-12-03，Vast 租用，驱动 615.71，容器运行时 runveil。镜像与权重已在本地时，容器启动到就绪约 2.5 分钟（加载权重 28 s，CUDA graph 10 s）。用平台「评测」从节点本机直连实例发压，随机输入 2048 / 输出 512（`ignore_eos`），全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 164 tok/s | 846 tok/s | 174 tok/s | 86 ms | 5.7 ms |
| 8 | 582 tok/s | 2,991 tok/s | 80 tok/s | 139 ms | 12.5 ms |
| 32 | 1,282 tok/s | 6,592 tok/s | 43 tok/s | 240 ms | 23.2 ms |
| 64 | 1,800 tok/s | 9,255 tok/s | 30 tok/s | 398 ms | 33.0 ms |

每个点位只跑一轮（并发 × 4 个请求），是单次观测。单用户输出速度按平台评测的口径，等于 1000 / TPOT P50，不含首 token 时间。

长输入（输出 256，单路）：33.6K 输入 TTFT 1.07 s，134K 输入 TTFT 4.47 s（prefill 约 3 万 tok/s），TPOT 保持 5.7–6.0 ms。

## 实测（2 × RTX 4090 24 GB，FP8，vLLM TP2）

2026-12-03，Vast 租用，驱动 610.57，62 GB 主机内存（服务时用到约 39 GiB），runveil。首次启动约 6 分钟（加载权重 56 s，其余是编译和 CUDA graph）。同样的随机 2048 / 512 负载，全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 132 tok/s | 676 tok/s | 148 tok/s | 443 ms | 6.8 ms |
| 4 | 285 tok/s | 1,463 tok/s | 93 tok/s | 847 ms | 10.8 ms |
| 8 | 426 tok/s | 2,188 tok/s | 64 tok/s | 1,056 ms | 15.6 ms |
| 16 | 705 tok/s | 3,620 tok/s | 48 tok/s | 1,065 ms | 20.7 ms |

## 实测（RTX 5090 32 GB，NVFP4，SGLang）

2026-12-03，Vast 租用，驱动 610.57，runveil（udocker）。卡上权重 23.4 GB，服务时显存共用 30.4 GB。同样的随机 2048 / 512 负载，全部请求成功：

| 并发 | 输出吞吐 | 总吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 160 tok/s | 824 tok/s | 183 tok/s | 130 ms | 5.5 ms |
| 6 | 689 tok/s | 3,548 tok/s | 135 tok/s | 662 ms | 7.4 ms |

## 实测（平头哥 PPU 810E 96 GB，BF16，SGLang）

2026-12-04，自有 16 × PPU-ZW810E 节点（驱动 1.6.1），Docker 运行时。单卡：卡上权重 66.7 GB，BF16 KV 池 394,112 token，最多 22 路；双卡：每卡 34 GB，KV 243 万 token，最多 148 路。随机 2048 / 512，全部请求成功：

| 配置 | 并发 | 输出吞吐 | 单用户输出速度 | TTFT P50 | TPOT P50 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 单卡 | 1 | 109 tok/s | 120 tok/s | 234 ms | 8.3 ms |
| 单卡 | 22 | 682 tok/s | 38 tok/s | 2,918 ms | 26.1 ms |
| 单卡 · MTP | 1 | 131 tok/s | 149 tok/s | 257 ms | 6.7 ms |
| 双卡 | 1 | 130 tok/s | 138 tok/s | 159 ms | 7.2 ms |
| 双卡 | 64 | 1,433 tok/s | 30 tok/s | 4,654 ms | 33.6 ms |

- 长输入（输出 256，单路）：单卡 33.6K / 123K 输入 TTFT 3.2 s / 12.7 s，双卡 2.2 s / 9.0 s。
- MTP 在真实文本（GSM8K）上接受长度约 2.9，单流生成约 210 tok/s（不开约 124 tok/s）；随机 token 上只有约 2.0。
- GSM8K 全部 1,319 题（temperature 0）：开思考 0-shot 97.65%，关思考 5-shot 94.09%。

## 实测（DFlash2 投机解码）

2026-12-04。投机解码要用真实文本测，随机 token 几乎猜不中，结论会反过来。下表「真实文本」是平台评测导入的 240 条混合提示词（GSM8K、HumanEval、MT-Bench 第一轮各 80 条，开思考，自然结束），并发 1；单用户输出速度 = 1000 / TPOT P50。

| 硬件 | 配置 | 平均接受长度（GSM8K） | 真实文本单用户输出速度 | GSM8K 准确率 |
| --- | --- | ---: | ---: | ---: |
| RTX PRO 6000 | SGLang NVFP4，不开投机 | — | 166 tok/s | 97.5%（全量） |
| RTX PRO 6000 | SGLang NVFP4，DFlash2（1M 上下文、并发上限 8） | 5.6–5.9 | **461 tok/s**（GSM8K 单流 495–535） | 97.73%（全量） |
| RTX 5090 | SGLang NVFP4，DFlash2 | 5.45 | **502 tok/s** | 98.5%（前 200 题） |
| PPU 810E 单卡 | 不开投机 | — | 124 tok/s | 97.65%（全量） |
| PPU 810E 单卡 | MTP | 2.91 | 约 210 tok/s（GSM8K 单流） | 98.5%（前 200 题） |
| PPU 810E 单卡 | DFlash2 块 8（带补丁） | 5.65 | **328 tok/s**（GSM8K 单流峰值 425） | 97.65%（全量） |

- PRO 6000 上用 21 路并发跑完 GSM8K 全量：DFlash2 139.7 s，不开投机 300.9 s。
- PPU 810E 单卡 DFlash2 真实文本并发 4 / 7：输出 430 / 540 tok/s，单用户 174 / 138 tok/s。
- 代价是并发上限：PRO 6000 从 59 路降到 8 路（为了留出 1M 上下文；不要 1M 时可到 21 路），PPU 单卡从 22 路降到 7 路，5090 单卡只能 1 路。要几十路以上的批量吞吐，用不开投机或 MTP 档位。

## 实测（PPU 810E，W8A8 INT8 + DFlash2）

2026-12-05，GSM8K 测试集，开思考，0-shot。单流速度为引擎日志在单路请求期间的生成速度；整机吞吐为全部 1,319 题按并发上限一次压上去时的总输出 token ÷ 用时。

| 配置 | 单流平均 / 峰值 | 接受长度 | GSM8K 准确率（全量） | 并发上限 | 整机吞吐 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 单卡 BF16 + DFlash2 | 323 / 425 tok/s | 5.65 | 97.65% | 7 | 930 tok/s |
| 单卡 W8A8 + DFlash2 | 361 / 489 tok/s | 5.65 | 97.42% | 23 | 1,751 tok/s |
| 两卡 W8A8 + DFlash2 | 439 / 608 tok/s | 5.58 | 97.35% | 48 | 2,515 tok/s |
| 单卡 W8A8 + MTP | 212 / 258 tok/s | 2.91 | 97.50% | 32 | 1,199 tok/s |

- 量化主要换来显存：单卡 KV 池从 29.8 万涨到 88.4 万 token，并发上限从 7 到 23，单流只快约 12%。
- 把线性注意力、共享专家和注意力投影也量化成 INT8，准确率不变，速度也没有提升（单流 365 tok/s、整机 1,770 tok/s），所以模板只量化路由专家。
- 810E 不支持 FP8（官方 FP8 权重只能在 M890P 上跑）。

## H20-3e 单卡实测 · vLLM DFlash2 与 MTP

2026-12-06，在同一台服务器的两张 H20-3e 上各跑一个 TP1 实例。两边使用同一版 vLLM、Qwen 官方 FP8 主权重、FP8 KV 和 FP8 QSA 索引。上下文 1,048,576，并发上限 8，每批最多 8,192 token，显存利用率 0.88。MTP 每步提议 3 个 token，并复用索引。DFlash2 使用 BF16 草稿权重，每步提议 7 个 token。其 QSA 环形缓冲区容量为 12，指定 `--block-size 2304` 使注意力块大小能被 12 整除。

用 `benchmark-a-fixed.py` 从节点本机发送相同的随机文本，逐请求核对输入哈希和实际 token 数。每组预热一轮、正式测两轮，每种方案 52 个正式请求全部成功。前缀缓存开启，两边的命中数均为零。TTFT 和 TPOT 是请求平均值，输出吞吐包含预填充和等待时间。

| 输入 token | 输出 token | 并发 | MTP TTFT（s） | DFlash2 TTFT（s） | MTP TPOT（ms） | DFlash2 TPOT（ms） | MTP 吞吐（tok/s） | DFlash2 吞吐（tok/s） | 吞吐变化 |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 100000 | 220 | 1 | 5.62 | 5.49 | 2.63 | 2.31 | 35.49 | 36.70 | +3.40% |
| 100000 | 220 | 4 | 14.56 | 14.01 | 41.53 | 39.41 | 36.99 | 38.60 | +4.37% |
| 100000 | 220 | 8 | 26.31 | 25.24 | 91.37 | 81.31 | 37.24 | 38.90 | +4.45% |
| 200000 | 220 | 1 | 11.47 | 11.14 | 2.79 | 2.59 | 18.21 | 18.79 | +3.18% |
| 200000 | 220 | 4 | 29.46 | 28.37 | 81.91 | 73.84 | 18.43 | 19.15 | +3.93% |
| 200000 | 220 | 8 | 53.67 | 51.26 | 122.48 | 108.76 | 18.34 | 19.20 | +4.66% |

六组等权取几何均值，DFlash2 输出吞吐提升 4.00%，TTFT 降低 3.56%，TPOT 降低 9.44%。另测单请求 1,048,000 输入、16 输出，两边均返回 HTTP 200；首字耗时为 DFlash2 67.60 秒、MTP 70.44 秒。本次测量覆盖文本生成。

模板使用官方 `vllm/vllm-openai:qwen4` 的固定 linux/amd64 摘要。GPUWorks 把主模型挂到 `/model`，把草稿挂到 `/models/draft`。启动前从模板资产应用两处 vLLM 修改，分别允许 Qwen4 使用 DFlash，并把草稿所需的五层中间输出传给它。启动脚本校验修改前后的 SHA-256，重启时跳过已应用的文件，遇到未知版本则报错退出。[上游补丁](https://github.com/tonyd2wild/Qwen4-35B-A3B-RTX3090/blob/2cab4a319078d730eb09f601e558484822339f45/patches/qwen4_dflash2_taps.diff)

## 国产卡

2026-12-03 在 Gitee AI 上试过昇腾 910B2（vLLM-Ascend 0.30.0）和沐曦 C500（vLLM-MACA 0.26.0）：两者都还不认识 `qwen4_moe` 架构，没有收录。
