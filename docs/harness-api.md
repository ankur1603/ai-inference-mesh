# Connect a coding agent to Mesh

Choose an OpenAI-compatible **Chat Completions** provider in your client.
Use the local API address shown in the dashboard with the path `/v1`.
Get the model alias from `GET /v1/models` and check stage availability in
the dashboard. An advertised model can be temporarily unavailable.
Use a placeholder like `local-test` if your SDK requires a key for the local
loopback endpoint. It does not provide authentication. Keep this endpoint local.

The harness owns repository access, shell execution, approval prompts and tool
permissions. Treat all model output as untrusted, even when it matches a schema.
Only send code and tool results to peers you trust.

## Chat contract

Send `POST /v1/chat/completions` with one completion, a model alias and messages.
The gateway accepts strings or text parts, system, developer, user, assistant
and tool roles. It converts developer messages to system instructions.
The current request limit is 256 KiB. The default output allowance is 256 tokens
and the maximum is 4,096. Input, tool definitions, history and generated tokens
must fit the selected route's context budget.

- If the rendered prompt plus the requested output exceeds the route's context
  window, Mesh returns HTTP 400 with code `context_length_exceeded`.
  The response includes `prompt_tokens`, `requested_output_tokens`, and
  `context_limit`. Narrow tool results or compact the conversation before
  resubmitting. Lowering the requested output helps when the prompt fits by
  itself. Mesh keeps the submitted conversation intact.
- A request that fits the window can still fail admission if workers lack
  free KV-cache memory. HTTP 503 `insufficient_context_capacity` reports this
  separately. Shorten the request or retry when memory is available.
- Use function `tools` and `tool_choice` set to `auto`, `none`, `required` or a
  named function. Set `parallel_tool_calls` to false to allow only one call.
- On `finish_reason: "tool_calls"`, append the assistant message, then send
  exactly one tool message with the corresponding `tool_call_id` per call.
  The harness decides whether to execute or deny each tool.
- Use `response_format` with `json_object` or a named `json_schema` for structured
  answers. Schema validation happens after generation. Use inline schemas and
  local references. Mesh does not fetch external references.
- With streaming enabled, normal prose streams incrementally. Mesh buffers tool
  calls and structured answers until complete and validated, then returns indexed
  tool deltas or validated content, a finish event and `[DONE]`.
- Tool support is prompt based. The model must follow the tagged function format.
  Bare JSON in automatic mode stays text. A malformed tagged call, invalid
  arguments, missed required call or invalid structured answer produces HTTP 502
  with `invalid_model_output`. The client can retry or switch models.

This release does not implement the Responses, Anthropic Messages or Ollama
protocols. Disable provider-specific features and unsupported request fields.

## Reproduce the interoperability tests

From the checkout root with Python 3.12 and uv installed, run

```sh
uv venv --python 3.12 .mesh-runtime/clients
uv pip install --python .mesh-runtime/clients/bin/python 'pydantic-ai-slim[openai]==2.84.0' 'openai-agents==0.29.0'
MESH_HARNESS_PYTHON="$PWD/.mesh-runtime/clients/bin/python" go test -count=1 -run TestHarnessClients -v ./internal/localapi
```

The test uses a deterministic backend on an ephemeral loopback port. To check a
real model, serve it with alias `test-model` on a separate test port and run

```sh
.mesh-runtime/clients/bin/python internal/localapi/testdata/harness.py http://127.0.0.1:8081/v1
```

Each agent calls a fixture function and checks its returned value. No real
repository files are read by the tool.
