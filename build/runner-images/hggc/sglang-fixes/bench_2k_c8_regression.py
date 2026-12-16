#!/usr/bin/env python3
"""2K-prompt c=8 Output-Length, Decimal/Digit & MCP Numeric Tool-Call Regression Suite.

Tests three exact failure modes reported by user:
  1) Decimal / digit outputs becoming shorter than expected when max_tokens is not tightly capped
  2) MCP / OpenAI tool_calls requiring numeric parameters returning non-digits or invalid JSON
  3) Intermittent 057 bad characters (¾ / ½ / ¼ / U+FFFD) & throughput/latency at 2K c=8
"""

import concurrent.futures
import json
import re
import statistics
import sys
import time
import urllib.error
import urllib.request

BAD_CHARS = ("¾", "½", "¼", "\ufffd")

# ~55 tokens per block -> 36 repeats ~= 2,000 tokens of realistic SRE/MCP technical context
CTX_BLOCK = (
    "Service telemetry specification revision V4.41: collector timeout -m 15, "
    "payload inspection head -c 200, pagination offset 6, shard count 67, "
    "memory ceiling 96.00 GiB, batch cap 1313, latency budget 12.3456 ms, "
    "retry backoff 0.0250 s, and health probe ratio 0.9995 across 8 ranks. "
)

MCP_TOOLS = [
    {
        "type": "function",
        "function": {
            "name": "mcp_query_metrics",
            "description": "Query cluster telemetry metrics with strict numeric parameters.",
            "parameters": {
                "type": "object",
                "properties": {
                    "port": {"type": "integer", "description": "Service TCP port"},
                    "timeout_sec": {"type": "integer", "description": "Timeout in seconds"},
                    "offset": {"type": "integer", "description": "Row offset"},
                    "limit": {"type": "integer", "description": "Max rows to return"},
                    "threshold": {"type": "number", "description": "Alert threshold decimal"},
                    "sample_rate": {"type": "number", "description": "Sampling rate decimal"},
                },
                "required": ["port", "timeout_sec", "offset", "limit", "threshold", "sample_rate"],
            },
        },
    }
]


def _post_json(url: str, payload: dict, timeout: float = 180.0) -> dict:
    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def _build_cases(num_reqs: int = 24):
    ctx = (CTX_BLOCK * 36).strip()  # ~2,000 tokens
    cases = []
    for i in range(num_reqs):
        kind = i % 3
        if kind == 0:
            # Decimal table & numeric precision (NO short max_tokens cap)
            prompt = (
                f"{ctx}\n\n"
                f"[Task #{i}] Output a 16-row CSV (header + 16 data rows, id 1 to 16) with columns: "
                "id,port,timeout_ms,ratio_6dp,version. "
                "Start port at 8001 (+1 per row), timeout_ms at 15.2500 (+1.1250 per row, 4 decimals), "
                "ratio_6dp at 0.123456 (+0.010101 per row, 6 decimals), version V4.41 to V4.56. "
                "Output all 16 rows completely without abbreviating or using ellipsis."
            )
            cases.append(("decimal_csv", prompt, None))
        elif kind == 1:
            # MCP tool call with strict numeric arguments
            prompt = (
                f"{ctx}\n\n"
                f"[Task #{i}] Call the tool `mcp_query_metrics` with exact numeric values: "
                "port=8642, timeout_sec=15, offset=6, limit=200, threshold=96.4125, sample_rate=0.0625. "
                "All numeric fields MUST be JSON numbers (not strings)."
            )
            cases.append(("mcp_numeric", prompt, MCP_TOOLS))
        else:
            # Unconstrained numeric sequence + arithmetic (checks truncation / short output)
            prompt = (
                f"{ctx}\n\n"
                f"[Task #{i}] First compute 347 * 289 = ? and 1313 * 67 = ?. "
                "Then output every integer from 101 to 180 inclusive, formatted as `k: val` where "
                "val = k + 0.125 (exact 3 decimal places), one per line. Do not skip any line."
            )
            cases.append(("digit_seq", prompt, None))
    return cases


