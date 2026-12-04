# Tencent Hy4-Flash（Strata）

腾讯的 [Hy4-Flash](https://huggingface.co/tencent/Hy4-flash)（220B 总参数、每 token 约 12B 激活的 MoE，带 Engram 查找表，腾讯 Hy 许可），用 [Strata](https://github.com/Niko1221/Strata) 的原生 `.strata` 格式和它专用的 `strata-hy4` 引擎运行：专家主要放在宿主机内存里，显卡缓存正在用的专家，67.6 GB 的 Engram 查找表直接从 SSD 流式读取。8 GB 显存的卡就能跑。

**CPU 需要支持 AVX2。** 显存放不下的专家由 CPU 计算，Strata 预编译的引擎按 AVX2 编译，运行时有 AVX-512 会改用 512 位内核。不支持 AVX2 的老 CPU 上引擎可能以 illegal instruction 退出；可以用 `grep -c avx2 /proc/cpuinfo` 确认节点 CPU 是否支持。

权重来自 [strata-engine/Hy4-Flash-Strata](https://huggingface.co/strata-engine/Hy4-Flash-Strata) 的固定提交 `995bac227ab7e0d221772be641e2b5954a9fac06`；ModelScope 上的同名仓库是逐字节一致的副本（文件的 SHA-256 与 Strata 0.2.24 钉住的一致）。

## 内置规格

| 规格 | 模型文件 | 宿主机内存 | 说明 |
| --- | ---: | ---: | --- |
| SQ-64 · 62 GB | 62.0 GB | 64 GB 起 | 主推，最小的一档 |
| SQ-96 · 90 GB | 89.6 GB | 96 GB 起 | 精度更接近原模型 |
| SQ-128 · 114 GB | 113.7 GB | 128 GB 起 | 最接近原模型 |

每档都另外需要 Engram 查找表（67.6 GB，放在 SSD 上）；仓库里还有图像编码器（0.9 GB），目前的引擎用不上。宿主机内存目前不参与准入（已知问题 T109），请按上表选内存足够的节点。每张卡至少 8 GiB 显存。

镜像与 Qwen3.8-Flash-Next（Strata）相同：`quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.2.24-r1`。

## 权重下载

平台按仓库下载权重，模板声明的是整个仓库（三种大小、Engram 表和图像编码器，共 334 GB），setup 再按 `--model=` 取所需的那个大小。如果只用一种大小，推荐在节点上只下需要的三个文件，再用「登记节点上已有目录」登记，例如 SQ-64：

```bash
hf download strata-engine/Hy4-Flash-Strata --revision 995bac227ab7e0d221772be641e2b5954a9fac06 \
  --include Hy4-Flash-SQ-64.strata --include Hy4-Flash-Engram-Q8.strata --include Hy4-Flash-Vision.strata \
  --include README.md --local-dir /opt/gpuworks/models/hy4-flash-strata
```

这样是约 131 GB。

分词器和对话模板直接从 `.strata` 包里导出（首次启动时 setup 执行 `strata-hy4 --export-tokenizer`），不需要另外下载。

## 参数

| 参数 | 模板取值 | 说明 |
| --- | --- | --- |
| `--vision` | `no` | 镜像里的 Hy4 引擎（0.1.67）还不能读图，模板显式关闭图像输入，只声明文本 |
| 上下文 | 不写，Strata 默认 128K | 自定义参数里写 `--context N` 修改，模型最长 1M |

Hy4 引擎一次只服务一个请求，不支持 `--parallel`，同时到达的请求在 Strata 内排队。

## 实测

2026-12-04，Vast.ai 上的 RTX 6000 Ada 48 GB（118 GB 内存，容器磁盘），SQ-64，经平台部署：文本对话正常（思考与回答分开），单请求解码约 6～8 tok/s，首 token 约 2 秒。这明显低于上游在 128 GB 内存的 RTX 4090D 上测得的 37～47 tok/s。我们推测原因是这台机器的内存放下 SQ-64 后缓存不下整张 Engram 表、只能从容器磁盘随机读，但没有进一步排查。部署时建议把 Engram 表放在本地 NVMe 上，并给节点留足内存。

## 监控指标

与其他 Strata 模板相同：`/metrics` 以 vLLM 的指标名返回 Prometheus 文本，模板按 vLLM 的内置映射读取。
