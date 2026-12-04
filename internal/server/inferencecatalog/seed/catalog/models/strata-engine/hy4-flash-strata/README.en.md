# Tencent Hy4-Flash (Strata)

Tencent's [Hy4-Flash](https://huggingface.co/tencent/Hy4-flash) (a 220B MoE with about 12B active per token with an Engram lookup table, Tencent Hy license), run in [Strata](https://github.com/Niko1221/Strata)'s native `.strata` format on its dedicated `strata-hy4` engine: the experts live mostly in host RAM, the card caches the active ones, and the 67.6 GB Engram lookup table streams from the SSD. A card with 8 GB of VRAM runs it.

**The CPU must support AVX2.** The CPU computes the experts that do not fit in VRAM; Strata's prebuilt engine is compiled for AVX2 and switches to 512-bit kernels at run time where AVX-512 is present. On an older CPU without AVX2 the engine can exit with an illegal instruction; `grep -c avx2 /proc/cpuinfo` shows whether a node's CPU has it.

The weights come from [strata-engine/Hy4-Flash-Strata](https://huggingface.co/strata-engine/Hy4-Flash-Strata) at the pinned commit `995bac227ab7e0d221772be641e2b5954a9fac06`; the ModelScope repository of the same name is a byte-identical copy (its files match the SHA-256 values Strata 0.2.24 pins).

## Built-in profiles

| Profile | Model file | Host RAM | Notes |
| --- | ---: | ---: | --- |
| SQ-64 · 62 GB | 62.0 GB | 64 GB and up | The flagship and the smallest |
| SQ-96 · 90 GB | 89.6 GB | 96 GB and up | Closer to the full model |
| SQ-128 · 114 GB | 113.7 GB | 128 GB and up | The closest to the full model |

Every profile also needs the Engram lookup table (67.6 GB, on the SSD); the repository also holds a picture reader (0.9 GB) that the current engine does not use. Host RAM is not part of admission (known issue T109), so pick a node with enough memory from the table. Every card needs at least 8 GiB of VRAM.

The image is the same as for Qwen3.8-Flash-Next (Strata): `quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.2.24-r2`.

## Downloading the weights

The platform downloads a repository, and the template declares the whole one (three sizes, the Engram table and the picture reader, 334 GB); setup then picks the size named by `--model=`. To use one size only, download the three files you need on the node and **register an existing directory on the node**, for example SQ-64:

```bash
hf download strata-engine/Hy4-Flash-Strata --revision 995bac227ab7e0d221772be641e2b5954a9fac06 \
  --include Hy4-Flash-SQ-64.strata --include Hy4-Flash-Engram-Q8.strata --include Hy4-Flash-Vision.strata \
  --include README.md --local-dir /opt/gpuworks/models/hy4-flash-strata
```

That is about 131 GB.

The tokenizer and chat template come out of the `.strata` pack itself (setup runs `strata-hy4 --export-tokenizer` on the first start); nothing else is downloaded.

## Arguments

| Argument | Template value | Notes |
| --- | --- | --- |
| `--vision` | `no` | The Hy4 engine in the image (0.1.67) does not read pictures yet; the template turns image input off explicitly and declares text only |
| Context | Not set; Strata's default is 128K | Add `--context N` to the custom arguments; the model supports up to 1M |

The Hy4 engine serves one request at a time and does not take `--parallel`; requests that arrive together wait in Strata's queue.

## Measurements

2026-12-04 on a Vast.ai RTX 6000 Ada 48 GB (118 GB RAM, container disk), SQ-64, deployed through the platform: text chat works (thinking and answer split), about 6–8 tok/s decode for a single request and about 2 s to the first token. That is well below the 37–47 tok/s upstream measured on an RTX 4090D with 128 GB of RAM. We suspect that with SQ-64 in RAM this machine cannot cache the whole Engram table and reads it from the container disk at random, but did not investigate further. Keep the Engram table on a local NVMe drive and give the node enough RAM.

## Metrics

The same as the other Strata templates: `/metrics` answers Prometheus text under vLLM's metric names, and the template reads it with the built-in vLLM mapping.
