package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
)

func TestPublicDiscoveryPages(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "local-csrf-token", admin: localAdmin{disabled: true}}
	desc, err := cluster.Create(d.author(), "<Example mesh>", nil)
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(t.TempDir(), "listing-fixture.gguf")
	if err := os.WriteFile(weights, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.AddWholeText(d.author(), "test-model", weights); err != nil {
		t.Fatal(err)
	}
	details := cluster.PublicListingDetails{
		Description: "Review Go changes", ModelTags: map[string]string{"test-model": "Coding"},
		InviteRequests: "accepting", MinimumWorker: cluster.PublicWorkerRequirements{Runtime: "mlx", WeightsMiB: 4096},
	}
	item, err := cluster.SignPublicListing(d.author(), time.Now(), false, details)
	if err != nil {
		t.Fatal(err)
	}
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/listings":
			if purpose := r.URL.Query().Get("purpose"); purpose == "" || purpose == "Coding" {
				_ = json.NewEncoder(w).Encode([]cluster.PublicListing{item})
			} else {
				_ = json.NewEncoder(w).Encode([]cluster.PublicListing{})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/listings/"+desc.Body.ID:
			http.NotFound(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/listings/"+desc.Body.ID:
			var listing cluster.PublicListing
			if json.NewDecoder(r.Body).Decode(&listing) != nil || listing.Verify(time.Now()) != nil || listing.Body.Withdrawn || listing.Body.Details.ModelTags["test-model"] != "Coding" ||
				listing.Body.Details.InviteRequests != "paused" || listing.Body.Details.MinimumWorker.DiskMiB != 8192 {
				t.Error("expected signed publication")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected directory request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer directory.Close()
	d.publicDirectory, err = meshregistry.NewClient(directory.URL)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	d.publicDiscoveryRoutes(mux)
	req := func(method, path, token string) *httptest.ResponseRecorder {
		var form url.Values
		if method == http.MethodPost {
			form = url.Values{"token": {token}, "action": {"publish"}, "tag": {"Research"}, "model-purpose:test-model": {"Coding"},
				"invite_requests": {"paused"}, "minimum_disk": {"8192"},
			}
		}
		request := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, request)
		return w
	}
	result := req(http.MethodGet, "/discover?purpose=Coding", "")
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "&lt;Example mesh&gt;") ||
		!strings.Contains(result.Body.String(), "Import an invite") ||
		!strings.Contains(result.Body.String(), "Review Go changes") ||
		!strings.Contains(result.Body.String(), "Accepting members") ||
		!strings.Contains(result.Body.String(), "4096 MiB model weight memory") ||
		!strings.Contains(result.Body.String(), `/discover?purpose=Coding`) ||
		!strings.Contains(result.Body.String(), `test-model <span class="pill">Coding`) {
		t.Fatalf("unexpected discovery response %d: %s", result.Code, result.Body)
	}
	if result := req(http.MethodGet, "/discover?purpose=Translation", ""); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), "No meshes match your search") {
		t.Fatalf("unexpected empty filter response %d: %s", result.Code, result.Body)
	}
	if result := req(http.MethodGet, "/discover?q=example&purpose=Coding", ""); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), "&lt;Example mesh&gt;") ||
		!strings.Contains(result.Body.String(), "/discover?purpose=Coding&amp;q=example") {
		t.Fatalf("search did not preserve the matched listing and filters: %d", result.Code)
	}
	if result := req(http.MethodGet, "/discover?q=unmatched", ""); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), "No meshes match your search") ||
		strings.Contains(result.Body.String(), "&lt;Example mesh&gt;") {
		t.Fatalf("search rendered a nonmatching listing: %d", result.Code)
	}
	d.owner = &ownerSettings{Name: "Example mesh", Mode: "private"}
	if result := req(http.MethodPost, "/cluster/discovery", d.token); result.Code != http.StatusNotFound {
		t.Fatalf("private owner could access publication endpoint: %d", result.Code)
	}
	d.owner.Mode = "public"
	d.members = http.NotFoundHandler()
	if result := req(http.MethodGet, "/cluster/discovery", ""); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), "Publish listing") ||
		!strings.Contains(result.Body.String(), "model-purpose:test-model") {
		t.Fatalf("unexpected owner response %d: %s", result.Code, result.Body)
	}
	if result := req(http.MethodPost, "/cluster/discovery", "wrong"); result.Code != http.StatusForbidden {
		t.Fatalf("invalid form token was accepted: %d", result.Code)
	}
	if result := req(http.MethodPost, "/cluster/discovery", d.token); result.Code != http.StatusSeeOther {
		t.Fatalf("publication failed: %d, %s", result.Code, result.Body)
	}
	saved, err := cluster.ReadPublicListingSettings(d.author())
	if err != nil || !saved.Enabled || saved.RenewedAt.IsZero() || saved.ModelTags["test-model"] != "Coding" ||
		saved.InviteRequests != "paused" || saved.MinimumWorker.DiskMiB != 8192 {
		t.Fatalf("saved listing details: %+v, %v", saved, err)
	}
}

