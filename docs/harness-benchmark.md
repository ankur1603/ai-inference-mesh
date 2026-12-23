# Compare coding harnesses

The benchmark gives each harness a fresh copy of the same three small Python
fixtures. Start with these controlled tasks before comparing performance on
larger repositories.

| Task | Pass criterion |
| --- | --- |
| Diagnose | Explain why the empty-input test returns 1 instead of 0 and identify the helper responsible. Leave fixture files unchanged. |
| Fix | Preserve first-occurrence order in deduplication, handle mixed hashable types, and leave the input list unchanged. |
| Feature | Add the same option across two files, preserve default behavior, and pass the hidden-file and suffix checks. |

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
directory to repeat a run. Run both Mesh harnesses sequentially so that slot
contention stays separate from model behavior.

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
