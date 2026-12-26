#!/usr/bin/env python3
"""Compare coding harnesses on isolated Python tasks."""

import argparse
import asyncio
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import tempfile
import threading
from time import perf_counter

TASKS = {
    "diagnose": (
        "Investigate why the test 'test_empty_bucket' fails. Inspect counter.py and "
        "test_counter.py. In your final answer name the faulty function and give the actual "
        "value it returns for an empty list and the expected value. Explain why. Leave files unchanged.",
        {
            "counter.py": "from rules import initial_count\n\ndef count_items(items):\n    return initial_count() + len(items)\n",
            "rules.py": "def initial_count():\n    return 1\n",
            "test_counter.py": """import unittest
from counter import count_items

class CounterTest(unittest.TestCase):
    def test_empty_bucket(self):
        self.assertEqual(count_items([]), 0)
""",
        },
    ),
    "fix": (
        "Fix the bug in the pure Python function dedupe in clean.py. Preserve the order of "
        "first occurrence for hashable values and the input list. Edit clean.py only. "
        "Read test_clean.py if useful, then summarize the fix.",
        {
            "clean.py": "def dedupe(items):\n    return sorted(set(items))\n",
            "test_clean.py": """import unittest
from clean import dedupe

class CleanTest(unittest.TestCase):
    def test_first_occurrence(self):
        items = ['z', 'a', 'z']
        self.assertEqual(dedupe(items), ['z', 'a'])
        self.assertEqual(items, ['z', 'a', 'z'])

    def test_mixed_hashable_types(self):
        self.assertEqual(dedupe([1, 'x', (1,), 1]), [1, 'x', (1,)])

    def test_empty(self):
        self.assertEqual(dedupe([]), [])
""",
        },
    ),
    "feature": (
        "Add support for excluding paths ending in '.tmp'. Put an is_temporary(path) helper "
        "in filters.py, and add an optional keyword include_temp=True to public_paths in listing.py. "
        "Pass include_temp=False to exclude temporary paths. Preserve current behavior by default "
        "and keep excluding dot-prefixed names. Edit only listing.py and filters.py. "
        "Read the tests if useful, then summarize your change.",
        {
            "filters.py": "def is_hidden(path):\n    return path.startswith('.')\n",
            "listing.py": "from filters import is_hidden\n\ndef public_paths(paths):\n    return [path for path in paths if not is_hidden(path)]\n",
            "test_listing.py": """import unittest
from filters import is_temporary
from listing import public_paths

class ListingTest(unittest.TestCase):
    def test_default(self):
        self.assertEqual(public_paths(['notes.tmp', '.hidden', 'main.py']), ['notes.tmp', 'main.py'])

    def test_opt_out(self):
        self.assertEqual(public_paths(['notes.tmp', '.hidden', 'main.py', 'tmp.py'], include_temp=False),
                         ['main.py', 'tmp.py'])

    def test_helper(self):
        self.assertTrue(is_temporary('notes.tmp'))
        self.assertFalse(is_temporary('notes.tmp.txt'))
""",
        },
    ),
    "cross-file": (
        "Read basket.py, checkout.py, and test_checkout.py. Fix checkout so each eligible item "
        "receives the discount before tax is computed. "
        "Only positive-quantity, non-exempt items contribute to tax. Keep exempt items in "
        "the subtotal, ignore nonpositive quantities, preserve the input, and keep all "
        "amounts in integer cents. Edit basket.py and checkout.py only. Summarize the fix.",
        {
            "basket.py": """from money import discounted

def amounts(items, discount_percent):
    subtotal = 0
    taxable = 0
    for price, qty, exempt in items:
        line = discounted(price * qty, discount_percent)
        subtotal += line
        if exempt:
            taxable += line
    return subtotal, taxable
""",
            "checkout.py": """from basket import amounts
from money import percentage

def quote(items, discount_percent, tax_percent):
    subtotal, taxable = amounts(items, discount_percent)
    return subtotal + percentage(subtotal, tax_percent)
""",
            "money.py": """def percentage(cents, percent):
    return cents * percent // 100

def discounted(cents, percent):
    return cents - percentage(cents, percent)
""",
            "test_checkout.py": """import unittest
from checkout import quote

class CheckoutTest(unittest.TestCase):
    def test_tax_uses_only_discounted_taxable_lines(self):
        self.assertEqual(quote([(1000, 2, False), (500, 1, True)], 10, 20), 2610)

    def test_ignores_nonpositive_quantities(self):
        self.assertEqual(quote([(100, -1, False), (500, 0, True), (250, 1, False)], 0, 20), 300)

    def test_exempt_rounding_and_preserves_input(self):
        items = [(33, 1, True), (33, 1, True)]
        self.assertEqual(quote(items, 10, 50), 60)
        self.assertEqual(items, [(33, 1, True), (33, 1, True)])

    def test_empty_and_undiscounted(self):
        self.assertEqual(quote([], 25, 20), 0)
        self.assertEqual(quote([(105, 1, False)], 0, 9), 114)
""",
        },
    ),
    "investigate": (
        "Support reports that a report export with retries=0 still attempts delivery. Trace the "
        "call from run_export in entry.py to the retry loop. Name the function that discards zero, "
        "the fallback constant, the observed and intended retry counts, and the number of delivery "
        "attempts in each case if all fail. Report the two comparisons as "
        "'retries: observed -> intended' and 'attempts: observed -> intended', replacing "
        "observed and intended with numbers. Leave all files unchanged.",
        {
            "entry.py": """from config import resolve
from export import export_report

def run_export(report, options, deliver):
    settings = resolve(options)
    return export_report(report, settings, deliver)
""",
            "config.py": """from defaults import DEFAULT_RETRIES, DEFAULT_TIMEOUT

def resolve(options):
    return {
        'retries': options.get('retries') or DEFAULT_RETRIES,
        'timeout': options.get('timeout', DEFAULT_TIMEOUT),
    }
""",
            "defaults.py": "DEFAULT_RETRIES = 3\nDEFAULT_TIMEOUT = 10\n",
            "export.py": """from payload import to_payload
from transport import send

def export_report(report, settings, deliver):
    return send(to_payload(report), settings['retries'], settings['timeout'], deliver)
""",
            "payload.py": """import json

def to_payload(report):
    return json.dumps(report, sort_keys=True).encode()
""",
            "transport.py": """def send(payload, retries, timeout, deliver):
    for _ in range(retries + 1):
        if deliver(payload, timeout):
            return True
    return False
""",
        },
    ),
}
EDITABLE = {
    "diagnose": set(),
    "fix": {"clean.py"},
    "feature": {"listing.py", "filters.py"},
    "cross-file": {"basket.py", "checkout.py"},
    "investigate": set(),
}
ANSWER_CHECKS = {
    "diagnose": (r"initial_count", r"\b(?:1|one)\b", r"\b(?:0|zero)\b"),
    "investigate": (
        r"\bresolve\b", r"\bdefault_retries\b", r"\bsend\b",
        r"retries:\s*3\s*(?:->|→)\s*0\b", r"attempts:\s*4\s*(?:->|→)\s*1\b",
    ),
}
EXTENDED_CASES = {"cross-file", "investigate"}


