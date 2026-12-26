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
		`href="/catalog/status">Cluster status</a>`,
		`href="http://127.0.0.1:8087/catalog/status">Cluster status</a>`,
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
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Create cluster") {
		t.Fatalf("dashboard without a cluster returned %d, expected the cluster picker", response.Code)
	}
	portal.pages.cluster = "Joined cluster"
	portal.pages.handler = http.NotFoundHandler()
	response = getDashboard()
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/catalog/status" {
		t.Fatalf("dashboard returned %d with location %q", response.Code, response.Header().Get("Location"))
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
