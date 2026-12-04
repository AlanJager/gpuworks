# Qwen-Audio-3.1-Jev

Qwen-Audio-3.1-Jev is an open-weight audio decision model from the Qwen Audio team, combining a ~636M audio encoder, a `Qwen3.5-35B-A3B` MoE backbone (~3B active parameters per token), and three dedicated decision heads (`choice`, `noul`, `score`). It removes the autoregressive language-modeling head and returns calibrated candidate distributions, proposition probabilities, or ordered scores in a single forward pass over 1–2 audio clips.

## Question types

| Type | criteria | Answer |
|---|---|---|
| `choice` | Ordered object of option name → description (2–64 options) | `choice` top option and `probabilities` |
| `noul` | Optional; defaults to true/false proposition evaluation | `noul` probability that the proposition holds (0–1) |
| `score` | Ordered list of level descriptions (2–10 levels) | `score` expected level, `probabilities`, and optional `mapped_score` |

## Calling it

- **Playground Chat** (`POST /v1/chat/completions`): attach 1–2 WAV clips via `input_audio` and ask a Choice, Noul, or Score question in natural language or JSON.
- **System One API** (`POST /v1/systemone`): send 1–2 `data:audio/wav;base64,...` entries in `audios` alongside typed `questions` to receive raw JSON probabilities.

```bash
curl "$GPUWORKS_URL/v1/systemone" -H "Authorization: Bearer $GPUWORKS_API_KEY" -H "Content-Type: application/json" -d '{
  "model": "<service name>",
  "state": "speaker verification",
  "audios": ["data:audio/wav;base64,<REF_WAV>", "data:audio/wav;base64,<CMP_WAV>"],
  "questions": {
    "same_speaker": {
      "type": "noul",
      "instructions": "Are audio_0 and audio_1 spoken by the same speaker?"
    }
  }
}'
```

## Notes

- Weight size is ~69.7 GB (~64.9 GiB, BF16); requires a single NVIDIA Ampere+ GPU (CC >= 8.0) with at least 80 GiB memory (e.g. A100 80G, H100, H20, H20-3e).
- Decodes PCM and IEEE-float WAV files natively without requiring ffmpeg.
- Model code ships with the weights (`configuration_jev.py`, `audio_jev.py`, `modeling_jev.py`); the runtime verifies each file against the SHA-256 pinned in the template before executing it.
- License: CC BY-NC-SA 4.0 (non-commercial).
- Upstream repository: <https://github.com/QwenAudio/Qwen-Audio-Jev>