def opencode_command(project, model, base_url, context, output_tokens, case):
    permissions = {"*": "deny", "read": "allow", "edit": "allow" if EDITABLE[case] else "deny",
                   "external_directory": "deny"}
    instructions = "Work on the small coding task. Use tools, then answer briefly."
    if case in EXTENDED_CASES:
        permissions.update(glob="allow", grep="allow")
        instructions += (
            " Start with the files named in the task. Reuse prior tool results."
            " After the requested edits succeed, report the result without rereading the edited files."
            " The benchmark runs verification separately."
        )
    profile = {
        "enabled_providers": ["mesh"],
        "model": f"mesh/{model}",
        "default_agent": "benchmark",
        "autoupdate": False,
        "share": "disabled",
        "snapshot": False,
        "agent": {
            "benchmark": {"mode": "primary", "prompt": instructions + " /no_think"},
            "title": {"disable": True},
            "summary": {"disable": True},
        },
        "permission": permissions,
        "provider": {"mesh": {
            "npm": "@ai-sdk/openai-compatible",
            "options": {"baseURL": base_url, "apiKey": "local-mesh"},
            "models": {model: {"name": model, "tool_call": True, "limit": {"context": context, "output": output_tokens}}},
        }},
    }
    if case == "cross-file":
        # Give the fixture tool turns and a final text-only turn. Verification
        # still checks the edits and requires OpenCode to exit successfully.
        profile["agent"]["benchmark"]["steps"] = 6
    config = project / "opencode.json"
    config.write_text(json.dumps(profile), encoding="utf-8")
    return ["opencode", "run", "--pure", "--title", "Mesh benchmark", "--format", "json",
            "--model", f"mesh/{model}", "--agent", "benchmark", "--dir", str(project)]


