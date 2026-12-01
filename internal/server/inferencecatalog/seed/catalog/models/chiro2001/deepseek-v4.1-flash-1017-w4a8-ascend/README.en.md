# Chiro DeepSeek V4.1 Flash 1017 W4A8

Both profiles use eight Ascend 910B cards on one node, with at least 64 GiB per card, and the ARM64 image `gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1`. Expert parallelism spans all eight cards.

## Prepare the weights

On the compute node, download revision `18291cb3607cef10558c202d6ad8edd62288bab0` of `chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend` from ModelScope. The publisher distributes the two INT8 Engram tables as shards and recommends at least 200 GiB of additional disk space for reassembly. From the downloaded model directory, run the supplied script. [Model card](https://www.modelscope.cn/models/chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend)

```bash
cd engram_int8
bash ./reassemble_engram_weights.sh
```

The script verifies the shards and the reassembled files. In `engram_int8`, confirm that layers 1 and 14 each have both a `.weight.safetensors` file and a `.scale.safetensors` file. Then register the prepared local model directory in GPUWorks. At startup, GPUWorks mounts the directory read-only and the template checks all four files.

## Deploy

1. In the GPUWorks inference template catalog, open the Chiro DeepSeek V4.1 Flash 1017 W4A8 model. For one eight-card instance, select **8×910B · W4A8 · TP8 · DSpark K=3 · 256K · RC2 r1** (`w4a8-vllm-ascend-910b2-tp8-ep8-dspark3-rc2-r1`). For two four-card DP instances, select **8×910B · W4A8 · TP4/EP8/DP2 · DSpark K=5 · 256K · RC2 r1** (`w4a8-vllm-ascend-910b2-tp4-dp2-ep8-dspark5-rc2-r1`).
2. Select the registered model directory and allocate eight whole cards on one node to one replica. Allow about 206 GiB of host memory for the Engram tables, plus memory for processes, the page cache and the operating system. The template sets the container's shared memory size to 512 GiB.
3. Once the service is ready, send a text request and a separate image request to `/v1/chat/completions` to check both input types.

## Serving parameters

| Profile | Context per request (input + output) | Active sequences per DP instance | Tokens per scheduler iteration | Device memory utilization |
| --- | ---: | ---: | ---: | ---: |
| TP4/DP2, DSpark K=5 | 262144 | 4 | 4096 | 0.90 |
| TP8/DP1, DSpark K=3 | 262144 | 32 | 8192 | 0.92 |

Both profiles offload Engram to host memory, use `FULL_DECODE_ONLY` for the main model, run the draft eagerly and enable prefix caching. DP2 shares the Engram tables between its two instances. The KV cache limits how many long requests can run together. Each request can include up to four images.

## Measured performance

The TP4/DP2 profile was deployed on one node with eight 64 GiB Ascend 910B2 cards. After one warm-up request, two text-only requests were measured at each input length, at concurrency 1. Each request generated 220 tokens, with zero additional prefix-cache hits during measurement.

| Input tokens | Mean time to first token (TTFT) | Mean time per output token (TPOT) |
| ---: | ---: | ---: |
| 100,000 | 23.08 s | 27.78 ms/token |
| 200,000 | 48.83 s | 25.55 ms/token |

In a separate single-request run of the TP8/DP1 recipe on eight 910B2 cards, a text prompt of 198,853 tokens generated 8,192 tokens with zero cached prompt tokens. TTFT was 32.96 s and TPOT was 27.0 ms/token.

This measurement comes from the archived Phase H run. Both the archived command and this profile set `--max-num-seqs 32` and `enable_dsa_cp: false`. The archived container launch script supplied the model path, API bind address, port and served model name. GPUWorks supplies these at deployment. This profile has not been redeployed on 64 GiB 910B hardware for this change.
