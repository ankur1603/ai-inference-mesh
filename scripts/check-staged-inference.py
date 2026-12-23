#!/usr/bin/env python3
"""Send one chat request and verify its stage reservations in Mesh telemetry."""

import argparse
import json
import os
from pathlib import Path
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen


def stage(value):
    rank, separator, address = value.partition("=")
    if not separator or not rank.isdecimal() or not address:
        raise argparse.ArgumentTypeError("use RANK=ENDPOINT")
    return int(rank), address


def reservations(log, offset, request_id, expected, timeout):
    deadline = time.monotonic() + timeout
    found = {}
    wanted = {rank: {address} for rank, address in expected.items()}
    with log.open(encoding="utf-8") as stream:
        stream.seek(offset)
        while True:
            start = stream.tell()
            line = stream.readline()
            if line.endswith("\n"):
                try:
                    event = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if (isinstance(event, dict) and event.get("request_id") == request_id and event.get("msg") == "peer.reserve"
                        and event.get("outcome") == "ok"):
                    found.setdefault(event["rank"], set()).add(event["peer"])
                continue
            if found == wanted:
                return
            stream.seek(start)
            if time.monotonic() >= deadline:
                observed = {rank: sorted(peers) for rank, peers in found.items()}
                raise RuntimeError(f"stage reservations for {request_id}: expected {expected}, observed {observed}")
            time.sleep(0.1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--api", default="http://127.0.0.1:8086/v1", help="OpenAI-compatible base URL including /v1")
    parser.add_argument("--model", required=True)
    parser.add_argument("--requester-log", required=True, type=Path)
    parser.add_argument("--expect-stage", required=True, action="append", type=stage)
    parser.add_argument("--api-key-env", help="name of the environment variable containing the optional API key")
    parser.add_argument("--timeout", type=float, default=25)
    args = parser.parse_args()
    expected = dict(args.expect_stage)
    if len(expected) != len(args.expect_stage) or args.timeout <= 0:
        parser.error("provide each stage rank once and a positive timeout")
    headers = {"Content-Type": "application/json"}
    if args.api_key_env:
        key = os.environ.get(args.api_key_env)
        if not key:
            parser.error(f"set {args.api_key_env} before running this check")
        headers["Authorization"] = f"Bearer {key}"
    payload = {"model": args.model, "messages": [{"role": "user", "content": "Say hello in one short sentence. /no_think"}],
               "max_completion_tokens": 24, "temperature": 0}
    request = Request(args.api.rstrip("/") + "/chat/completions", json.dumps(payload).encode(), headers)
    try:
        offset = args.requester_log.stat().st_size
        started = time.monotonic()
        with urlopen(request, timeout=args.timeout) as response:
            request_id = response.headers.get("X-Request-ID")
            body = json.load(response)
            response_status = response.status
        elapsed = time.monotonic() - started
        if not request_id or not body["choices"][0]["message"]["content"]:
            raise RuntimeError("response did not contain a request ID and chat output")
        reservations(args.requester_log, offset, request_id, expected, min(5, args.timeout))
        print(json.dumps({"status": response_status, "request_id": request_id,
                          "seconds": round(elapsed, 3), "verified_stages": expected}))
    except HTTPError as error:
        print(f"HTTP {error.code}, request ID {error.headers.get('X-Request-ID', 'unavailable')}", file=sys.stderr)
        return 1
    except (URLError, OSError, RuntimeError, ValueError, KeyError, IndexError) as error:
        print(f"staged inference check failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