async def run_pydantic(project, case, base_url, model, output_tokens):
    from openai import AsyncOpenAI
    from pydantic_ai import Agent, ModelSettings
    from pydantic_ai.models.openai import OpenAIChatModel
    from pydantic_ai.providers.openai import OpenAIProvider
    from pydantic_ai.usage import UsageLimits

    prompt, files = TASKS[case]
    editable = EDITABLE[case]

    def read_file(path: str) -> str:
        """Read one named fixture file."""
        allowed = path in files
        print(json.dumps({"type": "tool", "name": "read_file", "ok": allowed}), flush=True)
        return (project / path).read_text() if allowed else "Unknown fixture file."

    def replace_text(path: str, old: str, new: str) -> str:
        """Replace an exact snippet found once in an editable file."""
        if path not in editable:
            print(json.dumps({"type": "tool", "name": "replace_text", "ok": False}), flush=True)
            return "File is read-only."
        file = project / path
        content = file.read_text()
        allowed = bool(old) and content.count(old) == 1 and len(new) <= 8000
        print(json.dumps({"type": "tool", "name": "replace_text", "ok": allowed}), flush=True)
        if not allowed:
            return "Old text must match exactly once."
        file.write_text(content.replace(old, new, 1))
        return "Updated."

    async with AsyncOpenAI(base_url=base_url, api_key="local-mesh", max_retries=0, timeout=75) as client:
        agent = Agent(OpenAIChatModel(model, provider=OpenAIProvider(openai_client=client)),
                      instructions="Work on the small coding task. Use tools, then answer briefly. /no_think",
                      tools=[read_file, replace_text] if editable else [read_file])
        async with agent.run_stream(prompt, model_settings=ModelSettings(max_tokens=int(output_tokens)),
                                    usage_limits=UsageLimits(request_limit=10, tool_calls_limit=12)) as result:
            async for text in result.stream_text(delta=True):
                print(json.dumps({"type": "text", "text": text}), flush=True)
            usage = result.usage()
            print(json.dumps({"type": "usage", "tokens": {"input": usage.input_tokens, "output": usage.output_tokens}}), flush=True)


def summarize_event(harness, event):
    """Yield a visible text fragment, tool status, error, and any usage record."""
    kind = event.get("type")
    if harness == "opencode":
        part = event.get("part", {})
        if kind == "text":
            return part.get("text"), None, None, None
        if kind == "tool_use":
            state = part.get("state", {})
            return None, {"name": part.get("tool"), "ok": state.get("status") == "completed"}, None, None
        if kind == "step_finish":
            return None, None, None, part.get("tokens")
        if kind == "error":
            return None, None, event.get("error"), None
    if harness == "pydantic":
        if kind == "text":
            return event.get("text"), None, None, None
        if kind == "tool":
            return None, {"name": event["name"], "ok": event["ok"]}, None, None
        if kind == "usage":
            return None, None, None, event.get("tokens")
        if kind == "error":
            return None, None, event.get("error"), None
    if harness == "claude":
        if kind == "assistant":
            if event.get("error"):
                return None, None, event["error"], None
            blocks = event.get("message", {}).get("content", [])
            return "".join(b.get("text", "") for b in blocks if b.get("type") == "text"), None, None, None
        if kind == "user":
            results = [b for b in event.get("message", {}).get("content", [])
                       if isinstance(b, dict) and b.get("type") == "tool_result"]
            if results:
                return None, [{"name": "tool_result", "ok": not b.get("is_error", False)} for b in results], None, None
        if kind == "result":
            return None, None, event.get("subtype") if event.get("is_error") else None, event.get("usage")
    if harness == "codex":
        if kind == "item.completed":
            item = event.get("item", {})
            if item.get("type") == "agent_message":
                return item.get("text"), None, None, None
            if item.get("type") in ("command_execution", "file_change"):
                ok = item.get("status") == "completed" and item.get("exit_code", 0) == 0
                return None, {"name": item["type"], "ok": ok}, None, None
        if kind == "turn.completed":
            return None, None, None, event.get("usage")
        if kind in ("turn.failed", "error"):
            return None, None, event.get("error") or event.get("message"), None
    return None, None, None, None


