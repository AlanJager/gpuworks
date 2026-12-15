#!/usr/bin/env python3
"""Long-context prefill OOM & needle regression test (400K / 800K / 1M tokens on DeepSeek-V4.1-Flash).

Covers the PPU deep_select.py _fallback_fp32_scores + SGLANG_SPARSE_INDEXER_MAX_LOGITS_MB
OOM regression observed at ~392K prompt tokens under 1M context length.
Zero external dependencies; Python 3.6+ compatible.
"""
import argparse
import json
import time
import urllib.request


def run_probe(base_url, model, target_tokens, max_tokens=32):
    # ~37 tokens per line with unique per-line index so prefix caching never cheats between lengths.
    lines = [
        "LogEntry_{0}_{1:06d}: alpha=3.14159 beta=2.71828 gamma=1.41421 status=OK region=cn-hangzhou.".format(
            target_tokens, i
        )
        for i in range(max(1, target_tokens // 37))
    ]
    mid = len(lines) // 2
    needle_val = "7391{0:04d}".format(target_tokens % 10000)
    lines.insert(mid, "IMPORTANT_FACT: NEEDLE_KEY_{0}={1}".format(target_tokens, needle_val))
    prompt = "\n".join(lines) + "\nReturn ONLY the exact value of NEEDLE_KEY_{0} from the log above.".format(
        target_tokens
    )
    payload = json.dumps(
        {
            "model": model,
            "messages": [{"role": "user", "content": prompt}],
            "temperature": 0.0,
            "max_tokens": max_tokens,
            "chat_template_kwargs": {"thinking": False},
        }
    ).encode("utf-8")
    req = urllib.request.Request(
        "{0}/v1/chat/completions".format(base_url.rstrip("/")),
        data=payload,
        headers={"Content-Type": "application/json"},
    )
    t0 = time.time()
    with urllib.request.urlopen(req, timeout=600) as resp:
        res = json.loads(resp.read().decode("utf-8"))
    dt = time.time() - t0
    usage = res.get("usage", {})
    ptok = usage.get("prompt_tokens", 0)
    ctok = usage.get("completion_tokens", 0)
    msg = res["choices"][0]["message"]
    content = (msg.get("content") or "").strip()
    found = needle_val in content
    tps = ptok / max(dt, 1e-6)
    print(
        "[LONGCTX target={0:>7d}] prompt_tok={1:>7d} out_tok={2:>3d} "
        "elapsed={3:6.2f}s prefill_tps={4:8.1f} tok/s needle_ok={5} | out={6!r}".format(
            target_tokens, ptok, ctok, dt, tps, found, content[:80]
        ),
        flush=True,
    )
    if ptok < int(target_tokens * 0.7) or ctok == 0 or not found:
        raise RuntimeError(
            "Long-context probe failed: prompt_tok={0}, out_tok={1}, needle_ok={2}".format(
                ptok, ctok, found
            )
        )
    return {
        "target": target_tokens,
        "prompt_tokens": ptok,
        "out_tokens": ctok,
        "elapsed_s": round(dt, 2),
        "prefill_tps": round(tps, 1),
        "needle_ok": found,
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", default="http://127.0.0.1:30000")
    ap.add_argument("--model", default="deepseek-v4-flash")
    ap.add_argument(
        "--lengths",
        default="400000,800000,1000000",
        help="Comma-separated target prompt token counts",
    )
    args = ap.parse_args()
    results = []
    for raw in args.lengths.split(","):
        s = raw.strip()
        if not s:
            continue
        results.append(run_probe(args.base_url, args.model, int(s)))
    print("LONGCTX_REGRESSION_SUMMARY:", json.dumps(results))
    print("LONGCTX_REGRESSION_PASS")


if __name__ == "__main__":
    main()
