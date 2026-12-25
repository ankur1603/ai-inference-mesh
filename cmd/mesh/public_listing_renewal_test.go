package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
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
