#!/usr/bin/env python3
"""Compare staged Mesh routes through their local OpenAI-compatible APIs."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import json
from statistics import median
from time import perf_counter
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen


def sample(base, payload, timeout):
    request = Request(base.rstrip("/") + "/chat/completions", data=payload,
                      headers={"Content-Type": "application/json"})
    started = perf_counter()
    first_text = finished = tokens = None
    try:
        with urlopen(request, timeout=timeout) as response:
            for line in response:
                if not line.startswith(b"data: "):
                    continue
                data = line[6:].strip()
                if data == b"[DONE]":
                    if first_text is None or finished is None or not isinstance(tokens, int) or tokens < 1:
                        return {"error": "incomplete completion or missing usage"}
                    duration = finished - first_text
                    return {"tokens": tokens, "ttft": first_text - started,
                            "decode_rate": (tokens - 1) / duration if tokens > 1 and duration > 0 else None}
                event = json.loads(data)
                if event.get("error"):
                    code = event["error"].get("code", "unknown")
                    return {"error": f"stream error: {code}"}
                for choice in event.get("choices", []):
                    if first_text is None and choice.get("delta", {}).get("content"):
                        first_text = perf_counter()
                    if choice.get("finish_reason") is not None:
                        finished = perf_counter()
                if event.get("usage") is not None:
                    tokens = event["usage"]["completion_tokens"]
    except HTTPError as error:
        error.close()
        return {"error": f"HTTP {error.code}"}
    except (URLError, OSError, ValueError, KeyError) as error:
        return {"error": str(error)}
    return {"error": "stream ended before [DONE]"}


def trial(base, payload, timeout, requests, concurrency):
    started = perf_counter()
    with ThreadPoolExecutor(max_workers=concurrency) as pool:
        futures = [pool.submit(sample, base, payload, timeout) for _ in range(requests)]
        results = [future.result() for future in futures]
    elapsed = perf_counter() - started
    completed = [result for result in results if "error" not in result]
    decode_rates = [result["decode_rate"] for result in completed if result["decode_rate"] is not None]
    return {
        "concurrency": concurrency,
        "requests": requests,
        "completed": len(completed),
        "errors": dict(Counter(result["error"] for result in results if "error" in result)),
        "median_first_text_ms": round(1000 * median(result["ttft"] for result in completed), 2) if completed else None,
        "median_decode_tokens_per_second": round(median(decode_rates), 2) if decode_rates else None,
        "aggregate_completion_tokens_per_second": round(sum(result["tokens"] for result in completed) / elapsed, 2),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", required=True, help="baseline OpenAI API base URL including /v1")
    parser.add_argument("--candidate", help="candidate OpenAI API base URL including /v1")
    parser.add_argument("--model", default="qwen3")
    parser.add_argument("--prompt", default="List ten practical ways to save water at home, one per line. /no_think")
    parser.add_argument("--tokens", type=int, default=64)
    parser.add_argument("--requests", type=int, default=8, help="measured requests per trial")
    parser.add_argument("--concurrency", type=int, default=4)
    parser.add_argument("--timeout", type=float, default=120)
    args = parser.parse_args()
    if args.tokens < 2 or not 1 <= args.concurrency <= args.requests or args.timeout <= 0:
        parser.error("provide at least two tokens, a positive timeout, and 1 <= concurrency <= requests")
    payload = json.dumps({
        "model": args.model, "messages": [{"role": "user", "content": args.prompt}],
        "temperature": 0, "max_completion_tokens": args.tokens, "stream": True,
        "stream_options": {"include_usage": True},
    }).encode()
    report = {}
    for label, base in (("baseline", args.baseline), ("candidate", args.candidate)):
        if base is None:
            continue
        warmup = sample(base, payload, args.timeout)
        if "error" in warmup:
            parser.exit(1, f"{label} warmup failed: {warmup['error']}\n")
        report[label] = [trial(base, payload, args.timeout, args.requests, concurrency)
                         for concurrency in sorted({1, args.concurrency})]
    print(json.dumps(report, indent=2))
    if any(run["completed"] == 0 for trials in report.values() for run in trials):
        parser.exit(1, "a measured trial had no successful requests\n")


if __name__ == "__main__":
    main()
