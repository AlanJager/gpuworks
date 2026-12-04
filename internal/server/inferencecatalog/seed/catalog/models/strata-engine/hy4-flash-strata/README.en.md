# Tencent Hy4-Flash (Strata)

Tencent's [Hy4-Flash](https://huggingface.co/tencent/Hy4-flash) (a 220B multimodal MoE with an Engram lookup table, Tencent Hy license), run in [Strata](https://github.com/Niko1221/Strata)'s native `.strata` format on its dedicated `strata-hy4` engine: the experts live mostly in host RAM, the card caches the active ones, and the 67.6 GB Engram lookup table streams from the SSD. A card with 8 GB of VRAM runs it.

The weights come from [strata-engine/Hy4-Flash-Strata](https://huggingface.co/strata-engine/Hy4-Flash-Strata) at the pinned commit `995bac227ab7e0d221772be641e2b5954a9fac06`; the ModelScope repository of the same name is a byte-identical copy (its files match the SHA-256 values Strata 0.2.24 pins).

## Built-in profiles

| Profile | Model file | Host RAM | Notes |
| --- | ---: | ---: | --- |
| SQ-64 · 62 GB | 62.0 GB | 64 GB and up | The flagship and the smallest |
| SQ-96 · 90 GB | 89.6 GB | 96 GB and up | Closer to the full model |
| SQ-128 · 114 GB | 113.7 GB | 128 GB and up | The closest to the full model |

Every profile also needs the Engram lookup table (67.6 GB, on the SSD) and the picture reader (0.9 GB). Host RAM is not part of admission (known issue T109), so pick a node with enough memory from the table. Every card needs at least 8 GiB of VRAM.

The image is the same as for Qwen3.8-Flash-Next (Strata): `quay.io/gpuworks/gpuworks-runner:cuda13.0-strata0.2.24-r1`.

## Downloading the weights

The platform downloads a repository, and the template declares the whole one (three sizes, the Engram table and the picture reader, 334 GB); setup then picks the size named by `--model=`. To use one size only, download the three files you need on the node and **register an existing directory on the node**, for example SQ-64:

```bash
hf download strata-engine/Hy4-Flash-Strata --revision 995bac227ab7e0d221772be641e2b5954a9fac06 \
  --include Hy4-Flash-SQ-64.strata --include Hy4-Flash-Engram-Q8.strata --include Hy4-Flash-Vision.strata \
  --include README.md --local-dir /opt/gpuworks/models/hy4-flash-strata
```

That is about 131 GB.

The tokenizer is not in this repository: on the first start setup downloads `tokenizer.json` and `chat_template.jinja` from `tencent/Hy4-flash`, so the node needs access to Hugging Face.

## Arguments

| Argument | Template value | Notes |
| --- | --- | --- |
| `--vision` | `yes` | Image input |
| Context | Not set; Strata's default is 128K | Add `--context N` to the custom arguments; the model supports up to 1M |

The Hy4 engine serves one request at a time and does not take `--parallel`; requests that arrive together wait in Strata's queue.

## Metrics

The same as the other Strata templates: `/metrics` answers Prometheus text under vLLM's metric names, and the template reads it with the built-in vLLM mapping.
