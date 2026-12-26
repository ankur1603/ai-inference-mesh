# Compare coding harnesses

The benchmark gives each harness a fresh copy of the same Python fixtures.
Start with these controlled tasks before comparing performance on larger
repositories.

| Task | Pass criterion |
| --- | --- |
| Diagnose | Explain why the empty-input test returns 1 instead of 0 and identify the helper responsible. Leave fixture files unchanged. |
| Fix | Preserve first-occurrence order in deduplication, handle mixed hashable types, and leave the input list unchanged. |
| Feature | Add the same option across two files, preserve default behavior, and pass the hidden-file and suffix checks. |
| Cross-file fix | Ignore nonpositive quantities, apply tax to discounted taxable lines only, and pass the checkout tests. Changes are limited to `basket.py` and `checkout.py`. |
| Investigation | Trace a retry setting across six modules, identify where zero is discarded, and report the observed and intended retry and attempt counts without editing files. |

## Run

Confirm the model is ready in Mesh. OpenCode uses the local OpenAI-compatible
endpoint. Pydantic AI needs the optional Python environment shown below.
Codex uses the signed-in CLI with `gpt-6.2-sol` by default. Claude is an
additional reference when the CLI is signed in. Reference runs send only the
synthetic fixture task and its files to their configured provider.

```sh
bench=$(mktemp -d /tmp/mesh-harness-bench.XXXXXX)

python3 scripts/benchmark_harnesses.py run --output "$bench" --harness opencode
python3 scripts/benchmark_harnesses.py run --output "$bench" --harness codex

uv venv --python 3.12 .mesh-runtime/benchmark-clients
uv pip install --python .mesh-runtime/benchmark-clients/bin/python 'pydantic-ai-slim[openai]==2.84.0'
.mesh-runtime/benchmark-clients/bin/python scripts/benchmark_harnesses.py run \
  --output "$bench" --harness pydantic

# Optional signed-in Claude Code reference
python3 scripts/benchmark_harnesses.py run --output "$bench" --harness claude
```

The runner isolates OpenCode configuration and selects the Mesh model
explicitly. Use `--model`, `--base-url`, and `--context` to compare another
served model or deployment. Use `--case` to select one task, or a fresh output
directory to repeat a run. OpenCode and Pydantic AI use a per-response limit
of 256 tokens on the original fixtures and 768 on the two extended fixtures.
Use `--output-tokens` to override it. Record the limit alongside the context
size. Run both Mesh harnesses sequentially so that slot
contention stays separate from model behavior. The cross-file and investigation
fixtures allow OpenCode to discover files with read-only `glob` and `grep`
inside the isolated fixture directory.

For a concurrency comparison, run the same case with two OpenCode clients
against the same served model using separate output directories. Match the
model, context, and stage layout to the single-client run, and verify both
clients' results.

## Verify

Run verification under your normal local execution sandbox. This step
executes generated Python against pristine fixture tests. The Mesh agents
can read and edit their fixture files during the run. The verifier owns test
execution, and Codex may also run tests through its workspace sandbox.

```sh
python3 scripts/benchmark_harnesses.py verify --output "$bench"
```

Each task directory keeps its event stream, stderr, task result and, for
edit tasks, a test log. Compare verified success first, then tool errors,
time to first visible CLI text, and time to a verified result. CLI first text
can include an agent's progress message and differs from model API latency.
Different clients expose different tool sets and usage fields. The results
compare complete setups, including their model, harness and available tools.
For OpenCode edit tasks, `last_edit_s` records when the last successful edit
was reported. `fixture_checks_passed` records the independent verification
result, even if the CLI later times out or receives an API error.

## Demo preflight for issue #21

On December 26, 2026, OpenCode 1.19.6 reached the owner portal on port 8086.
The listed `qwen3.6-27b-4bit` model returned HTTP 503, `no complete model
route is available`, before the first tool call. The requester showed Stage
1 ready locally and no provider for Stage 0. Treat that run as a routing
failure and exclude its elapsed time from the inference comparison.

After the worker tunnel came back, the owner reserved Stage 0 on
ashrivastava and Stage 1 on the owner Mac for the cross-file fixture. The
first model request took 38.67 s, including 30.73 s of uncached prefill for
1,472 prompt tokens. Its decode rate was 7.60 tokens/s. The full 128.07 s task
failed verification. It identified the bugs and stopped at the 256-token
output limit before applying edits. The read-only investigation took
115.82 s. It explained both counts correctly, then stopped at the same
limit before completing the requested answer format.
Raising the output limit to 768 exposed a second harness constraint. The
model repeatedly selected `glob`, which that run's tool allowlist omitted.
Mesh returned HTTP 422 after its corrective attempt.

With read-only file search enabled and a 768-token output limit, OpenCode
applied both required edits on the same two-Mac route. All four pristine
checkout tests passed, and only the two allowed files changed. The harness
still timed out at 240.03 s, so this counts as a passing patch with a failed
end-to-end run. Its first visible text appeared at 203.81 s.

### OpenCode latency follow-up

The OpenCode log identifies the extra request in the 4,096-token run as
context compaction. A rerun at 8,192 tokens skipped compaction and again
passed all four checkout tests, but timed out at 240.04 s. Its tool trace
showed two extra reads after both edits. The extended fixtures now direct
OpenCode to reuse tool results and finish once the edits are in place.
That version applied the correct patch with six tool calls instead of ten.
The CLI exited after 221.09 s when the final stage rejected a request for
insufficient KV-cache memory. All four fixture tests still passed.
Reducing the response allowance from 768 to 512 tokens also produced a
passing patch. OpenCode reported the last edit at 211.53 s, then exited
after 228.57 s with the same memory error. A lower response allowance alone
did not get this run to completion.

A separate live API probe sent 697 prompt tokens, then extended the same
prefix to 744 tokens. Both requests reported zero cached tokens on the
installed two-Mac route. With the current source in an isolated three-stage
MLX fixture, the extended prompt reused 512 tokens and produced the same
output as cold recomputation. The next two-Mac preview test should check
cache reuse and record the `route.prefill` fields for cache support, offers,
snapshot save and fallback. The fixture result alone cannot establish a
speedup on the demo Macs.

### Model and API readiness

Mesh's metadata inspection accepted these two candidates for two-stage MLX
serving at 4,096 tokens. The equal-split memory estimates include one session
per stage. Benchmark runs still need to verify placement, tool use and output.

| Candidate | Pin | Estimated memory per stage |
| --- | --- | ---: |
| [Qwen3 14B, MLX 4-bit](https://huggingface.co/mlx-community/Qwen3-14B-4bit/tree/a4d9b2df59d2c150bef02fcbe0d91046b7ca33a4) | `a4d9b2df59d2c150bef02fcbe0d91046b7ca33a4` | 5.23 GiB |
| [Qwen3 32B, MLX 4-bit](https://huggingface.co/mlx-community/Qwen3-32B-4bit/tree/bcaaf7f538adf166c1080a2befdb4f6019f66639) | `bcaaf7f538adf166c1080a2befdb4f6019f66639` | 10.90 GiB |

The 32B equal split exceeds the owner's current 9 GiB offer. Check an
uneven split in the live placement preview before adding the model.
For vision, the same portal rejected `image_url` with HTTP 400 and
`only text content parts are supported`. For speech, its Kokoro request
returned HTTP 404. A speech timing run needs a portal with the speech API
and a ready Kokoro worker.