func TestLoadPublicDirectoryDeploymentSetting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, publicDirectorySettings)
	const defaultURL = "https://default.example.test"
	client, err := loadPublicDirectory(dir, defaultURL, false)
	if err != nil || client.ShareURL() != defaultURL {
		t.Fatalf("empty profile should use the shipped directory, got %v, %v", client, err)
	}
	if err := os.WriteFile(path, []byte("https://directory.example.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err = loadPublicDirectory(dir, defaultURL, false)
	if err != nil || client.ShareURL() != "https://directory.example.test" {
		t.Fatalf("saved directory should override the shipped URL, got %v, %v", client, err)
	}
	if err := os.WriteFile(path, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if client, err := loadPublicDirectory(dir, defaultURL, false); err != nil || client != nil {
		t.Fatalf("saved blank URL should disable discovery, got %v, %v", client, err)
	}
	client, err = loadPublicDirectory(dir, "", true)
	if err != nil || client != nil {
		t.Fatalf("empty flag override should disable discovery, got %v, %v", client, err)
	}
	if err := os.WriteFile(path, []byte("http://directory.example.test"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPublicDirectory(dir, "", false); err == nil {
		t.Fatal("accepted a saved non-HTTPS directory URL")
	}
	if client, err := loadPublicDirectory(dir, "https://override.example.test", true); err != nil || client == nil {
		t.Fatalf("override should take precedence over the saved URL, got %v, %v", client, err)
	}
}

func TestDiscoveryInviteSetsDirectoryForJoinedProfile(t *testing.T) {
	const directory = "https://directory.example.test/mesh"
	const seed = "/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	owner := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(owner, "Test mesh", []string{seed})
	if err != nil {
		t.Fatal(err)
	}
	ca, _, err := enrollment.CreateAuthority("test issuer")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	inviteDir := filepath.Join(owner, "enrollment")
	old, oldRaw, err := enrollmentInvite(inviteDir, owner, "https://127.0.0.1:8094", "private", ca, nil, desc, now, cluster.InviteNetwork{})
	if err != nil {
		t.Fatal(err)
	}
	updated, raw, err := enrollmentInvite(inviteDir, owner, "https://127.0.0.1:8094", "private", ca, nil, desc, now, cluster.InviteNetwork{PublicDirectoryURL: directory})
	if err != nil {
		t.Fatal(err)
	}
	// Older clients ignore the top-level extension and verify the same body.
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	delete(wire, "public_directory")
	legacy, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cluster.ParseInvite(legacy, desc.Body.ID, now); err != nil ||
		old.Body.Token != updated.Body.Token || !old.Body.Expires.Equal(updated.Body.Expires) ||
		!bytes.Equal(old.Signature, updated.Signature) {
		t.Fatalf("directory changed existing invite credentials: %v", err)
	}
	tampered := []byte(strings.Replace(string(raw), directory, "https://other.example.test", 1))
	if _, _, err := cluster.ParseInvite(tampered, desc.Body.ID, now); err == nil {
		t.Fatal("accepted a tampered directory")
	}
	request := enrollment.Request{Name: "Worker", WeightsMiB: 256, DiskMiB: 512, CPUThreads: 1}
	oldProfile := &devicePortal{dir: t.TempDir()}
	if _, err := enrollment.NewJob(oldProfile.joinState(), oldRaw, desc.Body.ID, request); err != nil {
		t.Fatal(err)
	}
	if client, inherited := oldProfile.discoveryDirectory(); client != nil || inherited {
		t.Fatal("legacy invite supplied a directory")
	}
	worker := &devicePortal{dir: t.TempDir()}
	if _, err := enrollment.NewJob(worker.joinState(), raw, desc.Body.ID, request); err != nil {
		t.Fatal(err)
	}
	if client, inherited := worker.discoveryDirectory(); client.ShareURL() != directory || !inherited {
		t.Fatalf("invite directory was not available after import: %v, %t", client, inherited)
	}
	worker.publicDirectory, err = meshregistry.NewClient("https://configured.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if client, inherited := worker.discoveryDirectory(); client != worker.publicDirectory || inherited {
		t.Fatal("invite replaced an explicitly configured directory")
	}
	if alternate := worker.inviteDiscoveryDirectory(); alternate.ShareURL() != directory {
		t.Fatal("signed invite directory must remain available as an alternate")
	}
	worker.publicDirectory = nil
	if err := os.WriteFile(filepath.Join(worker.root(), publicDirectorySettings), []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if client, inherited := worker.discoveryDirectory(); client != nil || inherited {
		t.Fatal("invite re-enabled discovery after it was explicitly disabled")
	}
}

func TestDiscoverEmptyStatesKeepInviteAction(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "fixture"}
	request := httptest.NewRequest(http.MethodGet, "/discover", nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[]"))
	}))
	defer server.Close()
	for _, state := range []struct {
		url, message, action string
	}{
		{"", "No directory connected", "Enter a directory URL"},
		{server.URL, "No public meshes listed yet", "Refresh listings"},
	} {
		if state.url != "" {
			client, err := meshregistry.NewClient(state.url)
			if err != nil {
				t.Fatal(err)
			}
			d.publicDirectory = client
		}
		result := httptest.NewRecorder()
		d.discoverMeshes(result, request)
		page := result.Body.String()
		if result.Code != http.StatusOK || !strings.Contains(page, state.message) ||
			!strings.Contains(page, state.action) || !strings.Contains(page, "Import an invite") ||
			strings.Contains(page, `role="search"`) {
			t.Fatalf("empty state %q rendered incorrectly, status %d", state.message, result.Code)
		}
	}
}
