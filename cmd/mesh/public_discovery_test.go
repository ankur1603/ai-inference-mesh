package main

import (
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
	client, err := loadPublicDirectory(dir, "", false)
	if err != nil || client != nil {
		t.Fatalf("missing setting should disable discovery, got %v, %v", client, err)
	}
	if err := os.WriteFile(path, []byte("https://directory.example.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err = loadPublicDirectory(dir, "", false)
	if err != nil || client == nil {
		t.Fatalf("saved directory should configure discovery, got %v, %v", client, err)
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
