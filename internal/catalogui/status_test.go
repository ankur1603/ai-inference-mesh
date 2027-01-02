package catalogui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/peerstage"
)

func TestConnectivitySeparatesReachabilityFromReadiness(t *testing.T) {
	status := NewStaticStatus("Two Macs", peerstage.PeerIdentity{Name: "Owner Mac", ID: "owner-peer"}, func(context.Context) peerstage.Availability {
		return peerstage.Availability{Model: "coding", State: "Missing coverage", Stages: []peerstage.StageAvailability{
			{Rank: 0, State: "Busy", Peers: []peerstage.PeerAvailability{
				{State: "Busy", Identity: &peerstage.PeerIdentity{Name: "Owner Mac"}},
				{State: "Unreachable", Address: "10.77.0.11:41000"},
			}},
			{Rank: 1, State: "No providers found"},
		}}
	})
	pages := Pages(nil, status, AccessConfig{Grafana: "http://127.0.0.1:3000"})
	response := httptest.NewRecorder()
	pages.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/catalog/status", nil))
	if response.Code != http.StatusOK {
		t.Fatal(response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, want := range []string{"Node connectivity", "Stage probes from Owner Mac", "Reachable · busy", "Unreachable", "0 ready · 1 busy · 1 unreachable", "2 checked",
		"No worker reported", "Not ready", "#stage-coding-1", "var-requester=owner-peer", "var-model=coding"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, forbidden := range []string{"Open chat →", "Try a prompt", "Connect OpenCode", "Manage catalog", "/debug/stage-history"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("unexpected %q", forbidden)
		}
	}
}

func TestStageMapGroupsLargeProviderLists(t *testing.T) {
	const total = 1000
	peers := make([]peerstage.PeerAvailability, total)
	for i := range peers {
		peers[i] = peerstage.PeerAvailability{State: "Ready", Identity: &peerstage.PeerIdentity{Name: fmt.Sprintf("worker-%d", i)}}
	}
	status := NewStaticStatus("Sample Mesh", peerstage.PeerIdentity{Name: "Requester"}, func(context.Context) peerstage.Availability {
		return peerstage.Availability{Model: "coding", State: "Ready", Stages: []peerstage.StageAvailability{{Rank: 0, State: "Ready", Peers: peers}}}
	})
	response := httptest.NewRecorder()
	status.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/catalog/status", nil))
	graph, _, _ := strings.Cut(response.Body.String(), "</figure>")
	if response.Code != http.StatusOK || strings.Count(graph, "data-stage-link") != 1 ||
		!strings.Contains(graph, "1000 ready") || strings.Contains(graph, "worker-") {
		t.Fatal("overview should contain one stage link and summarize its providers")
	}
}

func TestReadyModelHasFirstInferenceActions(t *testing.T) {
	status := NewStaticStatus("Sample Mesh", peerstage.PeerIdentity{Name: "Requester"}, func(context.Context) peerstage.Availability {
		return peerstage.Availability{Model: "coding", State: "Ready", Stages: []peerstage.StageAvailability{{Rank: 0, State: "Ready"}}}
	})
	for _, test := range []struct {
		path string
		want []string
	}{
		{"/catalog/status", []string{"Try a prompt", "Connect OpenCode", "model=coding#connect-opencode"}},
		{"/catalog/status?view=chat&model=coding", []string{"Use a sample prompt", "Connect OpenCode 1.x", "data-opencode-config", `value="coding" selected`}},
	} {
		response := httptest.NewRecorder()
		status.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s returned %d", test.path, response.Code)
		}
		for _, want := range test.want {
			if !strings.Contains(response.Body.String(), want) {
				t.Errorf("%s missing %q", test.path, want)
			}
		}
	}
}

func TestReplicaCountUsesDistinctServingDevices(t *testing.T) {
	peer := func(host, state string) peerstage.PeerAvailability {
		return peerstage.PeerAvailability{State: state, Identity: &peerstage.PeerIdentity{Host: host}}
	}
	peers := []peerstage.PeerAvailability{
		peer("owner", "Ready"), peer("owner", "Ready"),
		peer("worker", "Busy"), peer("another", "Unreachable"),
		peer("", "Ready"), {State: "Ready"},
	}
	if got := extraStageCopies(peers); got != 1 {
		t.Fatalf("counted %d extra copies, want one", got)
	}
}
