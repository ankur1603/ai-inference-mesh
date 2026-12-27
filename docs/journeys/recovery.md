# Recover a session or connection

[All journeys](README.md) · [Architecture](../../README.md#architecture)

A session reservation, a membership certificate and a WireGuard grant have separate lifetimes. See [session recovery](../user-journey.md#4-run-and-recover-a-session) and [tunnel setup](../enrollment.md).

## Lose a worker during a request

A provider record can outlive the process that published it. A fresh reservation tests available capacity.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant W as Worker
    participant K as Peer discovery
    A->>R: Start generation
    R->>W: Send stage work
    W--xR: Connection lost
    R->>K: Look up alternative providers
    alt Compatible route available
     R->>R: Retry reservation or attempt checkpoint recovery
    else Missing rank
     R-->>A: Report interrupted request
    end
```

## Resume from a checkpoint

Recovery requires compatible workers and saved post-prefill state. If reconstruction fails, the stream ends with an error.

```mermaid
sequenceDiagram
    participant A as App
    participant R as Requester
    participant L as Local storage
    participant B as Backup worker
    R->>L: Retain bounded checkpoint after prefill
    R-->>A: Stream generated text
    Note over R,B: A serving worker disconnects
    R->>B: Reserve replacement route
    R->>L: Read checkpoint inputs
    R->>B: Rebuild stage state and replay emitted token IDs once
    B-->>R: Continue decode
    R-->>A: Send only new text
    R->>L: Remove temporary checkpoint at cleanup
```

## Change networks

A managed companion with a valid grant can refresh its endpoint after a Wi-Fi change. Direct connectivity still depends on network reachability.

```mermaid
sequenceDiagram
    participant V as mesh-wireguard
    participant G as Grant gateway
    participant D as Private directory
    participant Q as Peer
    V->>G: Publish signed endpoint update
    G->>D: Verify and refresh lease
    Q->>G: Look up peer endpoint with proof
    G->>D: Request current lease
    D-->>G: Return endpoint
    G-->>Q: Send updated address
    Q->>V: Try WireGuard handshake at new endpoint
```

## Renew a valid tunnel grant

The worker normally requests renewal within four hours of expiry. The owner must have a valid device binding and an approved member.

```mermaid
sequenceDiagram
    participant P as Device portal
    participant O as Owner portal
    participant V as mesh-wireguard
    P->>O: Request renewal over the working tunnel
    O->>O: Check membership and bound tunnel key
    O-->>P: Sign grant for existing address
    P->>V: Apply renewed grant
    V-->>P: Report service state
```

## Recover a grant over HTTPS

This requires a renewal-capable gateway and directory. The owner polls about every five minutes when idle. A new grant may still require local approval or a tunnel restart.

```mermaid
sequenceDiagram
    participant P as Device portal
    participant G as Grant gateway
    participant D as Private directory
    participant F as Firestore
    participant O as Owner portal
    P->>G: Submit signed recovery request over HTTPS
    G->>D: Forward request
    D->>F: Queue for up to ten minutes
    O->>G: Poll for pending requests
    G->>D: Read queued requests
    D-->>G: Return signed requests
    G-->>O: Deliver requests
    O->>O: Verify membership and device binding
    O->>G: Submit signed decision
    G->>D: Save result
    D->>F: Record decision
    P->>G: Poll for result
    G-->>P: Return decision from directory
```

## Handle an offline owner

A route can continue while its required peers, credentials and network paths remain usable. Losing an owner that also serves a required stage can interrupt inference.

```mermaid
sequenceDiagram
    participant R as Requester
    participant W as Worker portal
    participant O as Owner portal
    participant G as Grant gateway
    Note over R,O: Owner goes offline
    R->>W: Try a route through available workers
    W-->>R: Serve if the route remains viable
    W->>G: Submit grant recovery request if needed
    alt Owner returns before request expiry
     O->>G: Poll and decide pending request
    else Request expires first
     W->>G: Retry with a fresh signed request
    end
```

## Rejoin after reboot

The tunnel service and Mesh portal have separate startup settings. Saved enrollment and local cache survive a normal reboot.

```mermaid
sequenceDiagram
    participant P as Device portal
    participant L as Local storage
    participant V as mesh-wireguard
    participant K as Peer discovery
    P->>L: Read device key, certificate and saved peers
    opt Managed network
     P->>V: Check tunnel availability
    end
    P->>K: Reconnect with valid membership
    K-->>P: Return peers and catalog updates
    P->>P: Recheck stage assignment and cached files
```
