package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/enrollment"
)

func TestHomeAccessUsesEachRunningClustersURLs(t *testing.T) {
	view := meshHomeView{
		Cluster: "LAN cluster", State: "Connected", Status: true,
		Tools: clusterToolLinks{API: "http://localhost:8086/v1", Logs: "/debug/logs"},
		Managed: managedClusterList{Rows: []managedClusterRow{
			{Name: "Observed cluster", Online: true, Status: "Online", URL: "/cluster?state=observed", Tools: clusterToolLinks{
				API: "http://127.0.0.1:8087/v1", Coverage: "http://127.0.0.1:8087/catalog/status", Grafana: "http://127.0.0.1:3000/d/mlx-mesh/mlx-mesh",
			}},
			{Name: "Stopped cluster", Status: "Stopped", URL: "/cluster?state=stopped", Tools: clusterToolLinks{API: "http://127.0.0.1:8088/v1"}},
		}},
	}
	response := httptest.NewRecorder()
	renderMeshHome(response, view)
	body := response.Body.String()
	for _, expected := range []string{
		`href="http://localhost:8086/v1/models"`, `href="/debug/logs"`,
		`href="/catalog/status">Mesh status</a>`,
		`href="http://127.0.0.1:8087/catalog/status">Mesh status</a>`,
		`href="http://127.0.0.1:8087/v1/models"`, `href="http://127.0.0.1:3000/d/mlx-mesh/mlx-mesh"`,
		"POST http://127.0.0.1:8087/v1/chat/completions", "Stopped cluster",
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("home page missing %q", expected)
		}
	}
	if strings.Contains(body, "127.0.0.1:8088") || strings.Count(body, "Open Grafana") != 1 {
		t.Error("home page should show links only for the cluster that currently provides them")
	}
}

func TestMenuDashboardOpensStatusOnlyForConnectedCluster(t *testing.T) {
	portal := &devicePortal{dir: t.TempDir()}
	getDashboard := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		portal.serveClusterList(response, httptest.NewRequest(http.MethodGet, "/?dashboard=1", nil))
		return response
	}
	response := getDashboard()
	if response.Code != http.StatusOK {
		t.Fatalf("dashboard without a cluster returned %d", response.Code)
	}
	for _, label := range []string{"Set up Mesh", "Create a mesh", ">Create mesh</a>", "Join with an invite", ">Join a mesh</a>"} {
		if !strings.Contains(response.Body.String(), label) {
			t.Errorf("first dashboard missing %q", label)
		}
	}
	portal.pages.cluster = "Joined cluster"
	portal.pages.handler = http.NotFoundHandler()
	response = getDashboard()
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/catalog/status" {
		t.Fatalf("dashboard returned %d with location %q", response.Code, response.Header().Get("Location"))
	}
}

func TestPortalPagesShareNavigationForTheCurrentRole(t *testing.T) {
	portal := &devicePortal{dir: t.TempDir(), admin: localAdmin{disabled: true}}
	handler := portal.routes(nil, nil)
	for _, role := range []struct {
		name      string
		connected bool
	}{
		{name: "setup"},
		{name: "requester", connected: true},
		{name: "owner", connected: true},
	} {
		t.Run(role.name, func(t *testing.T) {
			if role.connected {
				portal.pages.cluster = "Test cluster"
				portal.pages.handler = http.NotFoundHandler()
			}
			if role.name == "owner" {
				portal.owner = &ownerSettings{Name: "Test cluster"}
				portal.members = http.NotFoundHandler()
			}
			var header string
			for _, path := range []string{"/", "/create", "/discover", "/terms"} {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil))
				body := response.Body.String()
				_, start, found := strings.Cut(body, `<nav class="app-nav" aria-label="Main navigation">`)
				links, _, closed := strings.Cut(start, "</nav>")
				if !found || !closed {
					t.Fatalf("%s returned %d without a navigation menu", path, response.Code)
				}
				links = strings.ReplaceAll(links, ` aria-current="page"`, "")
				if path == "/" {
					if got := strings.TrimSpace(links); got != `<a href="/terms">Terms and usage</a>` {
						t.Fatalf("the cluster picker should only show Terms and usage in the menu: %s", links)
					}
					continue
				}
				if header != "" && links != header {
					t.Fatalf("%s changed the menu for %s: %s", path, role.name, links)
				}
				header = links
			}
			if hasStatus := strings.Contains(header, `href="/catalog/status"`); hasStatus != role.connected {
				t.Fatalf("unexpected status link for %s: %s", role.name, header)
			}
			if strings.Contains(header, ">Models</a>") || strings.Contains(header, ">Chat &amp; API</a>") {
				t.Fatalf("duplicate menu entry for %s: %s", role.name, header)
			}
		})
	}
}

