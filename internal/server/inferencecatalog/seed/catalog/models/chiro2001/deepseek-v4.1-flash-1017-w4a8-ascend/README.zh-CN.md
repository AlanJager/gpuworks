# Chiro DeepSeek V4.1 Flash 1017 W4A8

两个档位均使用单机 8 张 Ascend 910B 系列卡，每卡至少 64 GiB，专家并行跨 8 张卡。ARM64 镜像为 `gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1`。

## 准备权重

下载 ModelScope 仓库 `chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend` 的 `18291cb3607cef10558c202d6ad8edd62288bab0` 版本到计算节点。两张 INT8 Engram 权重表以分片发布，下载完毕后在模型目录的 `engram_int8` 子目录运行随仓库发布的脚本。发布方建议为重组额外保留至少 200 GiB 磁盘空间。 [模型发布页](https://www.modelscope.cn/models/chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend)

```bash
cd engram_int8
bash ./reassemble_engram_weights.sh
```

脚本会校验分片及重组后的文件。确认 `engram_int8` 中第 1 层和第 14 层的 `.weight.safetensors` 与 `.scale.safetensors` 都存在，然后在 GPUWorks 中注册已准备好的本地模型目录。启动时平台将权重目录只读挂载，模板会检查这四个文件。

## 部署

1. 在 GPUWorks 的推理模板页面打开 Chiro DeepSeek V4.1 Flash 1017 W4A8。要让 8 张卡共同运行一个实例，选择 **910B×8 · W4A8 · TP8 · DSpark K=3 · 256K · RC2 r1**（`w4a8-vllm-ascend-910b2-tp8-ep8-dspark3-rc2-r1`）。要运行两个四卡 DP 实例，选择 **910B×8 · W4A8 · TP4/EP8/DP2 · DSpark K=5 · 256K · RC2 r1**（`w4a8-vllm-ascend-910b2-tp4-dp2-ep8-dspark5-rc2-r1`）。
2. 选择已注册的模型目录和单机整卡部署，给一个副本分配 8 张卡。主机需能容纳约 206 GiB 的 Engram 表，以及进程、页缓存和系统开销。部署的共享内存使用模板声明的 512 GiB。
3. 服务就绪后，通过 `/v1/chat/completions` 分别发一条文本和一条带图请求，验证两种输入。

## 启动参数

| 档位 | 单请求上下文（输入＋输出） | 每个 DP 实例的活跃序列上限 | 每轮调度 token 上限 | 每卡显存利用率 |
| --- | ---: | ---: | ---: | ---: |
| TP4/DP2，DSpark K=5 | 262144 | 4 | 4096 | 0.90 |
| TP8/DP1，DSpark K=3 | 262144 | 32 | 8192 | 0.92 |

两个档位都将 Engram 卸载到主机内存，主模型使用 `FULL_DECODE_ONLY`，草稿即时执行，并启用前缀缓存。DP2 的两个实例共享 Engram 表。同时运行的长请求数受 KV 缓存容量限制。每条请求最多可携带 4 张图片。

## 实测参考

TP4/DP2 档位在单机 8 张 Ascend 910B2（每卡 64 GiB）上部署。先预热一次，正式测试每条输出 220 token，前缀缓存命中增量为 0。并发 1 时，每种长度测了两条纯文本请求。

- 输入 100,000 token，平均 TTFT 为 23.08 秒，平均 TPOT 为 27.78 ms/token。
- 输入 200,000 token，平均 TTFT 为 48.83 秒，平均 TPOT 为 25.55 ms/token。

TP8/DP1 配方在 8 张 910B2 上另测了 1 条单并发纯文本请求，实际输入 198,853 token，输出 8,192 token，前缀命中 0 token。TTFT 为 32.96 秒，TPOT 为 27.0 ms/token。

这条数据来自归档中的阶段 H。历史命令与本档位均设置 `--max-num-seqs 32` 和 `enable_dsa_cp: false`。历史容器的启动脚本指定了模型路径、API 监听地址、端口和对外模型名，模板部署时由 GPUWorks 提供这些值。本次修改未在 64 GiB 的 910B 上重新部署。
