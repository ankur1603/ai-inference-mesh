# Run a distributed request

[All journeys](README.md) · [Architecture](../../README.md#architecture)

The requester owns the client stream. Each worker owns its local session state. See the [client API](../harness-api.md) and [MLX batching rules](../mlx-decode-batching.md).

## Connect OpenCode or a chat client

Use the local API URL shown in the portal and a catalog alias. A listed alias can temporarily lack a complete route.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant K as Peer discovery
    A->>R: GET /v1/models
    R-->>A: List aliases
    A->>R: POST /v1/chat/completions
    R->>K: Look up providers for the selected model
    K-->>R: Return candidates
    R->>R: Reserve a route and run inference
    R-->>A: Stream response chunks
```

## Reserve a route

The requester selects one compatible provider per rank. Reserving from output to ingress lets it bind each stage to its predecessor.

```mermaid
sequenceDiagram
    participant R as Requester
    participant X as Ingress
    participant Y as Middle
    participant Z as Output
    R->>Z: Reserve output slot for Middle
    Z-->>R: Confirm reservation
    R->>Y: Reserve middle slot for Ingress
    Y-->>R: Confirm reservation
    R->>X: Reserve ingress slot
    X-->>R: Route ready
    Note over R,Z: On refusal release partial reservations and try alternatives
```

## Process a prompt and decode tokens

This example has three stages. The prompt can be split into prefill chunks. Each stage keeps its own KV cache.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant X as Ingress
    participant Y as Middle
    participant Z as Output
    A->>R: Send messages
    R->>X: Prefill prompt
    X->>Y: Activations
    Y->>Z: Activations
    Z-->>R: First sampled token
    loop While generation continues
     R-->>A: Stream available text
     R->>X: Feed sampled token
     X->>Y: Next activations
     Y->>Z: Next activations
     Z-->>R: Next sampled token
    end
    R-->>A: Finish stream
    R->>R: Release route and temporary state
```

## Serve concurrent decode steps

Each MLX stage batches eligible decode steps independently. Each request retains its own session slot and cache.

```mermaid
sequenceDiagram
    participant R as Requester
    participant W as Worker
    participant S as Stage runtime
    R->>W: Session A decode step
    R->>W: Session B decode step
    alt Compatible and batching enabled
     W->>S: Run one forward pass for A and B
     S-->>W: Separate outputs by session
    else Incompatible or batching disabled
     W->>S: Run steps individually
    end
    W->>W: Continue each session independently
```

## Use a tool from an agent

The client controls tool permissions and executes approved calls. A tool result becomes input to another model turn.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant T as Tool
    A->>R: Send messages and tool definitions
    R-->>A: Return structured tool call
    A->>A: Validate arguments and check permissions
    A->>T: Execute approved action
    T-->>A: Return result
    A->>R: Submit conversation with tool result
    R-->>A: Return answer or another tool call
```

## Choose another model

The client names the model explicitly. The requester looks up stages for that model and revision.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant K as Peer discovery
    A->>R: Select another catalog alias
    R->>K: Find matching stages
    alt Complete compatible route
     R->>R: Reserve and run selected model
     R-->>A: Return output
    else Stage unavailable
     R-->>A: Report failed request
    end
```
