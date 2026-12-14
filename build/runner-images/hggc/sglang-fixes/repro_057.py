#!/usr/bin/env python3
"""
057 DeepSeek-V4.1-Flash intermittent ¾ / ½ / ¼ / U+FFFD reproduction & acceptance suite.

Zero external dependencies (Python 3 stdlib only). Supports:
  1) --mode fixed   : 4 verbatim numeric/bash/JSON probes (fast sanity check)
  2) --mode chat    : N-request 60K-char long-context numeric stress test via /v1/chat/completions
                      (mirrors Report 057: 3-4 hits / 100 reqs on unpatched ZW-M890P)
  3) --mode raw     : N-request bare /generate (raw input_ids/prompt, bypasses chat template & parser)
  4) --mode all     : fixed + chat (default)

Automatically inspects content, reasoning_content, tool_calls.arguments, and top-5 logprobs
to detect ¾ (69086), ½ (23951), ¼ (32223), U+FFFD (123/124/125), AND flags the exact
TP=8 Rank-4 amplification signature (¾ co-occurring with dead / deb / aaa / ccc in top-5).

Exit code:
  0 -> 0 bad-char hits and 0 request errors (PASS)
  1 -> reproduced bad-char hit(s) or request error(s) (FAIL)
"""

import argparse
import concurrent.futures
import json
import statistics
import sys
import time
import urllib.error
import urllib.request

BAD_CHARS = ("¾", "½", "¼", "\ufffd")
RANK4_SIG_TOKENS = ("dead", "deb", "aaa", "ccc")

FIXED_PROBES = [
    ("curl-m15", "Output ONLY this exact bash command verbatim: curl -s -m 15 http://example.com | head -c 200"),
    ("json-offset", 'Output ONLY this exact JSON verbatim: {"offset": 6, "count": 1313, "version": "V4.41", "coords": [67, 96]}'),
    ("mul-int", "Compute 347 * 289 and output only the integer result."),
    ("num-list", "List the numbers 10, 15, 20, 30, 41, 60, 67, 96, 200, 1313 separated by commas."),
]

STRESS_QUESTIONS = [
    "Write a 5-line bash snippet using `curl -s -m 15`, `head -c 200`, `tail -n 67`, `sleep 6`, and `seq 1 1313`.",
    "Return a JSON object with keys offset=6, limit=200, timeout=15, version='V4.41', coords=[67,96], flags='0|0', code=1313.",
    "Generate a Markdown table with 10 rows of ports (8000..8009), timeouts (15..24), caps (200..290), and versions (V4.41..V4.50).",
    "Write a Python dict mapping 15->'1313', 6->'0|0', 200->'V4.41', 67->'96', plus a loop printing each key and value.",
]

SYS_UNIT = (
    "You are a precise Linux SRE and JSON configuration assistant. "
    "Always preserve exact numeric literals, timeouts (-m 15), byte limits (head -c 200), "
    'offsets ("offset": 6), versions (V4.41), coordinates (67,96), and IDs (1313, 0|0).\n'
)


def _post_json(url: str, payload: dict, timeout: float = 180.0) -> dict:
    data = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=data,
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def _chat_call(base_url: str, model: str, messages: list, max_tokens: int, want_logprobs: bool, timeout: float) -> dict:
    url = f"{base_url.rstrip('/')}/v1/chat/completions"
    payload = {
        "model": model,
        "messages": messages,
        "max_tokens": max_tokens,
        "temperature": 0.0,
    }
    if want_logprobs:
        payload["logprobs"] = True
        payload["top_logprobs"] = 5
    try:
        return _post_json(url, payload, timeout=timeout)
    except urllib.error.HTTPError as e:
        if want_logprobs and e.code in (400, 422):
            payload.pop("logprobs", None)
            payload.pop("top_logprobs", None)
            return _post_json(url, payload, timeout=timeout)
        raise


