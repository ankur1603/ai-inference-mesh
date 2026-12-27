package main

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
)

func TestFleetLiveWarmsOnlyTheCachedModelAndWaitsForReadyReplacement(t *testing.T) {
	var cat cluster.Catalog
	cat.Body.Revision = 9
	for _, alias := range []string{"alpha", "beta"} {
		cat.Body.Models = append(cat.Body.Models, cluster.Model{Alias: alias, Bundle: strings.Repeat("a", 64), Stages: 2})
	}
	// The returning worker is already serving rank 1. It has room for one
	// additional rank, and reports a cache hit only for model alpha.
	spare := placement.FleetCapacity{MemoryBytes: 2 << 30, CacheBytes: 2 << 30, Sessions: 1}
	var replacementState string
	incumbentState := "Busy"
	inspector := fleetInspector{
		capacity: func(context.Context) []discovery.CapacityProvider {
			return []discovery.CapacityProvider{
				{Peer: "incumbent", Offer: placement.Offer{Host: "host-a"}},
				{Peer: "returning", Offer: placement.Offer{Host: "host-b", Fleet: &spare, Weights: 2 << 30}},
			}
		},
		cached: func(_ context.Context, stage discovery.Stage) []string {
			if stage.Model == "alpha" && stage.Rank == 0 {
				return []string{"returning"}
			}
			return nil
		},
		inspect: func(_ context.Context, model cluster.Model) peerstage.Availability {
			first := []peerstage.PeerAvailability{{State: incumbentState, Identity: &peerstage.PeerIdentity{ID: "incumbent"}}}
			if model.Alias == "alpha" && replacementState != "" {
				first = append(first, peerstage.PeerAvailability{State: replacementState, Identity: &peerstage.PeerIdentity{ID: "returning"}})
			}
			return peerstage.Availability{State: "Ready", Stages: []peerstage.StageAvailability{
				{Rank: 0, Peers: first},
				{Rank: 1, Peers: []peerstage.PeerAvailability{{State: "Ready", Identity: &peerstage.PeerIdentity{ID: "returning"}}}},
			}}
		},
		assets: func(_ context.Context, model cluster.Model) []assignment {
			shard := artifact.File{Name: "model.safetensors", Size: 256 << 20}
			index := artifact.Index{Stages: [][]artifact.File{{shard}, {shard}}}
			return []assignment{{index: index, rank: 0, model: model}, {index: index, rank: 1, model: model}}
		},
	}
	report, err := inspector.collect(t.Context(), cat)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Plan.Models) != 2 || report.Plan.Models[0].Status != "prewarm" ||
		report.Plan.Models[1].Status != "keep" || report.Plan.DownloadBytes != 0 {
		t.Fatalf("unexpected two-model placement: %+v", report.Plan)
	}
	for _, m := range report.Plan.Models {
		if !m.CurrentRouteReady {
			t.Fatalf("model %s lost its current route", m.Alias)
		}
	}
	warmed, retired := 0, 0
	monitor := fleetMonitor{
		current: func() (cluster.Catalog, bool) { return cat, true },
		wake: func(_ context.Context, stage discovery.Stage, target string) bool {
			if stage.Model != "alpha" || stage.Rank != 0 || target != "returning" {
				t.Fatalf("warmed the wrong stage: %v on %s", stage, target)
			}
			warmed++
			return true
		},
		retire: func(_ context.Context, source string, cmd cluster.StageHandoff) error {
			if source != "incumbent" || cmd.Model != "alpha" || cmd.Rank != 0 ||
				cmd.Replacement != "returning" || cmd.Revision != cat.Body.Revision {
				t.Fatalf("retired the wrong stage: %+v at %s", cmd, source)
			}
			retired++
			return nil
		},
	}
	pending, sent := monitor.warm(t.Context(), cat, report)
	if !sent || len(pending) != 1 || warmed != 1 {
		t.Fatalf("wrong warm-ups: %d, pending %+v", warmed, pending)
	}

	for _, phase := range []string{"", "Busy", "Ready"} {
		replacementState = phase
		report, err = inspector.collect(t.Context(), cat)
		if err != nil {
			t.Fatal(err)
		}
		pending = monitor.finishHandoffs(t.Context(), report, pending)
		if phase != "Ready" && (len(pending) != 1 || retired != 0) {
			t.Fatalf("retired a stage before its specific replacement was ready, phase %q", phase)
		}
		if phase == "Ready" && (len(pending) != 0 || retired != 1) {
			t.Fatal("did not retire the old rank after the replacement was ready")
		}
	}

	incumbentState, replacementState = "Ready", ""
	report, err = inspector.collect(t.Context(), cat)
	if err != nil {
		t.Fatal(err)
	}
	got := report.Plan.Models[0]
	if got.Status != "replica" || got.Backup == nil || got.Backup.Rank != 0 ||
		got.Backup.Host != "host-b" || got.Stages[0].Host != "host-a" {
		t.Fatalf("expected a backup recommendation for the ready route: %+v", got)
	}
	if pending, sent := monitor.warm(t.Context(), cat, report); sent || len(pending) != 0 || warmed != 1 || retired != 1 {
		t.Fatal("an advisory backup triggered an automatic handoff")
	}
}

