# Chiro DeepSeek V4.1 Flash 1017 W4A8

适用于单机 8 张 Ascend 910B 系列卡，每卡至少 64 GiB。单个部署副本使用 TP4、DP2 和跨 8 张卡的专家并行。GPUWorks Runner 使用 `gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1`，已验证 ARM64 镜像。

## 准备权重

下载 ModelScope 仓库 `chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend` 的 `18291cb3607cef10558c202d6ad8edd62288bab0` 版本到计算节点。两张 INT8 Engram 权重表以分片发布，下载完毕后在模型目录的 `engram_int8` 子目录运行随仓库发布的脚本。发布方建议为重组额外保留至少 200 GiB 磁盘空间。 [模型发布页](https://www.modelscope.cn/models/chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend)

```bash
cd engram_int8
bash ./reassemble_engram_weights.sh
```

脚本会校验分片及重组后的文件。确认 `engram_int8` 中第 1 层和第 14 层的 `.weight.safetensors` 与 `.scale.safetensors` 都存在，然后在 GPUWorks 中注册已准备好的本地模型目录。启动时平台将权重目录只读挂载，模板会检查这四个文件。

## 部署

1. 在 GPUWorks 的推理模板页面打开 Chiro DeepSeek V4.1 Flash 1017 W4A8，选择 `910B×8 · W4A8 · TP4/EP8/DP2 · DSpark K=5 · RC2 r1`。
2. 选择已注册的模型目录和单机整卡部署，给一个副本分配 8 张卡。主机需能容纳约 206 GiB 的 Engram 表，以及进程、页缓存和系统开销。部署的共享内存使用模板声明的 512 GiB。
3. 服务就绪后，通过 `/v1/chat/completions` 分别发一条文本和一条带图请求，验证两种输入。

## 启动参数

- 上下文上限 262144 token。每轮调度最多 4096 token，每个 DP 实例最多 4 个运行请求，显存利用率为 0.90。
- Engram 放在主机内存，由两个 DP 实例共享。主模型使用 `FULL_DECODE_ONLY`，DSpark 每轮提出 5 个草稿 token，草稿即时执行。
- 启用前缀缓存，每条请求最多 4 张图片。性能复测用纯文本请求，图片单独做功能验证。

## 实测参考

在单机 8 张 Ascend 910B2（每卡 64 GiB）上使用上述配置部署。先预热一次，正式测试每条输出 220 token，前缀缓存命中增量为 0。并发 1 时，每种长度测了两条纯文本请求。

- 输入 100,000 token，平均 TTFT 为 23.08 秒，平均 TPOT 为 27.78 ms/token。
- 输入 200,000 token，平均 TTFT 为 48.83 秒，平均 TPOT 为 25.55 ms/token。
