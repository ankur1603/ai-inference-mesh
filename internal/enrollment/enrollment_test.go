package enrollment

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestSignedPolicyAndEnrollment(t *testing.T) {
	root := t.TempDir()
	author := filepath.Join(root, "author")
	desc, err := cluster.Create(author, "Office", []string{"/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"})
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := CreateAuthority("Test CA")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"private", "public"} {
		t.Run(mode, func(t *testing.T) {
			invite, err := cluster.NewInvite(author, "https://127.0.0.1:8093", mode, ca, nil, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			tampered := invite
			tampered.Body.Endpoint = "https://127.0.0.1:9000"
			altered, _ := json.Marshal(tampered)
			if _, _, err := cluster.ParseInvite(altered, desc.Body.ID, time.Now()); err == nil {
				t.Fatal("unsigned endpoint change accepted")
			}
			raw, _ := json.Marshal(invite)
			joining := filepath.Join(root, mode+"-device")
			job, err := NewJobWithRuntime(joining, raw, desc.Body.ID, Request{Name: "Laptop", Platform: "windows/amd64", DiskMiB: 1024, WeightsMiB: 512, CPUThreads: 2}, "llama.cpp")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(joining, cluster.DescriptorFile)); !os.IsNotExist(err) {
				t.Fatalf("profile installed before approval: %v", err)
			}
			issuerPath := filepath.Join(root, mode+"-issuer")
			issuer, err := OpenIssuer(invite, authority, issuerPath)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{"request": job.Request, "claim": job.Claim})
			saved, err := ReadJob(joining)
			if err != nil || saved.Resources().Runtime != "llama.cpp" || bytes.Contains(body, []byte("llama.cpp")) {
				t.Fatal("runtime must persist only in local worker state")
			}
			post := func(token string) int {
				request := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(body))
				request.RemoteAddr = "192.168.1.40:31002"
				request.Header.Set("Authorization", "Bearer "+token)
				response := httptest.NewRecorder()
				issuer.Handler().ServeHTTP(response, request)
				return response.Code
			}
			if code := post("wrong"); code != http.StatusForbidden {
				t.Fatalf("bad invite status = %d", code)
			}
			for range 2 {
				if code := post(invite.Body.Token); code != http.StatusOK {
					t.Fatalf("submit status = %d", code)
				}
			}
			entries := issuer.Entries()
			if len(entries) != 1 {
				t.Fatalf("repeated submit saved %d jobs", len(entries))
			}
			if entries[0].Request.CPUThreads != 2 {
				t.Fatalf("wrong CPU thread budget: %d", entries[0].Request.CPUThreads)
			}
			if mode == "private" {
				if entries[0].Status.State != Pending || len(entries[0].Status.Certificate) != 0 {
					t.Fatal("private request bypassed approval")
				}
				if err := issuer.Decide(entries[0].ID, true); err != nil {
					t.Fatal(err)
				}
			}
			reopened, err := OpenIssuer(invite, authority, issuerPath)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, Endpoint, nil)
			request.Header.Set("Authorization", "Bearer "+job.Claim)
			response := httptest.NewRecorder()
			reopened.Handler().ServeHTTP(response, request)
			if err := json.Unmarshal(response.Body.Bytes(), &job.Status); err != nil {
				t.Fatal(err)
			}
			if job.Status.State != Approved || job.Status.IP != "192.168.1.40" {
				t.Fatalf("wrong enrollment status: %s", job.Status.State)
			}
			if err := job.Install(joining); err != nil {
				t.Fatal(err)
			}
			if _, err := cluster.ReadDescriptor(joining); err != nil {
				t.Fatal(err)
			}
			keyBefore, err := os.ReadFile(filepath.Join(joining, PeerKey))
			if err != nil {
				t.Fatal(err)
			}
			claim := job.Claim
			updated, err := cluster.NewInvite(author, "https://127.0.0.1:8094", mode, ca, nil, time.Now().Add(8*24*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			newRaw, err := json.Marshal(updated)
			if err != nil {
				t.Fatal(err)
			}
			if err := job.RefreshInvite(joining, newRaw, time.Now()); err != nil {
				t.Fatal(err)
			}
			if job.Invite.Body.Endpoint != updated.Body.Endpoint || job.Claim != claim || job.Status.State != Approved {
				t.Fatal("address refresh changed an approved enrollment")
			}
			if err := job.RefreshInvite(joining, newRaw, time.Now().Add(7*24*time.Hour+time.Minute)); err != nil {
				t.Fatal(err)
			}
			if job.Claim == claim || job.Status.State == Approved {
				t.Fatal("expired peer certificate did not return to enrollment")
			}
			keyAfter, err := os.ReadFile(filepath.Join(joining, PeerKey))
			if err != nil || !bytes.Equal(keyBefore, keyAfter) {
				t.Fatal("address refresh and renewal must preserve the peer key")
			}
		})
	}
}

