# Qwen-Audio-3.1-Jev-Tiny

Qwen-Audio-3.1-Jev-Tiny 是千问音频团队开源的轻量级音频决策模型，由约 160M 参数的音频编码器、`Qwen3.5-0.8B` 语言主干与三类专用决策头（Choice / Noul / Score）组成。模型移除了自回归文本输出头，在一次前向计算中结合 1–2 段音频与结构化问题，直接输出候选项概率分布、命题成立概率或有序等级评分。

## 三种音频决策任务

| 类型 | criteria | 回答 |
|---|---|---|
| `choice` | 选项名 → 描述的有序对象（2–64 项） | `choice` 选中项与 `probabilities` 各项概率 |
| `noul` | 可省略；默认判断命题真/假 | `noul` 命题成立概率（0–1） |
| `score` | 有序等级描述列表（2–10 档） | `score` 期望等级、`probabilities` 与可选 `mapped_score` |

## 调用方式

- **试炼场对话**（`POST /v1/chat/completions`）：在「试炼场 → 对话」中上传 1–2 段 WAV 音频并输入自然语言问题（如乐器分类、说话人一致性判断或 1–5 分听感评分），直接返回单次前向决策结果与概率条形分布。
- **标准决策接口**（`POST /v1/systemone`）：遵循 System One 协议，通过 `audios` 传入 1–2 个 `data:audio/wav;base64,...` 音频与 `questions` 对象，直接返回 JSON 概率结果。

```bash
curl "$GPUWORKS_URL/v1/systemone" -H "Authorization: Bearer $GPUWORKS_API_KEY" -H "Content-Type: application/json" -d '{
  "model": "<服务名>",
  "state": "instrument classification",
  "audios": ["data:audio/wav;base64,<BASE64_WAV>"],
  "questions": {
    "instrument": {
      "type": "choice",
      "instructions": "What instrument is playing in audio_0?",
      "criteria": {"bass": "Bass guitar", "guitar": "Acoustic or electric guitar", "vocal": "Human singing"}
    }
  }
}'
```

## 说明

- BF16 权重体积约 1.88 GB，单卡显存需求至少 6 GiB，需 NVIDIA Ampere 及以上架构（CC >= 8.0）以获得原生 BF16 支持。
- 内置运行时原生解码 PCM / IEEE float WAV 音频，无需额外安装 ffmpeg。
- 模型代码随权重仓库分发，运行时按模板钉住的 SHA-256 校验后加载。
- 权重许可：CC BY-NC-SA 4.0（含非商业使用限制）。
- 开源仓库：<https://github.com/QwenAudio/Qwen-Audio-Jev>