def _validate_case(kind: str, obj: dict) -> dict:
    choice = obj["choices"][0]
    msg = choice.get("message") or {}
    content = (msg.get("content") or "")
    reasoning = (msg.get("reasoning_content") or "")
    tcs = msg.get("tool_calls") or []
    tc_args_raw = " ".join(str((tc.get("function") or {}).get("arguments") or "") for tc in tcs)
    full_text = "\n".join([reasoning, content, tc_args_raw])

    usage = obj.get("usage") or {}
    in_tok = int(usage.get("prompt_tokens") or 0)
    out_tok = int(usage.get("completion_tokens") or 0)
    finish_reason = choice.get("finish_reason") or ""

    bad_chars = [c for c in BAD_CHARS if c in full_text]
    ctrl_chars = [hex(ord(c)) for c in full_text if ord(c) < 32 and c not in "\n\r\t"]
    empty_total = (out_tok == 0) or (not full_text.strip())
    empty_content = (not content.strip()) and (not tcs)
    issues = []
    if empty_total:
        issues.append("EMPTY_TOTAL")
    elif empty_content:
        issues.append(f"EMPTY_CONTENT(reason_len={len(reasoning)},fin={finish_reason})")
    if ctrl_chars:
        issues.append(f"CTRL_CHARS:{ctrl_chars[:4]}")
    if bad_chars:
        issues.append(f"BAD_CHARS:{bad_chars}")

    if not empty_total and not empty_content:
        if kind == "decimal_csv":
            # Check we got 16 rows with 6-decimal numbers and no non-digit corruption
            data_lines = [ln.strip() for ln in content.splitlines() if re.match(r"^\d+,", ln.strip())]
            dec6 = re.findall(r"\b0\.\d{6}\b", content)
            if len(data_lines) < 16:
                issues.append(f"short_csv_rows:{len(data_lines)}/16")
            elif len(dec6) < 16:
                issues.append(f"short_decimal_precision:{len(dec6)}/16")
        elif kind == "mcp_numeric":
            expected = {
                "port": 8642,
                "timeout_sec": 15,
                "offset": 6,
                "limit": 200,
                "threshold": 96.4125,
                "sample_rate": 0.0625,
            }
            parsed = None
            if tcs:
                raw = (tcs[0].get("function") or {}).get("arguments")
                if isinstance(raw, dict):
                    parsed = raw
                elif isinstance(raw, str):
                    try:
                        parsed = json.loads(raw)
                    except Exception as e:
                        issues.append(f"mcp_invalid_json:{e}")
                else:
                    issues.append("mcp_invalid_arguments_type")
            else:
                # Fallback: see if model emitted raw JSON object in content
                m = re.search(r"\{[^{}]+\}", content)
                if m:
                    try:
                        parsed = json.loads(m.group(0))
                        issues.append("mcp_no_tool_call_used_content_json")
                    except Exception:
                        issues.append("mcp_no_tool_call")
                else:
                    issues.append("mcp_no_tool_call")

            if parsed is not None:
                bad_fields = []
                for k, v_exp in expected.items():
                    if k not in parsed:
                        bad_fields.append(f"missing:{k}")
                        continue
                    v = parsed[k]
                    if isinstance(v, bool) or not isinstance(v, (int, float)):
                        bad_fields.append(f"non_numeric:{k}={v!r}")
                    elif abs(float(v) - float(v_exp)) > 1e-6:
                        bad_fields.append(f"wrong_val:{k}={v!r}")
                if bad_fields:
                    issues.append(",".join(bad_fields))
        else:
            # digit_seq: should contain 100283, 87971, and 80 lines 101..180
            seq_lines = re.findall(r"(?m)^\s*(1\d\d)\s*:\s*\1\.125\b", content)
            if "100283" not in full_text or "87971" not in full_text:
                issues.append("wrong_arithmetic")
            elif len(seq_lines) < 75:
                issues.append(f"short_digit_seq:{len(seq_lines)}/80")

    issue = ";".join(issues) if issues else None

    return {
        "kind": kind,
        "in_tok": in_tok,
        "out_tok": out_tok,
        "finish_reason": finish_reason,
        "bad_chars": bad_chars,
        "ctrl_chars": ctrl_chars,
        "empty_total": empty_total,
        "empty_content": empty_content,
        "issue": issue,
        "content_len": len(content),
        "snippet": (tc_args_raw or content)[:120].replace("\n", " "),
    }