func TestFleetPortalUsesCurrentRecommendations(t *testing.T) {
	var cat cluster.Catalog
	cat.Body.Revision = 3
	monitor := fleetMonitor{current: func() (cluster.Catalog, bool) { return cat, true }}
	monitor.latest.Store(&liveFleetReport{Revision: 2, CheckedAt: time.Now()})
	handler := monitor.editor(nil)
	req := httptest.NewRequest("GET", "/catalog/placement?format=json", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != 503 || !strings.Contains(response.Body.String(), "waiting") {
		t.Fatalf("stale portal response: %d %s", response.Code, response.Body)
	}
	monitor.latest.Store(&liveFleetReport{
		Revision: 3, CheckedAt: time.Now(), Names: map[string]string{"host-a": "Owner", "host-b": "Worker"},
		Coverage: map[string]liveModelPlacement{"alpha": {
			State: "Ready", Redundancy: "Ready with backup",
			Stages: []liveStagePlacement{{Rank: 0, State: "Ready", Layers: []int{0, 7}, ReadyHosts: []string{"Owner", "Replica"}}},
		}},
		Plan: placement.FleetPlan{Models: []placement.FleetRecommendation{{
			Alias: "alpha", Status: "prewarm", CurrentRouteReady: true,
			CurrentStages: []placement.FleetStage{{Rank: 0, Host: "host-a"}},
			Stages:        []placement.FleetStage{{Rank: 0, Host: "host-b"}},
		}, {
			Alias: "beta", Status: "replica", CurrentRouteReady: true,
			Backup: &placement.FleetStage{Rank: 1, Host: "host-b"},
		}}},
	})
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	body, _ := io.ReadAll(response.Result().Body)
	if response.Code != 200 || !strings.Contains(string(body), `"catalog_revision":3`) {
		t.Fatalf("current portal response: %d %s", response.Code, body)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("GET", "/catalog/placement", nil))
	page := response.Body.String()
	if response.Code != 200 || !strings.Contains(page, "Stage 0 · layers 0–7") ||
		!strings.Contains(page, "2 ready hosts") || !strings.Contains(page, "Owner, Replica") ||
		!strings.Contains(page, "Stage 0 · Worker") || !strings.Contains(page, "Warm cached backup") ||
		!strings.Contains(page, "Backup for stage 1 · Worker") {
		t.Fatalf("placement page does not show both assignments: %d %s", response.Code, page)
	}
}

func TestLivePlacementCountsDistinctReadyHosts(t *testing.T) {
	ready := func(id, host, name string) peerstage.PeerAvailability {
		return peerstage.PeerAvailability{State: "Ready", Identity: &peerstage.PeerIdentity{ID: id, Host: host, Name: name}}
	}
	observed := livePlacementCoverage(cluster.Model{}, peerstage.Availability{State: "Ready", Stages: []peerstage.StageAvailability{{
		Rank: 0, State: "Ready",
		Peers: []peerstage.PeerAvailability{
			ready("process-a1", "host-a", "Ash"), ready("process-a2", "host-a", "Ash"),
			ready("process-b", "host-b", "Owner"), ready("unknown", "", "Unknown host"),
			{State: "Busy", Identity: &peerstage.PeerIdentity{ID: "process-c", Host: "host-c"}},
		},
	}}})
	stage := observed.Stages[0]
	if strings.Join(stage.ReadyHosts, ",") != "Ash,Owner" || stage.ReadyUnknownHosts != 1 {
		t.Fatalf("unexpected ready host coverage: %+v", stage)
	}
}

func TestFleetStageChoicesRequireQwenMoECapability(t *testing.T) {
	asset := assignment{
		model: cluster.Model{Alias: "coder", Bundle: strings.Repeat("a", 64), Stages: 2},
		hub: &artifact.HubPlan{QwenMoE: true, KVBytesPerLayer: 1 << 20,
			Stages: []artifact.HubStage{{Start: 0, End: 1, Weights: 64 << 20}}},
	}
	spare := placement.FleetCapacity{MemoryBytes: 1 << 30, CacheBytes: 1 << 30, Sessions: 1}
	offers := []discovery.CapacityProvider{
		{Peer: "old", Offer: placement.Offer{Host: "old-mac", Fleet: &spare, Weights: 1 << 30}},
		{Peer: "new", Offer: placement.Offer{Host: "new-mac", Fleet: &spare, Weights: 1 << 30, QwenMoE: true}},
	}
	got, targets := fleetStageChoices(asset, offers, []string{"old", "new"}, "", nil)
	if len(got) != 1 || got[0].Host != "new-mac" || targets["new-mac"] != "new" || targets["old-mac"] != "" {
		t.Fatalf("planned a MoE stage on the wrong worker: %+v, targets %v", got, targets)
	}
}
func TestFleetSoleReadyHostsCountsPhysicalHosts(t *testing.T) {
	peer := func(id, state string) peerstage.PeerAvailability {
		return peerstage.PeerAvailability{State: state, Identity: &peerstage.PeerIdentity{ID: id}}
	}
	hosts := map[string]string{"first": "a", "second": "a", "other": "b"}
	coverage := peerstage.Availability{State: "Ready", Stages: []peerstage.StageAvailability{
		{Rank: 0, Peers: []peerstage.PeerAvailability{peer("first", "Ready"), peer("second", "Ready")}},
		{Rank: 1, Peers: []peerstage.PeerAvailability{peer("first", "Ready"), peer("other", "Ready")}},
		{Rank: 2, Peers: []peerstage.PeerAvailability{peer("first", "Ready"), peer("other", "Busy")}},
		{Rank: 3, Peers: []peerstage.PeerAvailability{peer("first", "Ready"), peer("unknown", "Ready")}},
	}}
	got := fleetSoleReadyHosts(coverage, hosts)
	if len(got) != 1 || got[0] != "a" {
		t.Fatalf("expected only rank 0 to have one confirmed serving host, got %v", got)
	}
}
