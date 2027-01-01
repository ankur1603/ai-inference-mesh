package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/wgservice"
)

type renewalRecorder struct{ grant grant }

func (r *renewalRecorder) Renew(_ context.Context, _ wgservice.Setup, raw json.RawMessage) error {
	return json.Unmarshal(raw, &r.grant)
}

func TestDeviceInviteRoundTrip(t *testing.T) {
	t.Setenv("MESH_WIREGUARD_OWNER_SERVICE", "")
	t.Setenv("MESH_WIREGUARD_AUTHORITY_KEY", "")
	root := t.TempDir()
	author, dir, joining := filepath.Join(root, "owner"), filepath.Join(root, "owner", "enrollment"), filepath.Join(root, "joined")
	const ip = "10.77.0.11"
	const seed = "/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	desc, err := cluster.Create(author, "Test", []string{seed})
	check(err)
	ca, key, err := CreateAuthority("Test CA")
	check(err)
	authority, err := NewAuthority(ca, key)
	check(err)
	pub, priv, err := ed25519.GenerateKey(nil)
	check(err)
	peer, peerKey, err := ed25519.GenerateKey(nil)
	check(err)
	var mu sync.Mutex
	var granted *grant
	failFirst := true
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var msg struct {
			Ticket  ticket
			Grant   *grant
			Request json.RawMessage
		}
		if r.URL.Path != "/v1/bootstrap" || json.NewDecoder(r.Body).Decode(&msg) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if msg.Grant != nil {
			if failFirst {
				failFirst = false
				http.Error(w, "unavailable", 503)
				return
			}
			g := msg.Grant
			expected := signRecord(priv, "grant", g.Body)
			if !bytes.Equal(expected.Signature, g.Signature) || !bytes.Equal(g.Body.PeerKey, peer) || g.Body.Address != ip {
				http.Error(w, "bad grant", 400)
				return
			}
			granted = g
		}
		state := map[string]any{"PeerKey": peer, "WireGuardKey": base64.StdEncoding.EncodeToString(peer)}
		if len(msg.Request) > 0 {
			state["Grant"] = granted
		}
		_ = json.NewEncoder(w).Encode(state)
	}))
	defer gateway.Close()
	directory := cluster.WireGuardDirectory{PrimaryURL: gateway.URL, AuthorityKey: base64.StdEncoding.EncodeToString(pub)}
	now := time.Now()
	base, err := cluster.NewNetworkInvite(author, "https://10.77.0.10:8093", "private", ca, nil, now.Add(48*time.Hour), cluster.InviteNetwork{WireGuard: true, Directory: directory})
	check(err)
	owner, err := OpenIssuer(base, authority, dir)
	check(err)
	if _, err := owner.DeviceInvite("test", ip); err == nil {
		t.Fatal("issued without authority")
	}
	check(cluster.WritePrivate(filepath.Join(dir, "wireguard-authority.key"), priv))
	reopen := func() *Issuer {
		i, err := OpenIssuer(base, authority, dir)
		check(err)
		i.bootstrap.client = gateway.Client()
		return i
	}
	owner = reopen()
	raw, err := owner.DeviceInvite("laptop", ip)
	check(err)
	if _, err := owner.DeviceInvite("duplicate", ip); err == nil {
		t.Fatal("address reuse")
	}
	if _, err := owner.DeviceInvite("owner", "10.77.0.10"); err == nil {
		t.Fatal("owner address allowed")
	}
	manual, _ := json.Marshal(base)
	job, err := NewJob(joining, manual, desc.Body.ID, Request{Name: "Worker", Platform: "darwin", DiskMiB: 1024, WeightsMiB: 512})
	check(err)
	oldCSR := job.Request.CSR
	if job.ReplaceUnsubmittedInvite(joining, manual) == nil {
		t.Fatal("accepted another manual invite")
	}
	check(job.ReplaceUnsubmittedInvite(joining, raw))
	if !bytes.Equal(job.Request.CSR, oldCSR) {
		t.Fatal("replacement lost identity")
	}
	if job.Invite.Body.Token == base.Body.Token || job.Invite.Body.Expires.After(time.Now().Add(time.Hour)) {
		t.Fatal("invite scope")
	}
	setup := wgservice.Setup{ClusterID: desc.Body.ID, StateDir: joining, Directory: directory}
	device := filepath.Join(joining, "wireguard", desc.Body.ID, "device.json")
	companion := os.Getenv("MESH_TEST_COMPANION")
	if companion != "" {
		c, err := wgservice.Open(companion)
		check(err)
		check(c.Prepare(t.Context(), setup))
		peer, err = base64.StdEncoding.DecodeString(setup.PublicKey())
		check(err)
	} else {
		data, _ := json.Marshal(map[string]any{"SigningKey": peerKey})
		check(cluster.WritePrivate(device, data))
	}
	row := owner.Tunnels(t.Context(), true).Rows[0]
	if !row.Pending || row.Key != setup.PublicKey() {
		t.Fatal("device not displayed")
	}
	if owner.DecideTunnel(t.Context(), row.ID, row.Key, "wrong tunnel", true) == nil {
		t.Fatal("accepted wrong tunnel key")
	}
	if owner.DecideTunnel(t.Context(), row.ID, "wrong key", row.WireKey, true) == nil {
		t.Fatal("approved wrong key")
	}
	if owner.DecideTunnel(t.Context(), row.ID, row.Key, row.WireKey, true) == nil {
		t.Fatal("failed gateway delivery reported success")
	}
	owner = reopen()
	if !owner.Tunnels(t.Context(), false).Rows[0].Retry {
		t.Fatal("lost approval during outage")
	}

	// An inactive owner's separate binder must finish writing before
	// the gateway receives the grant.
	owner.bootstrap.service = "saved"
	owner.bootstrap.bindOwner = func(context.Context, string, []byte) error {
		t.Fatal("saved approval tried to mutate the running interface")
		return nil
	}
	owner.bootstrap.bindSavedOwner = func(context.Context, string, []byte) error {
		return errors.New("stopped service has not been upgraded")
	}
	if err := owner.DecideSavedTunnel(t.Context(), row.ID, row.Key, row.WireKey); err == nil {
		t.Fatal("grant delivery succeeded without a saved binding")
	}
	mu.Lock()
	premature := granted != nil
	mu.Unlock()
	if premature {
		t.Fatal("gateway got grant before peer was persisted")
	}
	owner.bootstrap.bindSavedOwner = func(_ context.Context, service string, data []byte) error {
		if service != "saved" {
			t.Fatalf("wrong owner service %q", service)
		}
		var b signedRecord[ownerBinding]
		check(json.Unmarshal(data, &b))
		if b.Body.Address != ip || b.Body.Owner != "10.77.0.10" || b.Body.Key != row.WireKey ||
			!bytes.Equal(signRecord(priv, "peer-binding", b.Body).Signature, b.Signature) {
			t.Fatal("saved binder did not receive the expected signed peer")
		}
		return nil
	}
	check(owner.DecideSavedTunnel(t.Context(), row.ID, row.Key, row.WireKey))
	if companion != "" {
		cert := filepath.Join(root, "gateway.pem")
		check(os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw}), 0600))
		invite := filepath.Join(root, "test.mesh-invite")
		check(os.WriteFile(invite, raw, 0600))
		output, err := exec.Command(companion, "bootstrap", "request", "-authority", directory.AuthorityKey, "-ca", cert, "-directory", gateway.URL, "-device", device, "-ticket", invite, "-out", filepath.Join(root, "grant.json")).CombinedOutput()
		if err != nil || !bytes.Contains(output, []byte("approved")) {
			t.Fatalf("companion: %v %s", err, output)
		}
	}
	owner = reopen()
	submit := func(claim, address string, proof []byte) int {
		body, _ := json.Marshal(map[string]any{"request": job.Request, "claim": claim, "wireguard_proof": proof})
		req := httptest.NewRequest("POST", Endpoint, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+job.Invite.Body.Token)
		req.RemoteAddr = address + ":1234"
		w := httptest.NewRecorder()
		owner.Handler().ServeHTTP(w, req)
		return w.Code
	}
	proof, err := setup.SignEnrollment(enrollmentProof(job.Invite.Body.Token, job.Claim, job.Request.CSR))
	check(err)
	if submit(job.Claim, ip, nil) != 403 || submit(job.Claim, "10.77.0.12", proof) != 403 {
		t.Fatal("missing proof or wrong address accepted")
	}
	cert, err := authority.ServerCertificate("127.0.0.1")
	check(err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = ip + ":1234"
		owner.Handler().ServeHTTP(w, r)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	job.Invite.Body.Endpoint = server.URL
	check(job.Advance(t.Context(), joining))
	if job.Status.State != Approved || job.Status.GrantExpires == 0 {
		t.Fatal("second approval required")
	}
	check(job.Install(joining))
	if submit(job.Claim, ip, proof) != 200 {
		t.Fatal("retry failed")
	}
	other := job.Claim + "2"
	proof, err = setup.SignEnrollment(enrollmentProof(job.Invite.Body.Token, other, job.Request.CSR))
	check(err)
	if submit(other, ip, proof) != 409 {
		t.Fatal("ticket replay")
	}
	server.Close()
	owner = reopen()
	owner.now = func() time.Time { return now.Add(21 * time.Hour) }
	renew := func(claim, address string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", grantEndpoint, nil)
		req.RemoteAddr = address + ":1234"
		req.Header.Set("Authorization", "Bearer "+claim)
		w := httptest.NewRecorder()
		owner.Handler().ServeHTTP(w, req)
		return w
	}
	if renew(other, ip).Code != 403 || renew(job.Claim, "10.77.0.12").Code != 403 {
		t.Fatal("invalid renewal")
	}
	// A policy change also applies to an existing enrollment with an unchanged invite.
	owner.GrantDays = func() int { return 2 }
	w := renew(job.Claim, ip)
	var renewed grant
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &renewed) != nil || renewed.Body.Expires != owner.now().Add(48*time.Hour).Unix() || !bytes.Equal(renewed.Body.PeerKey, peer) {
		t.Fatal("renewal failed")
	}
	if entries := owner.Entries(); len(entries) != 1 || entries[0].Status.GrantExpires != renewed.Body.Expires {
		t.Fatal("owner dashboard did not receive the latest issued grant expiry")
	}
	renewServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = ip + ":1234"
		owner.Handler().ServeHTTP(w, r)
	}))
	renewServer.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	renewServer.StartTLS()
	defer renewServer.Close()
	job.Invite.Body.Endpoint = renewServer.URL
	recorder := new(renewalRecorder)
	expiry, err := job.RenewTunnel(t.Context(), setup, recorder)
	check(err)
	check(job.SaveGrantExpiry(joining, expiry))
	saved, err := ReadJob(joining)
	check(err)
	if recorder.grant.Body.Expires != renewed.Body.Expires || saved.Status.GrantExpires != expiry {
		t.Fatal("renewal not applied or persisted")
	}
	owner.mu.Lock()
	owner.GrantDays = func() int { return 30 }
	owner.mu.Unlock()
	refreshed, err := job.RefreshTunnel(t.Context(), setup, recorder)
	check(err)
	if want := owner.now().Add(30 * 24 * time.Hour).Unix(); refreshed != want || recorder.grant.Body.Expires != want {
		t.Fatalf("manual refresh did not pick up the new owner policy: expiry %d, want %d", refreshed, want)
	}
	check(job.SaveGrantExpiry(joining, refreshed))
	if next, err := job.RefreshTunnel(t.Context(), setup, recorder); err != nil || next != 0 {
		t.Fatalf("repeated refresh requested another installation: expiry %d, err %v", next, err)
	}
	renewServer.Close()
	owner.now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	if res := renew(job.Claim, ip); res.Code != http.StatusForbidden {
		t.Fatalf("expired Mesh membership renewed a still-valid WireGuard grant: %d", res.Code)
	}
	if submit(job.Claim, ip, proof) != 403 {
		t.Fatal("expired invitation accepted")
	}
}