def _extract_chat_text(obj):
    choice = obj["choices"][0]
    msg = choice.get("message") or {}
    parts = [msg.get("reasoning_content") or "", msg.get("content") or ""]
    for tc in msg.get("tool_calls") or []:
        parts.append(str((tc.get("function") or {}).get("arguments") or ""))
    full_txt = "".join(parts)
    ct = int((obj.get("usage") or {}).get("completion_tokens") or 0)
    lp_hits = []
    for item in ((choice.get("logprobs") or {}).get("content") or []):
        tok = item.get("token") or ""
        if any(c in tok for c in BAD_CHARS):
            top5 = [(t.get("token", ""), round(float(t.get("logprob", 0.0)), 2)) for t in (item.get("top_logprobs") or [])[:5]]
            rank4_sig = any(any(sig in t[0].lower() for sig in RANK4_SIG_TOKENS) for t in top5)
            lp_hits.append({
                "tok": tok,
                "lp": round(float(item.get("logprob", 0.0)), 3),
                "top5": top5,
                "rank4_amp_signature": rank4_sig,
            })
    return full_txt, ct, lp_hits


def run_fixed(args) -> dict:
    print("\n=== [Stage A] Fixed Numeric / Code / JSON Verbatim Probes ===", flush=True)
    hits = 0
    errors = 0
    rows = []
    for name, prompt in FIXED_PROBES:
        t0 = time.perf_counter()
        try:
            obj = _chat_call(
                args.base_url,
                args.model,
                [{"role": "user", "content": prompt}],
                max_tokens=96,
                want_logprobs=not args.no_logprobs,
                timeout=args.timeout,
            )
            dt = time.perf_counter() - t0
            txt, ct, lp_hits = _extract_chat_text(obj)
            found = [c for c in BAD_CHARS if c in txt]
            if found:
                hits += 1
            rows.append({
                "name": name,
                "tokens": ct,
                "latency_s": round(dt, 2),
                "tps": round(ct / max(dt, 1e-6), 1),
                "bad": found,
                "lp_hits": lp_hits[:2],
                "snippet": txt[:140],
            })
            status = "HIT!" if found else "OK"
            print(f"  [{status:4s}] {name:12s} | {ct:3d} tok in {dt:5.2f}s ({ct/max(dt,1e-6):5.1f} tok/s) | bad={found} | {txt[:100]!r}", flush=True)
        except Exception as exc:
            errors += 1
            print(f"  [ERR ] {name:12s} | {exc}", flush=True)
    return {"hits": hits, "errors": errors, "probes": rows}


