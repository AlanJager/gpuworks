# DeepSeek-V4.1-Flash

配方来源：[SGLang 官方文档](https://docs.sglang.io/cookbook/autoregressive/DeepSeek/DeepSeek-V4_1)
与 [vLLM-Ascend DeepSeek-V4.1-Flash 教程](https://docs.vllm.ai/projects/ascend/en/latest/tutorials/models/DeepSeek-V4.1-Flash.html)。

单节点：H200/H20 × 8，或 B200/B300/GB300 × 4。原始混合 FP8/FP4 权重约
510.3 GB；需要额外显存、主机内存和下载空间。使用专用 dev-dsv41 镜像；不能替换成
V4 镜像或普通旧版 runner。Hopper 使用不同 MoE 内核，Blackwell 配方启用内置
DSpark。

H20 的 96 GB 和 141 GB 版本共用 8 卡配方，资源准入使用节点上报的实际显存。
H20 已覆盖离线匹配和资源检查，尚未完成真机推理验证。

昇腾 A3 单机使用 `Eco-Tech/DeepSeek-V4.1-Flash-w8a8`，权重约 797.6 GB。
模板在一台 64 GB × 16 逻辑 die 的 A3/910C 上运行 DP4 × TP4，Engram 表放主机内存；
默认上下文 150K。模板声明 512 GiB `/dev/shm` 和 `memlock_unlimited`，供两张 Engram
共享表注册与锁页使用。权重体积接近整机 HBM 容量，启动可能持续数十分钟，因此环境把
引擎就绪超时设为 36,000 秒。

上游已标记 NVIDIA 配方验证通过；本平台已实测 B200 × 4 配方（见下），H200 × 8 尚未实测。
2026-10-23，A3 档已在 910C × 16 的原生 Docker 环境通过平台 health、`/v1/models`
和真实 chat；该结果不外推到 runveil。

未声明的 AMD、海光、PPU、Apple 组合不在本模板覆盖范围内。

## 实测（B200 × 4，TP4，DSPARK，2026-10-19）

Vast 容器节点、runveil 运行时。对话、思考模式（`chat_template_kwargs.thinking=true`）、工具调用通过；单路 964 token 输出约 258 token/s，TTFT 0.49 s（经网关），DSPARK 接受长度 2.0–3.7；启动到就绪约 21 分钟（JIT 编译内核）。未做多并发压测，H200 × 8 未实测。

## 阿里 PPU ZW-M890P 高性能档（8 × 144 GiB，DP8+EP8 + DSPARK + L2 HiCache + 1M 上下文）

`fp8-sglang-ppu-m890p-dp8-dspark-1m` 面向单机 8 × 144 GiB 阿里 PPU ZW-M890P（`sm_89`，推荐 ≥ 1 TiB 主机内存以承载 189 GiB Engram 表与 L2 DRAM HiCache），使用镜像 `gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r5`。

核心内置优化：
- **Track B 加载期 Channelwise FP8（`SGLANG_PPU_BLOCK32_MODE=channelwise`）**：在加载期将 1214/1215 的 355 个 `[32, 32]` block-FP8 稠密投影转换为 ZW-M890P 调优 channelwise FP8，零额外显存占用（`--mem-fraction-static 0.76` 下每卡余量 `20.6 GiB`）、无需离线权重转换（如需完全无损可切换 `SGLANG_PPU_BLOCK32_MODE=bf16`）；
- **1M 上下文稀疏预填充防 OOM 保护**：`SGLANG_SPARSE_INDEXER_MAX_LOGITS_MB=512` + `SGLANG_DEEPSELECT_FP32_CHUNK_MB=256` 将 `deep_select.py` 峰值临时显存从 `12 GiB` 压降至 `<= 768 MiB`，实测 `400K`（`15.88 s`，`25,182 tok/s`）、`800K`（`66.52 s`，`12,026 tok/s`）与完整 `1,027,066` token（`99.41 s`，`10,332 tok/s`）大海捞针全过、零 OOM；
- **v4 无损全词表 `lm_head` 同步**：彻底消除 TP=8 Rank-4 分数符号（`¾/½/¼`）与 MCP 非数字污染（`repro_057` `0/100`、`decimal_csv` / `mcp_numeric` `16/16`、并行工具调用 `2/2`、`thinking=true/false` 全部通过）。

实测于 2026-12-15（8 × 阿里 ZW-M890P 144 GiB，驱动 `2.2.1`，1.5 TiB RAM，`DeepSeek-V4.1-Flash-1214`）：

| 负载场景 | 持续输出吞吐 | 峰值 / 总吞吐 | 中位 TTFT | 中位 TPOT | P99 ITL |
| --- | ---: | ---: | ---: | ---: | ---: |
| 对话 `~280→785`（`c=1`） | **196.9 tok/s** | 峰值 309 | 172.8 ms | 4.43 ms | 12.94 ms |
| 对话 `~280→785`（`c=16`） | **1,489.9 tok/s** | 峰值 2,730 | 232.5 ms | 7.07 ms | 29.14 ms |
| 对话 `~280→785`（`c=64`） | **3,084.9 tok/s** | 峰值 7,295 | 302.4 ms | 14.92 ms | 64.97 ms |
| 对话 `~280→785`（`c=256`） | **6,711.8 tok/s** | 峰值 16,915 | 842.2 ms | 27.98 ms | 112.81 ms |
| 随机 `4K→512`（`c=64`） | **1,821.3 tok/s** | 总吞吐 16,414 | 617.1 ms | 27.57 ms | 133.61 ms |
| 长输入 `209.5K→64`（0% 命中） | — | **18,432 tok/s/卡** | 10.34 s（均值） | 15.90 ms | 18.97 ms |
| GSP `2K→256`（`c=2048`） | **11,347.5 tok/s** | 总 110,010 / 峰 31,862 | 7.89 s | 96.04 ms | 566.21 ms |
| GSP `192→2048`（`c=2048`，839 万输出，accept 4.98） | **24,641.5 tok/s** | **峰值 34,366** | 3.01 s | 61.04 ms | 212.55 ms |

### 低首字 / 长上下文交互档：`fp8-sglang-ppu-m890p-tp8-cp8-dspark-1m`（TP8+EP8 + Prefill CP8，无 DP）

- 面向 `c ≤ 32–64`、包含 `32K–1M` 长上下文多轮对话的真实线上业务（`scenario: balanced`），用 `TP8+EP8 + Prefill CP8`（8 卡并行 prefill + 统一 Radix 前缀缓存，消除 DP=8 的 `7/8` 缓存碎片未命中）搭配 `--prefill-decode-interval 4 --chunked-prefill-size 32768`；
- 同机 100 条真实生产长上下文回放（`c=8`，输入 `p90=66.4K / max=737.3K`，冷 KV 起点）对比 `DP=8 (PDI=4, C=32K)`：总耗时 **`564.4 s → 103.9 s`（快 `5.43×`）**、**TTFT `p50` `15.27 s → 1.27 s`（降 `12.0×`）**、**TTFT `p90` `73.07 s → 10.19 s`（降 `7.17×`）**、**TTFT `p99` `244.62 s → 22.60 s`（降 `10.83×`）**、单请求实测 Decode `p50` **`45.9 → 83.8 tok/s`（反超 `1.83×`）**；纯冷 `917K` prefill 仅 **`18.42 s`（`49,772 tok/s`，快 `4.72×`）**，混跑 `MAX_FREEZE` `1.01 s`（较 `DP=8 PDI=0` `74.6 s` 降 `74×`）；
- 高并发短/中文本场景（`c = 64–2048`）仍选用 `fp8-sglang-ppu-m890p-dp8-dspark-1m`（已同步启用 `--prefill-decode-interval 4 --chunked-prefill-size 32768`，混跑冻屏从 `74.6 s` 压降至 `912 ms`）。