def main(argv=None) -> int:
    args = sys.argv[1:] if argv is None else list(argv)
    if not args:
        print(
            "usage: bench_2k_c8_regression.py <base_url> [label] [model] [concurrency] [num_reqs] [max_tokens]",
            file=sys.stderr,
        )
        return 2
    base_url = args[0].rstrip("/")
    label = args[1] if len(args) > 1 else "RUN"
    model = args[2] if len(args) > 2 else "DeepSeek-V4.1-Flash"
    concurrency = int(args[3]) if len(args) > 3 else 8
    num_reqs = int(args[4]) if len(args) > 4 else 24
    # Optional 6th arg: max_tokens (e.g. "386" or "none" for unspecified)
    max_tokens_arg = args[5].strip().lower() if len(args) > 5 else "none"
    max_tokens_opt = None if max_tokens_arg in ("none", "", "0") else int(max_tokens_arg)

    cases = _build_cases(num_reqs)

    def _run_one(item):
        idx, (kind, prompt, tools) = item
        payload = {
            "model": model,
            "messages": [{"role": "user", "content": prompt}],
            "temperature": 0.0,
        }
        if max_tokens_opt is not None:
            payload["max_tokens"] = max_tokens_opt
        if tools is not None:
            payload["tools"] = tools
            payload["tool_choice"] = "auto"

        t0 = time.perf_counter()
        try:
            obj = _post_json(f"{base_url}/v1/chat/completions", payload, timeout=180.0)
            dt = time.perf_counter() - t0
            res = _validate_case(kind, obj)
            res["idx"] = idx
            res["round"] = (idx // max(concurrency, 1)) + 1
            res["lat_s"] = round(dt, 3)
            res["err"] = None
            return res
        except Exception as exc:
            return {
                "idx": idx,
                "round": (idx // max(concurrency, 1)) + 1,
                "kind": kind,
                "in_tok": 0,
                "out_tok": 0,
                "finish_reason": "error",
                "bad_chars": [],
                "ctrl_chars": [],
                "empty_total": True,
                "empty_content": True,
                "issue": f"http_err:{exc}",
                "lat_s": round(time.perf_counter() - t0, 3),
                "err": str(exc),
                "snippet": "",
            }

    # Execute wave-by-wave (Round 1 COLD -> Round 2 WARM -> Round 3 WARM) to isolate multi-round bugs!
    t_wall0 = time.perf_counter()
    results = []
    for w0 in range(0, len(cases), max(concurrency, 1)):
        wave = [(w0 + j, cases[w0 + j]) for j in range(min(concurrency, len(cases) - w0))]
        with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as ex:
            results.extend(list(ex.map(_run_one, wave)))
    wall_s = time.perf_counter() - t_wall0

    ok = [r for r in results if not r["err"]]
    tot_in = sum(r["in_tok"] for r in ok)
    tot_out = sum(r["out_tok"] for r in ok)
    out_lens = [r["out_tok"] for r in ok] or [0]
    bad_hits = sum(1 for r in ok if r["bad_chars"])
    ctrl_hits = sum(1 for r in ok if r.get("ctrl_chars"))
    empty_total_hits = sum(1 for r in ok if r.get("empty_total"))
    empty_content_hits = sum(1 for r in ok if r.get("empty_content"))
    issues = [r for r in ok if r["issue"]]
    bad_rounds = sorted(
        set(
            r["round"]
            for r in results
            if r.get("err")
            or r.get("bad_chars")
            or r.get("ctrl_chars")
            or r.get("empty_total")
            or r.get("empty_content")
            or r.get("issue")
        )
    )
    by_round = {}
    for rnd in sorted(set(r["round"] for r in results)):
        sub = [r for r in results if r["round"] == rnd]
        by_round[f"R{rnd}"] = {
            "n": len(sub),
            "avg_out": round(statistics.mean([r["out_tok"] for r in sub]), 1) if sub else 0,
            "empty_total": sum(1 for r in sub if r.get("empty_total")),
            "empty_content": sum(1 for r in sub if r.get("empty_content")),
            "bad_chars": sum(1 for r in sub if r.get("bad_chars")),
            "ctrl_chars": sum(1 for r in sub if r.get("ctrl_chars")),
            "issues": sum(1 for r in sub if r.get("issue")),
        }
    by_kind = {}
    for k in ("decimal_csv", "mcp_numeric", "digit_seq"):
        sub = [r for r in ok if r["kind"] == k]
        by_kind[k] = {
            "n": len(sub),
            "avg_out": round(statistics.mean([r["out_tok"] for r in sub]), 1) if sub else 0,
            "min_out": min([r["out_tok"] for r in sub]) if sub else 0,
            "issues": [r["issue"] for r in sub if r["issue"]],
        }

    errors = len(results) - len(ok)
    passed = (
        errors == 0
        and bad_hits == 0
        and ctrl_hits == 0
        and empty_total_hits == 0
        and empty_content_hits == 0
        and len(issues) == 0
        and (num_reqs == 0 or len(ok) > 0)
    )
    summary = {
        "label": label,
        "verdict": "PASS" if passed else "FAIL",
        "concurrency": concurrency,
        "num_reqs": num_reqs,
        "max_tokens": max_tokens_opt,
        "ok": len(ok),
        "errors": errors,
        "wall_s": round(wall_s, 2),
        "avg_in_tok": round(tot_in / max(len(ok), 1), 1),
        "avg_out_tok": round(statistics.mean(out_lens), 1),
        "p50_out_tok": round(statistics.median(out_lens), 1),
        "min_out_tok": min(out_lens),
        "max_out_tok": max(out_lens),
        "agg_out_tps": round(tot_out / max(wall_s, 1e-6), 2),
        "empty_total_hits": empty_total_hits,
        "empty_content_hits": empty_content_hits,
        "bad_char_hits": bad_hits,
        "ctrl_char_hits": ctrl_hits,
        "first_bad_round": bad_rounds[0] if bad_rounds else None,
        "issue_count": len(issues),
        "by_round": by_round,
        "by_kind": by_kind,
    }
    print(f"\n=== 2K c={concurrency} REGRESSION SUMMARY [{label}] ===", flush=True)
    print(json.dumps(summary, indent=2, ensure_ascii=False), flush=True)
    if issues:
        print(f"--- SAMPLE ISSUES ({len(issues)}) ---", flush=True)
        for r in issues[:6]:
            print(f"  [{r['kind']}] out={r['out_tok']} fin={r['finish_reason']} issue={r['issue']} | {r['snippet']!r}", flush=True)
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