def run_chat_stress(args) -> dict:
    sys_block = SYS_UNIT * args.sys_repeats
    print(
        f"\n=== [Stage B] 057 Long-Context Numeric Stress Test "
        f"(N={args.num_requests}, c={args.concurrency}, sys_chars={len(sys_block)}, max_tokens={args.max_tokens}) ===",
        flush=True,
    )

    def _one(i: int):
        t0 = time.perf_counter()
        msgs = [
            {"role": "system", "content": sys_block},
            {"role": "user", "content": f"[req #{i}] " + STRESS_QUESTIONS[i % len(STRESS_QUESTIONS)]},
        ]
        obj = _chat_call(
            args.base_url,
            args.model,
            msgs,
            max_tokens=args.max_tokens,
            want_logprobs=not args.no_logprobs,
            timeout=args.timeout,
        )
        dt = time.perf_counter() - t0
        txt, ct, lp_hits = _extract_chat_text(obj)
        found = [c for c in BAD_CHARS if c in txt]
        return i, dt, ct, found, lp_hits, txt

    t_start = time.perf_counter()
    hits = 0
    rank4_hits = 0
    errors = 0
    tot_toks = 0
    latencies = []
    samples = []

    with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
        futs = [ex.submit(_one, i) for i in range(args.num_requests)]
        for done_idx, fut in enumerate(concurrent.futures.as_completed(futs), 1):
            try:
                i, dt, ct, found, lp_hits, txt = fut.result()
                latencies.append(dt)
                tot_toks += ct
                if found:
                    hits += 1
                    has_r4 = any(x.get("rank4_amp_signature") for x in lp_hits)
                    if has_r4:
                        rank4_hits += 1
                    samples.append({
                        "req": i,
                        "found": found,
                        "rank4_amp_signature": has_r4,
                        "lp_hits": lp_hits[:3],
                        "snippet": txt[:200],
                    })
                    tag = " [RANK-4 AMPLIFICATION SIGNATURE!]" if has_r4 else ""
                    print(f"  !! REPRO HIT req #{i:03d}: bad={found}{tag} lp={lp_hits[:1]}", flush=True)
            except Exception as exc:
                errors += 1
                print(f"  [ERR] req failed: {exc}", flush=True)

            if done_idx % max(1, min(20, args.num_requests // 5 or 1)) == 0 or done_idx == args.num_requests:
                wall = time.perf_counter() - t_start
                print(
                    f"  [{done_idx:3d}/{args.num_requests}] toks={tot_toks:6d} hits={hits} "
                    f"rate={hits/max(tot_toks,1):.2e}/tok agg_tps={tot_toks/max(wall,1e-6):.1f} tok/s err={errors}",
                    flush=True,
                )

    wall = time.perf_counter() - t_start
    p50 = round(statistics.median(latencies), 2) if latencies else 0.0
    p95 = round(sorted(latencies)[int(0.95 * (len(latencies) - 1))], 2) if latencies else 0.0
    return {
        "num_requests": args.num_requests,
        "concurrency": args.concurrency,
        "sys_chars": len(sys_block),
        "hits": hits,
        "rank4_signature_hits": rank4_hits,
        "errors": errors,
        "total_completion_tokens": tot_toks,
        "hit_rate_per_token": hits / max(tot_toks, 1),
        "wall_s": round(wall, 2),
        "agg_output_tps": round(tot_toks / max(wall, 1e-6), 1),
        "latency_p50_s": p50,
        "latency_p95_s": p95,
        "samples": samples[:10],
    }


def run_raw_generate(args) -> dict:
    """Bypass chat template / reasoning parser via SGLang native /generate endpoint."""
    url = f"{args.base_url.rstrip('/')}/generate"
    sys_block = SYS_UNIT * args.sys_repeats
    print(
        f"\n=== [Stage C] Bare /generate Bypass Test "
        f"(N={args.num_requests}, c={args.concurrency}, bypasses chat template & parser) ===",
        flush=True,
    )

    def _one(i: int):
        prompt = sys_block + f"\n[req #{i}] " + STRESS_QUESTIONS[i % len(STRESS_QUESTIONS)] + "\nAnswer:\n"
        payload = {
            "text": prompt,
            "sampling_params": {
                "temperature": 0.0,
                "max_new_tokens": args.max_tokens,
            },
        }
        t0 = time.perf_counter()
        obj = _post_json(url, payload, timeout=args.timeout)
        dt = time.perf_counter() - t0
        txt = obj.get("text") or ""
        ct = int((obj.get("meta_info") or {}).get("completion_tokens") or len(txt.split()))
        found = [c for c in BAD_CHARS if c in txt]
        return i, dt, ct, found, txt

    t_start = time.perf_counter()
    hits = 0
    errors = 0
    tot_toks = 0
    samples = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
        futs = [ex.submit(_one, i) for i in range(args.num_requests)]
        for done_idx, fut in enumerate(concurrent.futures.as_completed(futs), 1):
            try:
                i, dt, ct, found, txt = fut.result()
                tot_toks += ct
                if found:
                    hits += 1
                    samples.append({"req": i, "found": found, "snippet": txt[:200]})
                    print(f"  !! RAW /generate HIT req #{i:03d}: bad={found}", flush=True)
            except Exception as exc:
                errors += 1
                print(f"  [ERR] raw req failed: {exc}", flush=True)
            if done_idx % max(1, min(20, args.num_requests // 5 or 1)) == 0 or done_idx == args.num_requests:
                wall = time.perf_counter() - t_start
                print(
                    f"  [{done_idx:3d}/{args.num_requests}] toks={tot_toks:6d} hits={hits} "
                    f"rate={hits/max(tot_toks,1):.2e}/tok agg_tps={tot_toks/max(wall,1e-6):.1f} tok/s err={errors}",
                    flush=True,
                )

    wall = time.perf_counter() - t_start
    return {
        "num_requests": args.num_requests,
        "hits": hits,
        "errors": errors,
        "total_completion_tokens": tot_toks,
        "hit_rate_per_token": hits / max(tot_toks, 1),
        "wall_s": round(wall, 2),
        "agg_output_tps": round(tot_toks / max(wall, 1e-6), 1),
        "samples": samples[:10],
    }


def main():
    ap = argparse.ArgumentParser(description="057 DeepSeek-V4.1-Flash ¾/½/¼ reproduction & acceptance suite")
    ap.add_argument("--base-url", default="http://127.0.0.1:30000", help="OpenAI / SGLang server base URL")
    ap.add_argument("--model", default="deepseek-v4-flash", help="Served model name")
    ap.add_argument("--mode", choices=("all", "fixed", "chat", "raw"), default="all", help="Test mode")
    ap.add_argument("--num-requests", type=int, default=100, help="Number of stress requests")
    ap.add_argument("--concurrency", type=int, default=8, help="Concurrent workers (use 1 for serial repro)")
    ap.add_argument("--max-tokens", type=int, default=128, help="max_tokens per stress request")
    ap.add_argument("--sys-repeats", type=int, default=220, help="System prompt repeats (220 ≈ 50K chars, 260 ≈ 60K chars)")
    ap.add_argument("--timeout", type=float, default=180.0, help="Per-request HTTP timeout (s)")
    ap.add_argument("--no-logprobs", action="store_true", help="Disable logprobs/top_logprobs request")
    ap.add_argument("--json-out", default="", help="Optional path to save structured JSON report")
    args = ap.parse_args()

    report = {
        "base_url": args.base_url,
        "model": args.model,
        "mode": args.mode,
        "timestamp": time.strftime("%Y-%m-%d %H:%M:%S"),
    }

    total_hits = 0
    total_errors = 0

    if args.mode in ("all", "fixed"):
        r = run_fixed(args)
        report["fixed"] = r
        total_hits += r["hits"]
        total_errors += r["errors"]

    if args.mode in ("all", "chat"):
        r = run_chat_stress(args)
        report["chat"] = r
        total_hits += r["hits"]
        total_errors += r["errors"]

    if args.mode == "raw":
        r = run_raw_generate(args)
        report["raw"] = r
        total_hits += r["hits"]
        total_errors += r["errors"]

    report["total_hits"] = total_hits
    report["total_errors"] = total_errors
    report["verdict"] = "PASS" if (total_hits == 0 and total_errors == 0) else "FAIL"

    print("\n" + "=" * 72)
    print(f"VERDICT: {report['verdict']} | total_hits={total_hits} | total_errors={total_errors}")
    if "chat" in report:
        c = report["chat"]
        print(
            f"CHAT SUMMARY: hits={c['hits']}/{c['num_requests']} (rank4_sig={c['rank4_signature_hits']}) | "
            f"toks={c['total_completion_tokens']} | rate={c['hit_rate_per_token']:.2e}/tok | "
            f"agg_tps={c['agg_output_tps']} tok/s | p50={c['latency_p50_s']}s p95={c['latency_p95_s']}s"
        )
        for s in c["samples"][:5]:
            print("  SAMPLE:", json.dumps(s, ensure_ascii=False))
    print("=" * 72)

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump(report, f, ensure_ascii=False, indent=2)
        print(f"Saved JSON report to {args.json_out}")

    sys.exit(0 if report["verdict"] == "PASS" else 1)


if __name__ == "__main__":
    main()
