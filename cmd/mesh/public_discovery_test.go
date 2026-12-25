package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	item, err := cluster.SignPublicListing(d.author(), time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/listings":
			_ = json.NewEncoder(w).Encode([]cluster.PublicListing{item})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/listings/"+desc.Body.ID:
			http.NotFound(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/listings/"+desc.Body.ID:
			var listing cluster.PublicListing
			if json.NewDecoder(r.Body).Decode(&listing) != nil || listing.Verify(time.Now()) != nil || listing.Body.Withdrawn {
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
			form = url.Values{"token": {token}, "action": {"publish"}}
		}
		request := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, request)
		return w
	}
	result := req(http.MethodGet, "/discover", "")
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "&lt;Example mesh&gt;") ||
		!strings.Contains(result.Body.String(), "Import an invite") {
		t.Fatalf("unexpected discovery response %d: %s", result.Code, result.Body)
	}
	d.owner = &ownerSettings{Name: "Example mesh", Mode: "private"}
	if result := req(http.MethodPost, "/cluster/discovery", d.token); result.Code != http.StatusNotFound {
		t.Fatalf("private owner could access publication endpoint: %d", result.Code)
	}
	d.owner.Mode = "public"
	if result := req(http.MethodGet, "/cluster/discovery", ""); result.Code != http.StatusOK ||
		!strings.Contains(result.Body.String(), "Publish listing") {
		t.Fatalf("unexpected owner response %d: %s", result.Code, result.Body)
	}
	if result := req(http.MethodPost, "/cluster/discovery", "wrong"); result.Code != http.StatusForbidden {
		t.Fatalf("invalid form token was accepted: %d", result.Code)
	}
	if result := req(http.MethodPost, "/cluster/discovery", d.token); result.Code != http.StatusSeeOther {
		t.Fatalf("publication failed: %d, %s", result.Code, result.Body)
	}
}
