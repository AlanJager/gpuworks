# Chiro DeepSeek V4.1 Flash 1017 W4A8

This profile uses eight Ascend 910B cards on one node, with at least 64 GiB per card. Each deployment replica uses TP4 and DP2, with expert parallelism across all eight cards. The ARM64 image was verified with GPUWorks Runner `gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1`.

## Prepare the weights

On the compute node, download revision `18291cb3607cef10558c202d6ad8edd62288bab0` of `chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend` from ModelScope. The publisher distributes the two INT8 Engram tables as shards and recommends at least 200 GiB of additional disk space for reassembly. From the downloaded model directory, run the supplied script. [Model card](https://www.modelscope.cn/models/chiro2001/DeepSeek-V4.1-Flash-1017-w4a8-Ascend)

```bash
cd engram_int8
bash ./reassemble_engram_weights.sh
```

The script verifies the shards and the reassembled files. In `engram_int8`, confirm that layers 1 and 14 each have both a `.weight.safetensors` file and a `.scale.safetensors` file. Then register the prepared local model directory in GPUWorks. At startup, GPUWorks mounts the directory read-only and the template checks all four files.

## Deploy

1. In the GPUWorks inference template catalog, open the Chiro DeepSeek V4.1 Flash 1017 W4A8 model and select `8×910B · W4A8 · TP4/EP8/DP2 · DSpark K=5 · RC2 r1`.
2. Select the registered model directory and allocate eight whole cards on one node to one replica. Allow about 206 GiB of host memory for the Engram tables, plus memory for processes, the page cache and the operating system. The template sets the container's shared memory size to 512 GiB.
3. Once the service is ready, send a text request and a separate image request to `/v1/chat/completions` to check both input types.

## Serving parameters

- The context limit is 262144 tokens. Each scheduler iteration has a 4096-token budget, each DP instance allows up to four running requests, and the GPU memory utilization setting is 0.90.
- The two DP instances share the Engram tables in host memory. The main model uses `FULL_DECODE_ONLY`. DSpark proposes five tokens per step and runs the draft in eager mode.
- Prefix caching is enabled. Each request can include up to four images. The performance measurements below used text-only requests. Image input was checked separately.

## Measured performance

The profile was deployed on one node with eight 64 GiB Ascend 910B2 cards. After one warm-up request, two text-only requests were measured at each input length, at concurrency 1. Each request generated 220 tokens, with zero additional prefix-cache hits during measurement.

| Input tokens | Mean time to first token (TTFT) | Mean time per output token (TPOT) |
| ---: | ---: | ---: |
| 100,000 | 23.08 s | 27.78 ms/token |
| 200,000 | 48.83 s | 25.55 ms/token |
