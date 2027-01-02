package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
)

func TestPublicListingRenewalAndOfflineWithdrawal(t *testing.T) {
	d := &devicePortal{
		dir: t.TempDir(), token: "local-csrf-token", owner: &ownerSettings{Mode: "public"},
	}
	desc, err := cluster.Create(d.author(), "Example mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	var offline atomic.Bool
	updates := make(chan cluster.PublicListing, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/listings/"+desc.Body.ID {
			t.Errorf("unexpected directory request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var item cluster.PublicListing
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil || item.Verify(time.Now()) != nil {
			t.Error("expected signed listing change")
		}
		updates <- item
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	d.publicDirectory, err = meshregistry.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	run := func() {
		t.Helper()
		if err := d.reconcilePublicListing(t.Context(), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() cluster.PublicListingSettings {
		t.Helper()
		settings, err := cluster.ReadPublicListingSettings(d.author())
		if err != nil {
			t.Fatal(err)
		}
		return settings
	}
	expect := func(withdraw bool) cluster.PublicListing {
		t.Helper()
		select {
		case item := <-updates:
			if item.Body.Withdrawn != withdraw {
				t.Fatalf("withdrawn = %t, want %t", item.Body.Withdrawn, withdraw)
			}
			return item
		default:
			t.Fatal("expected a directory update")
			return cluster.PublicListing{}
		}
	}

	run() // A new or previously unlisted owner is not automatically opted in.
	settings := cluster.PublicListingSettings{
		Enabled: true, RenewedAt: time.Now().Add(-25 * time.Hour),
		PublicListingDetails: cluster.PublicListingDetails{
			Description: "Review Go changes", Tags: []string{"Coding"}, ModelTags: map[string]string{"removed-model": "Research"},
		},
	}
	if err := cluster.WritePublicListingSettings(d.author(), settings); err != nil {
		t.Fatal(err)
	}
	run() // A cluster that hasn't started must not renew.
	if len(updates) != 0 {
		t.Fatal("renewed while the owner cluster was stopped")
	}

	d.members = http.NotFoundHandler()
	run() // An owner that slept past expiry publishes a fresh listing when ready.
	item := expect(false)
	if item.Body.Details.Description != settings.Description || len(item.Body.Details.ModelTags) != 0 ||
		!read().RenewedAt.Equal(item.Body.IssuedAt) {
		t.Fatalf("renewed listing: %+v", item.Body)
	}
	run() // Successful renewal resets the 12-hour interval.
	if len(updates) != 0 {
		t.Fatal("renewed again before the next interval")
	}

	offline.Store(true)
	form := url.Values{"token": {d.token}, "action": {"withdraw"}}
	req := httptest.NewRequest(http.MethodPost, "/cluster/discovery", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	d.changePublicListing(resp, req)
	if settings := read(); resp.Code != http.StatusSeeOther || settings.Enabled || !settings.WithdrawPending {
		t.Fatalf("offline withdrawal was not saved: HTTP %d, %+v", resp.Code, settings)
	}
	offline.Store(false)
	d = &devicePortal{dir: d.dir, owner: &ownerSettings{Mode: "public", Stopped: true}, publicDirectory: d.publicDirectory}
	run() // The withdrawal survives a restart and can be sent while serving is stopped.
	expect(true)
	if settings := read(); settings.Enabled || settings.WithdrawPending {
		t.Fatalf("completed withdrawal: %+v", settings)
	}
	d.owner.Stopped = false
	d.members = http.NotFoundHandler()
	run()
	if len(updates) != 0 {
		t.Fatal("renewed after opt-out")
	}

	if err := cluster.WritePublicListingSettings(d.author(), cluster.PublicListingSettings{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	d.owner.Mode = "private"
	run()
	expect(true)
	if settings := read(); settings.Enabled || settings.WithdrawPending {
		t.Fatalf("private mode did not clear discovery consent: %+v", settings)
	}
}

func TestPublicAdmissionIssuesDeviceSpecificInviteWithoutApproval(t *testing.T) {
	author := filepath.Join(t.TempDir(), "owner")
	const seed = "/ip4/10.77.93.10/tcp/41008/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	desc, err := cluster.Create(author, "Public test mesh", []string{seed})
	if err != nil {
		t.Fatal(err)
	}
	ca, keyPair, err := enrollment.CreateAuthority("Test public mesh")
	if err != nil {
		t.Fatal(err)
	}
	caSigner, err := enrollment.NewAuthority(ca, keyPair)
	if err != nil {
		t.Fatal(err)
	}
	key, secret, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := cluster.NewNetworkInvite(author, "https://10.77.93.10:38094", "public", ca, []string{seed}, time.Now().Add(time.Hour), cluster.InviteNetwork{
		WireGuard: true,
		Directory: cluster.WireGuardDirectory{
			PrimaryURL: "https://directory.example.test", AuthorityKey: base64.StdEncoding.EncodeToString(key),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	enrollmentDir := filepath.Join(author, "enrollment")
	keyFile := filepath.Join(author, "test-tunnel-authority.key")
	if err := cluster.WritePrivate(keyFile, secret); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MESH_WIREGUARD_OWNER_SERVICE", "fixture")
	t.Setenv("MESH_WIREGUARD_AUTHORITY_KEY", keyFile)
	issuer, err := enrollment.OpenIssuer(invite, caSigner, enrollmentDir)
	if err != nil {
		t.Fatal(err)
	}
	minimum := cluster.PublicWorkerRequirements{Runtime: "mlx", WeightsMiB: 1024}
	makeRequest := func(name string, memory int64) (cluster.PublicJoinRequest, [32]byte) {
		t.Helper()
		request, key, err := cluster.NewPublicJoinRequest(desc.Body.ID, name, cluster.PublicWorkerRequirements{
			Runtime: "mlx", WeightsMiB: memory, DiskMiB: 4096, CPUThreads: 2,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return request, key
	}
	eligible, deviceKey := makeRequest("Eligible", 1280)
	full, _ := makeRequest("At capacity", 1280)
	small, _ := makeRequest("Below minimum", 512)
	done, _ := makeRequest("Already decided", 1280)

	replies := make(chan cluster.PublicJoinReply, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command cluster.PublicJoinCommand
		if r.Method != http.MethodPost || r.URL.Path != "/v1/joins/"+desc.Body.ID+"/owner" ||
			json.NewDecoder(r.Body).Decode(&command) != nil || command.Verify(time.Now()) != nil {
			t.Error("expected a signed owner command")
			http.Error(w, "invalid command", http.StatusBadRequest)
			return
		}
		switch command.Body.Action {
		case "list":
			_ = json.NewEncoder(w).Encode([]meshregistry.JoinRecord{
				{Request: full}, {Request: eligible}, {Request: small},
				{Request: done, Reply: cluster.PublicJoinReply{Decision: "approved"}},
			})
		case "decide":
			if command.Body.RequestID != eligible.ID {
				t.Error("sent a decision for an ineligible request")
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			select {
			case replies <- command.Body.Reply:
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Error("posted more than one decision")
				w.WriteHeader(http.StatusConflict)
			}
		default:
			t.Errorf("unexpected action %q", command.Body.Action)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	directory, err := meshregistry.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	settings := cluster.PublicListingSettings{PublicJoinPool: "10.77.93.8/29", PublicJoinLimit: 1,
		PublicListingDetails: cluster.PublicListingDetails{MinimumWorker: minimum}}
	err = admitPublicJoins(t.Context(), author, directory, settings, func(request cluster.PublicJoinRequest,
		pool string, limit int, resources cluster.PublicWorkerRequirements) (cluster.PublicJoinReply, error) {
		if pool != settings.PublicJoinPool || limit != settings.PublicJoinLimit || resources != minimum {
			t.Fatal("admission did not apply the owner's current policy")
		}
		switch request.ID {
		case full.ID:
			return cluster.PublicJoinReply{}, enrollment.ErrPublicJoinCapacity
		case eligible.ID:
			return issuer.ApprovePublicJoin(request, pool, limit, resources)
		default:
			t.Fatal("attempted to issue an invite for an ineligible request")
			return cluster.PublicJoinReply{}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case reply := <-replies:
		raw, err := eligible.OpenInvite(reply, deviceKey, time.Now())
		if err != nil || len(raw) == 0 {
			t.Fatalf("requester could not open its automatic invite: %v", err)
		}
	default:
		t.Fatal("expected an automatic join decision")
	}
}
