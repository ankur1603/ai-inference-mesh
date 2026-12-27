# Operate a mesh

[All journeys](README.md) · [Architecture](../../README.md#architecture)

Device limits, stage availability and membership answer different operational questions. See [observability](../observability.md) and [local cleanup](../../README.md#leave-a-cluster-or-uninstall-mesh).

## Check stages in Grafana

A row identifies the device that ran the check. Open Overview on that device to refresh it. A green scrape only establishes that metrics are reachable.

```mermaid
sequenceDiagram
    participant P as Device portal
    participant W as Worker
    participant M as Prometheus
    participant H as Grafana
    P->>W: Probe candidate providers on Overview request
    W-->>P: Report readiness and capacity
    P->>P: Record state and check time per model and rank
    M->>P: Scrape local or owner-proxied metrics
    H->>M: Query stage observations by device
    alt Under one minute old
     M-->>H: Show recent result
    else One to thirty minutes old
     M-->>H: Mark previous observation stale
    else No matching observation
     M-->>H: Show device with no recent check
    end
```

## Change resource limits

Weight limits cover model storage in memory. Runtime allocations and KV cache require additional headroom. A restart may interrupt work.

```mermaid
sequenceDiagram
    participant U as User
    participant P as Device portal
    participant W as Worker
    U->>P: Save revised CPU, weight or disk limits
    P->>P: Persist local preferences
    alt Supported live MLX limit change
     P->>W: Update stage limit and drain excess stages
    else Worker restart required
     P->>W: Restart with revised settings
    end
    W-->>P: Report current resource offer
```

## Pause and resume serving

Pausing stops new work while active sessions finish. The device retains its membership.

```mermaid
sequenceDiagram
    participant U as User
    participant P as Device portal
    participant W as Worker
    U->>P: Pause serving
    P->>W: Stop accepting new sessions
    W->>W: Drain active work
    W-->>P: Report paused
    U->>P: Resume serving
    P->>W: Resume eligible stage activation
```

## Revoke an unused requester invitation

This control cancels an unused iPhone link. It has no effect on certificates already issued.

```mermaid
sequenceDiagram
    participant U as User
    participant O as Owner portal
    participant E as Enrollment service
    participant I as iPhone
    U->>O: Choose Revoke invite
    O->>E: Invalidate unused requester link
    I->>E: Attempt to redeem canceled link
    E-->>I: Reject enrollment
```

## Leave a cluster or remove local state

Preview the cleanup before confirming it. Local deletion does not revoke remote trust. A full cleanup also removes downloaded models and managed observability data.

```mermaid
sequenceDiagram
    participant U as User
    participant P as Device portal
    participant L as Local storage
    U->>P: Stop portal and local workers
    U->>U: Review uninstaller preview
    alt Leave one profile
     U->>L: Remove selected cluster profile
    else Full uninstall
     U->>L: Remove local installation, identities and caches
    end
```
