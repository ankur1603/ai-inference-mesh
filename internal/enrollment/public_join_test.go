package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestPublicJoinFromApprovalToMembership(t *testing.T) {
	t.Setenv("MESH_WIREGUARD_OWNER_SERVICE", "fixture")
	t.Setenv("MESH_WIREGUARD_AUTHORITY_KEY", "")
	root := t.TempDir()
	author, dir := filepath.Join(root, "owner"), filepath.Join(root, "owner", "enrollment")
	desc, err := cluster.Create(author, "Public fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	ca, caKey, err := CreateAuthority("Public fixture CA")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	peer, peerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const ownerIP = "10.77.0.10"
	const workerIP = "10.77.0.11"
	const seed = "/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	wireKey := base64.StdEncoding.EncodeToString(peer)
	grants := make(chan grant, 2)
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Ticket ticket
			Grant  *grant
		}
		if r.URL.Path != "/v1/bootstrap" || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid gateway request", http.StatusBadRequest)
			return
		}
		if request.Grant != nil {
			grants <- *request.Grant
		}
		_ = json.NewEncoder(w).Encode(gatewayState{PeerKey: peer, WireGuardKey: wireKey})
	}))
	defer gateway.Close()
	directory := cluster.WireGuardDirectory{PrimaryURL: gateway.URL, AuthorityKey: base64.StdEncoding.EncodeToString(pub)}
	now := time.Now()
	invite, err := cluster.NewNetworkInvite(author, "https://"+ownerIP+":8093", "public", ca, []string{seed},
		now.Add(48*time.Hour), cluster.InviteNetwork{WireGuard: true, Directory: directory})
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.WritePrivate(filepath.Join(dir, "wireguard-authority.key"), private); err != nil {
		t.Fatal(err)
	}
	reopen := func() *Issuer {
		t.Helper()
		issuer, err := OpenIssuer(invite, authority, dir)
		if err != nil {
			t.Fatal(err)
		}
		issuer.bootstrap.client = gateway.Client()
		issuer.bootstrap.bindOwner = func(_ context.Context, service string, raw []byte) error {
			var binding signedRecord[ownerBinding]
			if json.Unmarshal(raw, &binding) != nil || service != "fixture" || binding.Body.Address != workerIP ||
				binding.Body.Owner != ownerIP || binding.Body.Key != wireKey {
				t.Fatal("incorrect owner peer binding")
			}
			return nil
		}
		return issuer
	}
	issuer := reopen()
	// The pre-existing private invite occupies .9. The owner occupies .10.
	if _, err := issuer.DeviceInvite("private device", "10.77.0.9"); err != nil {
		t.Fatal(err)
	}
	resources := cluster.PublicWorkerRequirements{Runtime: "mlx", WeightsMiB: 4096, DiskMiB: 8192, CPUThreads: 2}
	request, device, err := cluster.NewPublicJoinRequest(desc.Body.ID, "Public device", resources, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.ApprovePublicJoin(request, "10.77.0.8/29", 1, cluster.PublicWorkerRequirements{WeightsMiB: 8192}); err == nil {
		t.Fatal("accepted a device below the owner’s minimum")
	}
	reply, err := issuer.ApprovePublicJoin(request, "10.77.0.8/29", 1, resources)
	if err != nil {
		t.Fatal(err)
	}
	// Retrying after a restart returns the same ciphertext and reservation.
	issuer = reopen()
	retry, err := issuer.ApprovePublicJoin(request, "10.77.0.8/29", 1, resources)
	if err != nil || !bytes.Equal(retry.Sealed, reply.Sealed) {
		t.Fatalf("approval retry changed the device invite: %v", err)
	}
	second, other, err := cluster.NewPublicJoinRequest(desc.Body.ID, "Other device", resources, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.ApprovePublicJoin(second, "10.77.0.8/29", 1, resources); err == nil {
		t.Fatal("the owner’s public join limit was not enforced")
	}
	if _, err := request.OpenInvite(reply, other, now); err == nil {
		t.Fatal("another device opened the enrollment invite")
	}
	raw, err := request.OpenInvite(reply, device, now)
	if err != nil {
		t.Fatal(err)
	}
	job, err := NewJobWithRuntime(filepath.Join(root, "worker"), raw, desc.Body.ID,
		Request{Name: request.Name, Platform: "darwin", Runtime: resources.Runtime,
			DiskMiB: resources.DiskMiB, WeightsMiB: resources.WeightsMiB, CPUThreads: int(resources.CPUThreads)}, resources.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	// The owner background task completes the originally approved request.
	issuer.finishPublicJoinGrants(t.Context())
	select {
	case g := <-grants:
		expected := signRecord(private, "grant", g.Body)
		if g.Body.Address != workerIP || !bytes.Equal(g.Body.PeerKey, peer) ||
			!bytes.Equal(g.Signature, expected.Signature) {
			t.Fatal("unexpected grant")
		}
	default:
		t.Fatal("no automatic WireGuard grant")
	}

	submit := func(request Request) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"request": request, "claim": job.Claim,
			"wireguard_proof": ed25519.Sign(peerKey, enrollmentProof(job.Invite.Body.Token, job.Claim, request.CSR))})
		req := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+job.Invite.Body.Token)
		req.RemoteAddr = workerIP + ":1234"
		w := httptest.NewRecorder()
		issuer.Handler().ServeHTTP(w, req)
		return w
	}
	changed := job.Request
	changed.Runtime = "llama.cpp"
	if resp := submit(changed); resp.Code != http.StatusForbidden {
		t.Fatalf("unapproved resources accepted: %d", resp.Code)
	}
	response := submit(job.Request)
	var status Status
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &status) != nil ||
		status.State != Approved || status.GrantExpires == 0 || len(status.Certificate) == 0 {
		t.Fatalf("public join did not issue membership: %d, %s", response.Code, response.Body)
	}
}