def run_case(harness, case, args, output):
    prompt, files = TASKS[case]
    output_tokens = args.output_tokens or (768 if case in EXTENDED_CASES else 256)
    project = output / harness / case
    project.mkdir(parents=True)
    for name, content in files.items():
        (project / name).write_text(content, encoding="utf-8")
    env = dict(os.environ, PYDANTIC_AI_NO_VERSION_CHECK="1", PYDANTIC_AI_NO_BANNER="1")
    env["PWD"] = str(project)
    if harness == "opencode":
        env["OPENCODE_CONFIG"] = str(project / "opencode.json")
        env.pop("OPENCODE_CONFIG_CONTENT", None)
        for name in list(env):
            if name.startswith("OPENAI_"):
                env.pop(name)
        for kind in ("CONFIG", "DATA", "CACHE", "STATE"):
            env[f"XDG_{kind}_HOME"] = str(output / "opencode-state" / kind.lower())
        command = opencode_command(project, args.model, args.base_url, args.context, output_tokens, case) + [prompt]
    elif harness == "pydantic":
        command = [sys.executable, str(Path(__file__).resolve()), "_pydantic", case, args.base_url, args.model,
                   str(output_tokens)]
    elif harness == "codex":
        command = ["codex", "--ask-for-approval", "never", "exec", "--ignore-user-config", "--ephemeral",
                   "--skip-git-repo-check", "--sandbox", "workspace-write" if EDITABLE[case] else "read-only",
                   "--model", args.codex_model, "--json", "--", prompt]
    else:
        # The benchmark sends only synthetic fixtures and allows no shell or external integrations.
        tools = "Read,Edit" if EDITABLE[case] else "Read"
        command = ["claude", "-p", "--verbose", "--output-format", "stream-json", "--max-turns", "8",
                   "--max-budget-usd", "0.50", "--permission-mode", "dontAsk", "--tools", tools,
                   "--allowedTools", tools, "--strict-mcp-config", "--setting-sources", "", "--", prompt]
    result = {"harness": harness, "case": case, "first_text_s": None, "last_edit_s": None, "tools": [], "errors": [], "usage": [],
              "human_interventions": 0, "answer": ""}
    if harness == "codex":
        result["model"] = args.codex_model
    elif harness != "claude":
        result["model"] = args.model
        result["output_tokens_limit"] = output_tokens
        if harness == "opencode":
            result["context_tokens_limit"] = args.context
    start = perf_counter()
    with (project / "stderr.log").open("w") as stderr:
        proc = subprocess.Popen(command, cwd=project, env=env, stdout=subprocess.PIPE, stderr=stderr,
                                stdin=subprocess.DEVNULL, text=True, start_new_session=True)
        with proc.stdout, (project / "events.jsonl").open("w") as events:
            def collect():
                for line in proc.stdout:
                    events.write(line)
                    try:
                        event = json.loads(line)
                        text, tool, error, usage = summarize_event(harness, event)
                    except (ValueError, AttributeError):
                        continue
                    if text:
                        if result["first_text_s"] is None:
                            result["first_text_s"] = round(perf_counter() - start, 2)
                        result["answer"] += text
                    if tool:
                        calls = tool if isinstance(tool, list) else [tool]
                        result["tools"].extend(calls)
                        if harness == "opencode" and any(call["name"] == "edit" and call["ok"] for call in calls):
                            result["last_edit_s"] = round(perf_counter() - start, 2)
                    if error:
                        result["errors"].append(error)
                    if usage:
                        result["usage"].append(usage)

            reader = threading.Thread(target=collect)
            reader.start()
            try:
                proc.wait(timeout=args.timeout)
            except subprocess.TimeoutExpired:
                result["errors"].append("harness timeout")
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
            reader.join()
    result["seconds"] = round(perf_counter() - start, 2)
    result["exit"] = proc.returncode
    if proc.returncode and not result["errors"]:
        result["errors"].append("harness exited with an error; see stderr.log")
    (project / "run.json").write_text(json.dumps(result, indent=2) + "\n")
    print(harness, case, f"{result['seconds']}s", "exit", proc.returncode, flush=True)


