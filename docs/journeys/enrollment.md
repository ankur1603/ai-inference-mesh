# Create or join a mesh

[All journeys](README.md) · [Architecture](../../README.md#architecture)

A cluster owner controls admission. The public listing, a WireGuard grant and a Mesh membership certificate serve different purposes. See the [enrollment guide](../enrollment.md) and [public discovery setup](../public-discovery.md).

## Check a device before joining

The local probe checks runtime prerequisites. Stage eligibility depends on the signed catalog and the resources the device offers after joining.

```mermaid
sequenceDiagram
    participant U as User
    participant P as Device portal
    participant S as Stage runtime
    U->>P: Start Mesh and choose a runtime preference
    P->>S: Probe available adapters
    S-->>P: Report readiness or a failure reason
    P-->>U: Show choices and local resource limits
```

## Create a private mesh

The owner keeps the authority keys locally. The owner can also request inference or contribute compute.

```mermaid
sequenceDiagram
    participant U as User
    participant O as Owner portal
    participant L as Local storage
    U->>O: Choose private enrollment and network
    O->>O: Create cluster identity and signing keys
    O->>L: Save keys and signed cluster settings
    O-->>U: Offer a cluster invitation
```

## Publish a public mesh

Listing is opt-in. Model aliases describe the catalog. A requester must still check live availability.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant J as Public directory
    participant F as Firestore
    O->>J: Submit signed listing and expiry
    J->>F: Store listing
    loop While publication is enabled
     O->>J: Renew listing
     J->>F: Update visibility deadline
    end
    Note over J,F: Expired listings disappear from results
```

## Join a private LAN by invitation

The new device generates its private key locally. The owner can compare the displayed identity before approval.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant P as Device portal
    participant E as Enrollment service
    O-->>P: Share invitation privately
    P->>P: Check cluster ID and create device key
    P->>E: Submit public key and resource offer
    E-->>O: Show pending request
    O->>E: Approve membership
    P->>E: Collect decision
    E-->>P: Issue cluster certificate
```

## Join remotely with a WireGuard invite

The managed portal coordinates grant and enrollment approval. Installing the tunnel can require local administrator permission.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant P as Device portal
    participant G as Grant gateway
    participant D as Private directory
    participant V as mesh-wireguard
    O-->>P: Share single-device bootstrap invitation
    P->>G: Submit ticket and device public keys
    G->>D: Forward bootstrap request
    O->>G: Retrieve request and submit signed approval
    G->>D: Record decision
    P->>G: Collect signed grant
    G-->>P: Return approved configuration
    P->>V: Install tunnel and resolve endpoints
    P->>O: Complete membership over the tunnel
    O-->>P: Return membership certificate
```

## Apply through public discovery

The public join flow requires a listing accepting new members and managed WireGuard. The encrypted invitation continues the managed join flow above.

```mermaid
sequenceDiagram
    participant P as Device portal
    participant J as Public directory
    participant F as Firestore
    participant O as Owner portal
    P->>J: Search by name or purpose
    J-->>P: Return visible listings
    P->>J: Apply with device offer and public key
    J->>F: Queue eligible application
    O->>J: Fetch pending applications
    O->>O: Review resources and available tunnel addresses
    O->>J: Approve with encrypted invitation
    J->>F: Store response
    P->>J: Poll for decision
    J-->>P: Return encrypted invitation
    P->>P: Decrypt locally
```

## Approve or decline a public application

An owner can pause new admissions. Pending applications expire after 30 minutes.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant J as Public directory
    participant P as Device portal
    O->>J: Read application
    alt Approved and capacity available
     O->>O: Reserve an unused tunnel address
     O->>J: Supply encrypted invitation
     J-->>P: Deliver on next poll
    else Declined
     O->>J: Record decline
     J-->>P: Report decision on next poll
    end
```

## Join an iPhone as a LAN requester

The private LAN link preapproves one requester for ten minutes. The phone receives its own certificate and downloads no model weights.

```mermaid
sequenceDiagram
    participant O as Owner portal
    participant I as iPhone
    participant R as Mesh workers
    O-->>I: Share one-use requester link
    I->>I: Confirm cluster and create device key
    I->>O: Redeem link on the LAN
    O-->>I: Issue requester certificate
    I->>R: Find models and send a prompt
    R-->>I: Return generated text
```
