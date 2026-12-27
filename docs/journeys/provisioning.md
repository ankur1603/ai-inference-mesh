# Select a model and provision stages

[All journeys](README.md) · [Architecture](../../README.md#architecture)

A rank is the position of a stage in a model route. A worker may host several stages if the runtime and resource limits allow it. See [model artifacts](../model-artifacts.md) and [catalog management](../model-catalog.md).

## Approve a published model

The owner selects a specific variant. Peers verify the signed catalog before using the model.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant H as Model origin
    participant C as Catalog
    participant K as Peer discovery
    O->>H: Inspect repository revision and metadata
    H-->>O: Return configuration and tensor layout
    O->>O: Review proposed stage boundaries
    O->>C: Sign catalog revision with model alias and source
    C->>K: Publish revision for peers
```

## Check architecture and quantization

For a mixed route, a compatible llama.cpp worker can serve a standard Qwen3 middle stage. MLX handles the endpoints. The native adapter expands supported matrices locally.

```mermaid
sequenceDiagram
    participant U as User
    participant O as Owner portal
    participant H as Model origin
    O->>H: Request configuration and tensor headers
    H-->>O: Return architecture, data types and shapes
    O->>O: Compare layout with runtime support
    alt Supported assignment
     O-->>U: Show eligible stage types
    else Unsupported combination
     O->>O: Report compatibility blocker
    end
```

## Preview model fit

A preview estimates a feasible split using the available offers. It creates no session reservation.

```mermaid
sequenceDiagram
    participant U as User
    participant O as Owner portal
    participant K as Peer discovery
    U->>O: Preview automatic placement
    O->>K: Read capacity offers
    K-->>O: Return runtime and device budgets
    O->>O: Evaluate candidate layer ranges and memory costs
    alt Complete layout found
     O-->>U: Show stages and estimated resource use
    else Insufficient capacity or missing runtime
     O-->>U: Show why coverage is incomplete
    end
```

## Claim a stage and fetch its weights

For a range-based Hub plan, a rejected range request stops installation. Prepared bundles use their indexed stage files. Shared configuration and tokenizer files may also be needed.

```mermaid
sequenceDiagram
    participant W as Worker
    participant K as Peer discovery
    participant H as Model origin
    participant L as Local storage
    W->>K: Check providers and competing claims
    W->>K: Publish and confirm a short-lived claim
    alt Claim confirmed
     W->>H: Fetch shared metadata
     W->>H: Request assigned byte ranges or stage files
     H-->>W: Return selected data
     W->>L: Stage files for verification
    else Another worker won
     W->>W: Reconsider remaining ranks
    end
```

## Verify and advertise readiness

A claim means preparation is underway. The worker advertises readiness only after it can serve the selected stage.

```mermaid
sequenceDiagram
    participant W as Worker
    participant L as Local storage
    participant S as Stage runtime
    participant K as Peer discovery
    W->>L: Validate files against stage plan
    alt Valid installation
     W->>S: Load assigned tensors
     S-->>W: Stage initialized
     W->>K: Advertise provider for model and rank
    else Verification fails
     W->>K: Release claim
     W->>W: Record install failure
    end
```

## Add capacity to a running mesh

Automatic placement prioritizes uncovered ranks. A spare eligible worker can provide another copy once primary coverage is complete.

```mermaid
sequenceDiagram
    participant N as New worker
    participant K as Peer discovery
    participant C as Catalog
    N->>C: Read signed model catalog
    N->>K: Discover providers and claims
    alt Eligible uncovered stage
     N->>K: Claim missing rank
    else Coverage complete and replica allowed
     N->>K: Claim replica
    else No suitable assignment
     N->>N: Wait for updated offers or demand
    end
```

## Restart with cached stages

A cached stage can save download time. The worker must still qualify for the assignment and verify the cached files.

```mermaid
sequenceDiagram
    participant W as Worker
    participant L as Local storage
    participant H as Model origin
    participant S as Stage runtime
    W->>L: Look up selected revision and rank
    alt Verified cache hit
     L-->>W: Return local stage
    else Missing or invalid files
     W->>H: Retrieve required stage data
     W->>L: Verify and install stage
    end
    W->>S: Load verified weights
```