func TestPeerMetricsAdvertisesApprovedWorkers(t *testing.T) {
	ca, key, err := enrollment.CreateAuthority("test issuer")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := enrollment.NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _, err := authority.OwnerCredentials("worker", "127.0.0.1", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	approved := enrollment.Entry{Request: enrollment.Request{Name: "worker"}, Status: enrollment.Status{State: enrollment.Approved, Certificate: cert}}
	pending := enrollment.Entry{Request: enrollment.Request{Name: "pending"}, Status: enrollment.Status{State: enrollment.Pending}}
	mux := http.NewServeMux()
	reads := 0
	mountPeerMetrics(mux, "owner", func() []enrollment.Entry {
		return []enrollment.Entry{pending, approved, approved}
	}, func(_ context.Context, id string) ([]byte, error) {
		reads++
		if id != approved.PeerID() {
			t.Fatalf("scrape sent to %q", id)
		}
		return []byte("mesh_test 1\n"), nil
	})
	get := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://host.docker.internal:9091"+path, nil))
		return recorder
	}
	var targets []peerMetricsTarget
	if response := get("/mesh/targets"); json.Unmarshal(response.Body.Bytes(), &targets) != nil || len(targets) != 1 {
		t.Fatalf("unexpected peer discovery: %s", response.Body)
	}
	if response := get(targets[0].Labels["__metrics_path__"]); response.Code != http.StatusOK || response.Body.String() != "mesh_test 1\n" {
		t.Fatalf("scrape response %d: %s", response.Code, response.Body)
	}
	if response := get("/mesh/peers/unknown/metrics"); response.Code != http.StatusNotFound || reads != 1 {
		t.Fatalf("unexpected unknown peer response %d, reads %d", response.Code, reads)
	}
}

func TestDisconnectedClusterDetailsExplainEnrollment(t *testing.T) {
	response := httptest.NewRecorder()
	renderMeshHome(response, meshHomeView{
		Cluster: "Renewal Stage", Details: true, Join: true,
		State:            "Credentials expired",
		EnrollmentDetail: "Keep Mesh open. This device can recover through its gateway when the owner is online.",
	})
	body := response.Body.String()
	for _, want := range []string{"Renewal Stage", "Credentials expired", "Connection to the mesh",
		"This device can recover through its gateway", `class="button" href="/enroll">Check join status</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("cluster details missing %q", want)
		}
	}
	if strings.Count(body, `href="/enroll"`) != 1 {
		t.Fatal("disconnected cluster details should have one enrollment action")
	}
}

func TestJoinedMeshEnrollmentActionIsVisible(t *testing.T) {
	for _, tc := range []struct {
		name string
		view meshHomeView
		want string
	}{
		{"connected list", meshHomeView{Cluster: "Work", Join: true, Status: true},
			`class="button secondary" href="/enroll">View enrollment</a>`},
		{"connected details", meshHomeView{Cluster: "Work", Details: true, Join: true, Status: true},
			`class="button secondary" href="/enroll">View enrollment</a>`},
		{"pending list", meshHomeView{Cluster: "Work", Join: true, State: "Connecting"},
			`class="button" href="/enroll">Check join status</a>`},
		{"pending details without explanation", meshHomeView{Cluster: "Work", Details: true, Join: true},
			`class="button" href="/enroll">Check join status</a>`},
		{"owner details", meshHomeView{Cluster: "Work", Details: true, Status: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			renderMeshHome(response, tc.view)
			body := response.Body.String()
			if tc.want == "" {
				if strings.Contains(body, `href="/enroll"`) {
					t.Fatal("owner details should not show a join action")
				}
				return
			}
			if !strings.Contains(body, tc.want) || strings.Count(body, `href="/enroll"`) != 1 {
				t.Fatalf("expected one visible enrollment action %q", tc.want)
			}
		})
	}
}