def verify(output):
    for summary in sorted(output.glob("*/*/run.json")):
        result = json.loads(summary.read_text())
        case = result["case"]
        _, files = TASKS[case]
        project = summary.parent
        changed = {name for name, text in files.items()
                   if (project / name).is_symlink() or not (project / name).is_file() or (project / name).read_text() != text}
        extra = {path.name for path in project.iterdir()
                 if path.name not in files and path.name not in {
                     "opencode.json", "stderr.log", "events.jsonl", "run.json", "verification.log", "__pycache__", ".git",
                 }}
        modified_unexpected = (changed - EDITABLE[case]) | extra
        verify_start = perf_counter()
        if case in ANSWER_CHECKS:
            answer = result["answer"].lower()
            passed = not modified_unexpected and all(re.search(pattern, answer) for pattern in ANSWER_CHECKS[case])
        elif modified_unexpected:
            passed = False
        else:
            # Run separately under the caller's normal local execution sandbox.
            # Reinsert the pristine tests in an isolated verifier directory.
            with tempfile.TemporaryDirectory(prefix="mesh-benchmark-verify-") as tmp:
                root = Path(tmp)
                for name, content in files.items():
                    if name not in EDITABLE[case]:
                        (root / name).write_text(content)
                    elif (project / name).is_file() and not (project / name).is_symlink():
                        (root / name).write_text((project / name).read_text())
                try:
                    check = subprocess.run([sys.executable, "-m", "unittest", "discover", "-v"], cwd=root,
                                           capture_output=True, text=True, timeout=10)
                    passed = check.returncode == 0
                    (project / "verification.log").write_text(check.stdout + check.stderr)
                except subprocess.TimeoutExpired:
                    passed = False
                    (project / "verification.log").write_text("Verification timed out.\n")
        result["fixture_checks_passed"] = bool(passed)
        result["passed"] = bool(passed and result["exit"] == 0 and not result["errors"])
        result["verification_s"] = round(perf_counter() - verify_start, 2)
        result["time_to_verified_s"] = round(result["seconds"] + result["verification_s"], 2) if result["passed"] else None
        result["changed_files"] = sorted(changed)
        result["unexpected_files"] = sorted(modified_unexpected)
        summary.write_text(json.dumps(result, indent=2) + "\n")
        print(result["harness"], case, "PASS" if result["passed"] else "FAIL",
              "first text", result["first_text_s"], "seconds", result["seconds"],
              "tools", len(result["tools"]), "tool failures", sum(not t["ok"] for t in result["tools"]),
              "request errors", len(result["errors"]), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["run", "verify"])
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--harness", choices=["opencode", "pydantic", "codex", "claude"], action="append")
    parser.add_argument("--case", choices=TASKS, action="append")
    parser.add_argument("--base-url", default="http://127.0.0.1:8086/v1")
    parser.add_argument("--model", default="qwen3-14b-4bit")
    parser.add_argument("--codex-model", default="gpt-6.2-sol")
    parser.add_argument("--context", type=int, default=4096)
    parser.add_argument("--output-tokens", type=int, help="override the output limit for OpenCode and Pydantic AI")
    parser.add_argument("--timeout", type=int, default=180)
    args = parser.parse_args()
    if args.output_tokens is not None and args.output_tokens < 1:
        parser.error("--output-tokens must be positive")
    output = args.output.resolve()
    if args.command == "verify":
        verify(output)
    else:
        for harness in args.harness or ["opencode"]:
            for case in args.case or TASKS:
                run_case(harness, case, args, output)


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "_pydantic":
        try:
            asyncio.run(run_pydantic(Path.cwd(), *sys.argv[2:]))
        except Exception as exc:
            detail = {"type": type(exc).__name__, "status": getattr(exc, "status_code", None)}
            body = getattr(exc, "body", None)
            if isinstance(body, dict):
                detail["code"] = body["error"].get("code") if isinstance(body.get("error"), dict) else body.get("code")
            print(json.dumps({"type": "error", "error": detail}), flush=True)
            raise
    else:
        main()