func TestWireGuardInviteBindsNetworkAndReissuesMembership(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	author, joining := filepath.Join(root, "author"), filepath.Join(root, "joined")
	const peerID = "12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	desc, err := cluster.Create(author, "WireGuard pilot", []string{"/ip4/127.0.0.1/tcp/41001/p2p/" + peerID})
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := CreateAuthority("Test CA")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	lan, err := cluster.NewInvite(author, "https://127.0.0.1:8093", "public", ca, nil, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	wireGuard, err := cluster.NewNetworkInvite(author, "https://10.77.0.10:8093", "public", ca,
		[]string{"/ip4/10.77.0.10/tcp/41001/p2p/" + peerID}, now.Add(time.Hour), cluster.InviteNetwork{WireGuard: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(lan)
	job, err := NewJob(joining, raw, desc.Body.ID, Request{Name: "Laptop", Platform: "darwin/arm64", DiskMiB: 1024, WeightsMiB: 512})
	if err != nil {
		t.Fatal(err)
	}
	submit := func(invite cluster.Invite, address string) (*httptest.ResponseRecorder, int) {
		t.Helper()
		issuer, err := OpenIssuer(invite, authority, filepath.Join(root, "issuer"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"request": job.Request, "claim": job.Claim})
		req := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(body))
		req.RemoteAddr = address
		req.Header.Set("Authorization", "Bearer "+invite.Body.Token)
		res := httptest.NewRecorder()
		issuer.Handler().ServeHTTP(res, req)
		return res, res.Code
	}
	response, code := submit(lan, "192.168.1.40:31002")
	if code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &job.Status) != nil || job.Status.State != Approved {
		t.Fatalf("initial enrollment = %d: %s", code, response.Body)
	}
	claim := job.Claim
	raw, _ = json.Marshal(wireGuard)
	tampered := wireGuard
	tampered.Body.WireGuard = false
	altered, _ := json.Marshal(tampered)
	if _, _, err := cluster.ParseInvite(altered, desc.Body.ID, now); err == nil {
		t.Fatal("accepted an unsigned transport change")
	}
	if err := job.RefreshInvite(joining, raw, now); err != nil || job.Claim == claim || job.Status.State == Approved {
		t.Fatalf("transport change must request a new certificate, err=%v", err)
	}
	if _, code := submit(wireGuard, "127.0.0.1:31002"); code != http.StatusBadRequest {
		t.Fatalf("non-tunnel enrollment = %d", code)
	}
	response, code = submit(wireGuard, "10.77.0.11:31002")
	if code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &job.Status) != nil ||
		job.Status.State != Approved || job.Status.IP != "10.77.0.11" {
		t.Fatalf("tunnel enrollment = %d: %s", code, response.Body)
	}
	if err := job.Install(joining); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	directory := cluster.WireGuardDirectory{PrimaryURL: "https://primary.example.com", BackupURL: "https://backup.example.com",
		AuthorityKey: base64.StdEncoding.EncodeToString(pub)}
	updated, err := wireGuard.WithWireGuardDirectory(author, desc, directory, now)
	if err != nil {
		t.Fatal(err)
	}
	tampered = updated
	tampered.Body.Directory.BackupURL = "https://other.example.com"
	altered, _ = json.Marshal(tampered)
	if _, _, err := cluster.ParseInvite(altered, desc.Body.ID, now); err == nil {
		t.Fatal("accepted an unsigned directory change")
	}
	certificate := job.Status.Certificate
	raw, _ = json.Marshal(updated)
	if err := job.RefreshInvite(joining, raw, now); err != nil {
		t.Fatal(err)
	}
	saved, err := ReadJob(joining)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Invite.Body.Directory != directory || saved.Status.State != Approved || !bytes.Equal(saved.Status.Certificate, certificate) {
		t.Fatal("expected directory settings to be persisted with the existing membership")
	}
}

