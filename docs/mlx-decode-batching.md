# Continuous decode batching on MLX stages

Each MLX stage forms a new batch from the one-token decode steps ready at that stage. A request can join after another request starts or leave when it finishes. Each session keeps its own attention and recurrent state, sampler seed, token count and detokenizer. Ingress, middle and final stages schedule independently. No extra slots are admitted.

With multiple sessions admitted, the first ready decode step waits up to 400 microseconds by default for other sessions. A single active session proceeds immediately. Set `MESH_DECODE_BATCH_WAIT_US=0` on the worker to disable batching, or use 1–10000 microseconds. Changes take effect on worker process startup. Older workers and other runtime adapters can remain on the same route.

Prefill, forced replay and checkpoint operations use the original serialized path. Batching requires initialized caches at consistent positions within each session. The longest sequence can be at most twice the shortest. For any one attention layer, the sum of the rows' allocated KV buffers must be at most 32 MiB. Incompatible groups execute serially. A failed shared forward ends the affected requests because rerunning it could advance their caches twice.

## OpenCode baseline on 2026-12-24

OpenCode 1.19.6 used the local Mesh API with `qwen3.6-27b-4bit`. Two distinct Apple Silicon Macs served one MLX stage each, with two available session slots per stage. The existing installation served the tasks sequentially. This establishes a coding baseline before deploying the batching change.

| Synthetic task | CLI elapsed | Successful tools | Verification |
| --- | ---: | ---: | --- |
| Diagnose empty input | 47.43 s | 3 reads | Correct values and cause, files unchanged |
| Fix deduplication | 66.86 s | 2 reads, 1 edit | Original tests passed |
| Add temporary-file filtering | 111.22 s | 2 reads, 2 edits | Original tests passed |

There were no request errors, failed tool calls or unexpected file changes. The fix preserved order, but the model incorrectly said the original `sorted(set(items))` mutated its input. These are single-run task times including tool use. They cannot establish a batching speedup.

To repeat the [harness benchmark](harness-benchmark.md), use a fresh output directory and review the generated code before running verification.

```sh
bench=$(mktemp -d /tmp/mesh-opencode-27b.XXXXXXXX)
python3 scripts/benchmark_harnesses.py run --output "$bench" --harness opencode \
  --case diagnose --case fix --case feature \
  --model qwen3.6-27b-4bit --context 4096 --timeout 300
python3 scripts/benchmark_harnesses.py verify --output "$bench"
```

For a throughput comparison, run two concurrent clients in separate directories on the same updated route. Compare disabled and enabled batching with the same prompts, session limits and cache conditions.
