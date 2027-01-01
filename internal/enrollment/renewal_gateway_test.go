package enrollment

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ai-inference-mesh/internal/wgservice"
)

type recoveryCompanion struct{ applied int }

func (c *recoveryCompanion) Renew(context.Context, wgservice.Setup, json.RawMessage) error {
	c.applied++
	return nil
}

func TestGatewayRecoveryRequiresTheApprovedWorkerBinding(t *testing.T) {
	var mu sync.Mutex
	var pending signedRecord[renewalRequest]
	var result renewalResult
	var gatewayDown bool
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if gatewayDown {
			http.Error(w, "gateway unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case renewalPath:
			if err := json.NewDecoder(r.Body).Decode(&pending); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(result)
		case renewalOwnerPath:
			var request signedRecord[renewalOwnerRequest]
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(request.Body.Decisions) == 0 {
				json.NewEncoder(w).Encode([]signedRecord[renewalRequest]{pending})
				return
			}
			decision := request.Body.Decisions[0]
			result = renewalResult{Grant: decision.Grant, Declined: decision.Grant == nil, Certificate: decision.Certificate}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gateway.Close()

	ownerKey, ownerPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	workerKey, workerPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	expired := time.Now().Add(-time.Hour).Unix()
	const ip, id = "10.77.0.11", "test-ticket"
	job := Job{Status: Status{State: Approved, IP: ip, GrantExpires: expired}}
	job.Invite.Body.WireGuard = true
	job.Invite.Body.Directory.AuthorityKey = base64.StdEncoding.EncodeToString(ownerKey)
	job.Invite.Body.Directory.PrimaryURL = gateway.URL
	setup := OwnerSetup(dir, job.Invite.Body.Directory)
	ticket := signRecord(ownerPrivate, "ticket", ticketBody{Cluster: setup.ClusterID, ID: id, Address: ip, Expires: expired})
	job.Invite.Body.Bootstrap, err = json.Marshal(ticket)
	if err != nil {
		t.Fatal(err)
	}
	deviceDir := filepath.Join(setup.StateDir, "wireguard", setup.ClusterID)
	if err := os.MkdirAll(deviceDir, 0700); err != nil {
		t.Fatal(err)
	}
	device, err := json.Marshal(struct{ SigningKey []byte }{workerPrivate})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deviceDir, "device.json"), device, 0600); err != nil {
		t.Fatal(err)
	}
	cert, key, err := CreateAuthority("test recovery")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	owner := Issuer{
		invite: job.Invite, now: time.Now, authority: authority, clusterID: setup.ClusterID,
		entries: make(map[string]Entry),
		bootstrap: &bootstrapStore{
			key: ownerPrivate, client: gateway.Client(), path: filepath.Join(dir, "bindings.json"),
			records: map[string]reservation{id: {
				Ticket: ticket, Published: true, Gateway: gateway.URL, Peer: workerKey, GrantExpires: expired,
			}},
		},
	}
	entry := Entry{TicketID: id, Status: Status{IP: ip}}
	if err := owner.approve(&entry, &x509.CertificateRequest{PublicKey: workerKey}); err != nil {
		t.Fatal(err)
	}
	owner.entries[id] = entry

	companion := &recoveryCompanion{}
	if _, err := job.recoverTunnel(t.Context(), setup, companion, gateway.Client()); !errors.Is(err, ErrGrantRecoveryPending) {
		t.Fatalf("first recovery request = %v, want pending", err)
	}
	mu.Lock()
	forged := pending
	forged.Signature = make([]byte, ed25519.SignatureSize)
	mu.Unlock()
	if g, _, err := owner.decideGatewayRenewal(owner.bootstrap, gateway.URL, forged); g != nil || err != nil {
		t.Fatalf("owner accepted a forged device request: %v, %v", g, err)
	}
	if fullBatch, err := owner.pollGatewayRenewals(t.Context()); err != nil || fullBatch {
		t.Fatalf("owner poll full batch=%v error=%v", fullBatch, err)
	}
	next, err := job.recoverTunnel(t.Context(), setup, companion, gateway.Client())
	if err != nil || companion.applied != 1 || next < time.Now().Add(23*time.Hour).Unix() {
		t.Fatalf("worker recovery expiry=%d applications=%d error=%v", next, companion.applied, err)
	}
	if err := job.SaveGrantExpiry(dir, next); err != nil {
		t.Fatal(err)
	}
	if next, err := job.recoverTunnel(t.Context(), setup, companion, gateway.Client()); err != nil || next != 0 || companion.applied != 1 {
		t.Fatalf("worker reapplied its grant: expiry=%d applications=%d error=%v", next, companion.applied, err)
	}
	entry.Status.State = Rejected
	owner.entries[id] = entry
	if _, err := owner.pollGatewayRenewals(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := job.recoverTunnel(t.Context(), setup, companion, gateway.Client()); !errors.Is(err, ErrGrantRecoveryDeclined) || companion.applied != 1 {
		t.Fatalf("rejected worker recovery applications=%d error=%v", companion.applied, err)
	}
	// The same expired tunnel can recover an expired Mesh credential using
	// the original ticket and the separately enrolled Mesh key.
	job.ClusterID = owner.clusterID
	job.Claim = "existing mesh approval"
	job.Invite.Body.CA = cert
	public, membershipKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := x509.MarshalPKCS8PrivateKey(membershipKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PeerKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}), 0600); err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, membershipKey)
	if err != nil {
		t.Fatal(err)
	}
	legacyLeaf := &x509.Certificate{SerialNumber: big.NewInt(29), NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}
	rawLeaf, err := x509.CreateCertificate(rand.Reader, legacyLeaf, authority.cert, public, authority.key)
	if err != nil {
		t.Fatal(err)
	}
	job.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rawLeaf})
	job.Status.GrantExpires = expired
	entry.ID, entry.Status = identity(job.Claim), job.Status
	entry.Request = Request{Name: "existing worker", DiskMiB: 2048, WeightsMiB: 1024, CSR: csr}
	owner.path = filepath.Join(dir, "approvals.json")
	owner.entries[entry.ID] = entry
	mu.Lock()
	result, gatewayDown = renewalResult{}, true
	mu.Unlock()
	if got, expiry, err := job.recoverMembership(t.Context(), setup, companion, gateway.Client()); err == nil ||
		len(got) != 0 || expiry != 0 || companion.applied != 1 {
		t.Fatalf("gateway outage must leave both credentials unchanged: %v", err)
	}
	mu.Lock()
	gatewayDown = false
	mu.Unlock()
	if got, expiry, err := job.recoverMembership(t.Context(), setup, companion, gateway.Client()); !errors.Is(err, ErrGrantRecoveryPending) ||
		len(got) != 0 || expiry != 0 || companion.applied != 1 {
		t.Fatalf("expected recovery to wait until the owner returns, got %v", err)
	}
	if _, err := owner.pollGatewayRenewals(t.Context()); err != nil {
		t.Fatal(err)
	}
	recovered, expiry, err := job.recoverMembership(t.Context(), setup, companion, gateway.Client())
	if err != nil || len(recovered) == 0 || expiry <= time.Now().Unix() || companion.applied != 2 {
		t.Fatalf("missing recovered credentials: expiry=%d applications=%d error=%v", expiry, companion.applied, err)
	}
	if err := job.SaveGrantExpiry(dir, expiry); err != nil {
		t.Fatal(err)
	}
	if saved, err := job.SaveRenewedMembership(dir, recovered); err != nil || !saved {
		t.Fatalf("save recovered membership: changed=%t error=%v", saved, err)
	}
	if job.Claim != "existing mesh approval" || job.Status.IP != ip || job.Status.GrantExpires != expiry {
		t.Fatal("recovery did not preserve the original enrollment binding")
	}
}