func TestIssuerRotatesExpiredInviteWhileRunning(t *testing.T) {
	author := filepath.Join(t.TempDir(), "author")
	desc, err := cluster.Create(author, "Office", []string{"/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"})
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := CreateAuthority("Test CA")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	issue := func(now time.Time) (cluster.Invite, []byte, error) {
		invite, err := cluster.NewInvite(author, "https://127.0.0.1:8093", "public", ca, nil, now.Add(time.Hour))
		if err != nil {
			return invite, nil, err
		}
		raw, err := json.Marshal(invite)
		return invite, raw, err
	}
	old, raw, err := issue(now)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := OpenIssuer(old, authority, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	issuer.now = func() time.Time { return now }
	issuer.ManageInvites(raw, issue)
	now = old.Body.Expires.Add(time.Second)
	fresh, err := issuer.DownloadInvite()
	if err != nil {
		t.Fatal(err)
	}
	replacement, _, err := cluster.ParseInvite(fresh, desc.Body.ID, now)
	if err != nil || replacement.Body.Token == old.Body.Token {
		t.Fatalf("fresh invite has not rotated: %v", err)
	}
	job, err := NewJob(t.TempDir(), fresh, desc.Body.ID, Request{Name: "Member", DiskMiB: 1024, WeightsMiB: 512})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"request": job.Request, "claim": job.Claim})
	withoutCompute := job.Request
	withoutCompute.WeightsMiB = 0
	badBody, err := json.Marshal(map[string]any{"request": withoutCompute, "claim": job.Claim})
	if err != nil {
		t.Fatal(err)
	}
	noWorker := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(badBody))
	noWorker.Header.Set("Authorization", "Bearer "+replacement.Body.Token)
	badResponse := httptest.NewRecorder()
	issuer.Handler().ServeHTTP(badResponse, noWorker)
	if badResponse.Code != http.StatusBadRequest {
		t.Fatalf("a peer enrolled without worker resources: HTTP %d", badResponse.Code)
	}

	for token, want := range map[string]int{old.Body.Token: http.StatusForbidden, replacement.Body.Token: http.StatusOK} {
		request := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		issuer.Handler().ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Fatalf("got %d, want %d: %s", recorder.Code, want, recorder.Body.String())
		}
	}
}

func TestUpdateResourcesPreservesLegacyApprovedMembership(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, PeerKey)
	key := []byte("existing peer key")
	if err := os.WriteFile(keyPath, key, 0600); err != nil {
		t.Fatal(err)
	}
	job := Job{ClusterID: "original-cluster", Claim: "original-claim", Submitted: true,
		Request: Request{Name: "Laptop", DiskMiB: 1024},
		Status:  Status{State: Approved, Certificate: []byte("existing certificate")}}
	if err := job.save(dir); err != nil {
		t.Fatal(err)
	}
	resources := WorkerResources{DiskMiB: 2048, WeightsMiB: 512, CPUThreads: 2}
	if err := job.UpdateWorkerResources(dir, resources); err != nil {
		t.Fatal(err)
	}
	saved, err := ReadJob(dir)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Resources() != resources || saved.Request.WeightsMiB != 0 || saved.Claim != "original-claim" ||
		saved.ClusterID != "original-cluster" || saved.Status.State != Approved || !bytes.Equal(saved.Status.Certificate, job.Status.Certificate) {
		t.Fatal("resource change altered the enrollment or failed to persist")
	}
	if current, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(current, key) {
		t.Fatal("resource change altered the existing peer key")
	}
	if err := job.UpdateWorkerResources(dir, WorkerResources{DiskMiB: 2048}); err == nil {
		t.Fatal("resource change accepted requester-only mode")
	}
}

