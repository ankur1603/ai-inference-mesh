package main

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
)

type publicJoinFixtureImporter struct{ http.Handler }

func (publicJoinFixtureImporter) ImportPublicInvite([]byte, cluster.PublicJoinRequest) error {
	panic("an unapproved directory request must not create enrollment")
}

func TestPublicJoinPortalConfirmsResourcesAndKeepsPendingRequest(t *testing.T) {
	author := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(author, "Public test mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	listing, err := cluster.SignPublicListing(author, time.Now(), false, cluster.PublicListingDetails{
		InviteRequests: "accepting", MinimumWorker: cluster.PublicWorkerRequirements{Runtime: "mlx", WeightsMiB: 512},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := desc.Body.ID
	submissions := make(chan cluster.PublicJoinRequest, 2)
	requestIDs := make(chan string, 2)
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/listings":
			_ = json.NewEncoder(w).Encode([]cluster.PublicListing{listing})
		case "GET /v1/listings/" + id:
			_ = json.NewEncoder(w).Encode(listing)
		case "GET /v1/joins/" + id:
			_ = json.NewEncoder(w).Encode(true)
		case "POST /v1/joins/" + id:
			var request cluster.PublicJoinRequest
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Verify(time.Now()) != nil {
				t.Error("sent an invalid public request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			submissions <- request
			requestIDs <- request.ID
			w.WriteHeader(http.StatusNoContent)
		default:
			select {
			case requestID := <-requestIDs:
				requestIDs <- requestID
				if r.Method == http.MethodGet && r.URL.Path == "/v1/joins/"+id+"/"+requestID {
					_ = json.NewEncoder(w).Encode(cluster.PublicJoinReply{})
					return
				}
			default:
			}
			http.NotFound(w, r)
		}
	}))
	defer directory.Close()
	dir := t.TempDir()
	client, err := loadPublicDirectory(dir, directory.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	d := &devicePortal{dir: dir, token: "test-token", publicDirectory: client, canJoinPublic: true,
		admin: localAdmin{disabled: true}, runtimeOptions: catalogui.RuntimeOptions{{Name: "mlx", Label: "MLX"}}}
	router := d.routes(publicJoinFixtureImporter{http.NotFoundHandler()}, nil)
	call := func(method, path string, values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "http://127.0.0.1:8086"+path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		router.ServeHTTP(w, req)
		return w
	}

	page := call(http.MethodGet, "/discover", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), joinPageURL(id)) ||
		!strings.Contains(page.Body.String(), ">Check how to join</a>") {
		t.Fatal("discover page omitted the join route")
	}
	path := joinPageURL(id)
	page = call(http.MethodGet, path, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Join mesh</button>") ||
		!strings.Contains(page.Body.String(), `value="`+html.EscapeString(publicJoinDeviceName())+`"`) {
		t.Fatal("join page omitted the resource confirmation form")
	}
	form := url.Values{"token": {d.token}, "name": {"Test worker"}, "runtime": {"mlx"}, "weights": {"128"}, "disk": {"1024"}, "threads": {"1"}}
	invalid := call(http.MethodPost, path, form)
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), `value="Test worker"`) {
		t.Fatalf("resource validation did not preserve the edited name (status %d)", invalid.Code)
	}
	form.Set("weights", "512")
	if code := call(http.MethodPost, path, form).Code; code != http.StatusSeeOther {
		t.Fatalf("valid join form status %d", code)
	}
	select {
	case saved := <-submissions:
		if saved.Name != "Test worker" || saved.Resources.WeightsMiB != 512 || saved.Resources.Runtime != "mlx" {
			t.Fatal("submitted resources differ from confirmed resources")
		}
	default:
		t.Fatal("no request reached the directory")
	}
	page = call(http.MethodGet, "/discover/join", nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Waiting for Mesh to set up your access") {
		t.Fatal("pending request did not resume from saved state")
	}
	if _, err := os.Stat(filepath.Join(d.joinState(), "enrollment.json")); !os.IsNotExist(err) {
		t.Fatalf("created enrollment before receiving the signed invite: %v", err)
	}
}