func TestApprovedEntryIsRetainedWhileCertificateIsValid(t *testing.T) {
	now := time.Now()
	ca, key, err := CreateAuthority("Enrollment retention test")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _, err := authority.OwnerCredentials("Laptop", "127.0.0.1", "cluster", nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{Created: now.Add(-48 * time.Hour), Status: Status{State: Approved, Certificate: cert}}
	if entry.pastRetention(now) || entry.PeerID() == "" {
		t.Fatal("the active enrolled device was lost from the inventory")
	}
	if !entry.pastRetention(now.Add(8 * 24 * time.Hour)) {
		t.Fatal("expired membership was retained past its approval lifetime")
	}
}

func TestWireGuardPortRefreshPreservesOrRestoresOriginalRecoveryTicket(t *testing.T) {
	now := time.Now().UTC()
	root := t.TempDir()
	author, joined := filepath.Join(root, "author"), filepath.Join(root, "joined")
	seed := "/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	desc, err := cluster.Create(author, "Recovery mesh", []string{seed})
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := CreateAuthority("Test CA")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	pub, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	directory := cluster.WireGuardDirectory{PrimaryURL: "https://gateway.example.test", AuthorityKey: base64.StdEncoding.EncodeToString(pub)}
	network := cluster.InviteNetwork{WireGuard: true, Directory: directory}
	manual, err := cluster.NewNetworkInvite(author, "https://10.77.0.10:38094", "private", ca, nil, now.Add(time.Hour), network)
	if err != nil {
		t.Fatal(err)
	}
	const workerIP = "10.77.0.11"
	oldExpiry := now.Add(-time.Hour)
	createOriginal := func(ip string) []byte {
		t.Helper()
		base, err := cluster.NewNetworkInvite(author, "https://10.77.0.10:8094", "private", ca, nil, now.Add(time.Hour), network)
		if err != nil {
			t.Fatal(err)
		}
		setup := OwnerSetup(joined, directory)
		oldTicket, err := json.Marshal(signRecord(signer, "bootstrap-ticket", ticketBody{
			Cluster: setup.ClusterID, ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Address: ip, Expires: oldExpiry.Unix(),
		}))
		if err != nil {
			t.Fatal(err)
		}
		original, err := base.WithWireGuardBootstrap(author, desc, oldTicket, oldExpiry.Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	originalRaw := createOriginal(workerIP)
	if _, _, err := cluster.ParseInvite(originalRaw, desc.Body.ID, now); err == nil {
		t.Fatal("an expired invite must not authorize new enrollment")
	}
	original, err := cluster.ParseRecoveryInvite(originalRaw, desc.Body.ID)
	if err != nil {
		t.Fatal(err)
	}
	peer, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer := Issuer{authority: authority, clusterID: desc.Body.ID, now: func() time.Time { return now }}
	entry := Entry{Status: Status{IP: workerIP}}
	if err := issuer.approve(&entry, &x509.CertificateRequest{PublicKey: peer}); err != nil {
		t.Fatal(err)
	}
	job := Job{Invite: original, ClusterID: desc.Body.ID, Claim: "original approval", Submitted: true, Status: entry.Status}
	job.Status.GrantExpires = oldExpiry.Unix()
	newRaw, err := json.Marshal(manual)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.RefreshInvite(joined, newRaw, now); err != nil {
		t.Fatal(err)
	}
	if !job.WireGuardRecoveryAvailable() || !bytes.Equal(job.wireGuardRecoveryTicket(), original.Body.Bootstrap) ||
		job.Invite.Body.Endpoint != manual.Body.Endpoint || len(job.Invite.Body.Bootstrap) != 0 {
		t.Fatal("port refresh lost the authorized recovery binding or changed the signed invite")
	}
	// Reproduce a Preview 26 profile whose manual refresh already lost the ticket.
	job.RecoveryTicket = nil
	if err := job.RestoreWireGuardRecovery(joined, createOriginal("10.77.0.12")); err == nil {
		t.Fatal("accepted another device's original invitation")
	}
	if err := job.RestoreWireGuardRecovery(joined, originalRaw); err != nil {
		t.Fatal(err)
	}
	reopened, err := ReadJob(joined)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.WireGuardRecoveryAvailable() || !bytes.Equal(reopened.wireGuardRecoveryTicket(), original.Body.Bootstrap) ||
		reopened.Invite.Body.Endpoint != manual.Body.Endpoint || reopened.Claim != "original approval" ||
		reopened.Status.State != Approved || reopened.Status.IP != workerIP {
		t.Fatal("restoration did not preserve the port and the existing approval")
	}
}
