package main

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/placement"
)

func TestOrderedPlacementCompletesFirstRouteBeforeProvisioningSecond(t *testing.T) {
	now := time.Now()
	first := cluster.Model{Alias: "z-first", Bundle: strings.Repeat("a", 64), Stages: 2, HubRepo: "owner/model"}
	second := cluster.Model{Alias: "a-second", Bundle: strings.Repeat("b", 64), Stages: 2, HubRepo: "owner/model"}
	var catalog cluster.Catalog
	catalog.Body.Models = []cluster.Model{first, second}
	catalog.Body.RoutePlacement = &cluster.RoutePlacement{}

	one := placement.FleetCapacity{MemoryBytes: 20, CacheBytes: 30, Sessions: 1}
	stage := func(rank int, host string) placement.FleetStage {
		return placement.FleetStage{Rank: rank, Host: host, Additional: one, DownloadBytes: 10}
	}
	candidate := placement.FleetRoute{Stages: []placement.FleetStage{stage(0, "mac1"), stage(1, "mac2")}}
	ids := map[fleetTarget]string{}
	for _, m := range catalog.Body.Models {
		for i, host := range []string{"mac1", "mac2"} {
			ids[fleetTarget{discovery.Stage{Model: m.Alias, Bundle: m.Bundle, Rank: i}, host}] = host
		}
	}
	report := liveFleetReport{
		workers: []placement.FleetWorker{{Host: "mac1", Spare: one}, {Host: "mac2", Spare: one}},
		models: []placement.FleetModel{
			{Alias: second.Alias, RankCount: 2, Candidates: []placement.FleetRoute{candidate}},
			{Alias: first.Alias, RankCount: 2},
		},
		targets: ids,
	}
	if next, changed := nextOrderedRound(catalog, report, now); changed {
		t.Fatalf("later model bypassed the earliest approval: %+v", next)
	}
	report.models[1].Candidates = []placement.FleetRoute{candidate}
	next, changed := nextOrderedRound(catalog, report, now)
	if !changed || next.Model != first.Alias || next.Replica ||
		!slices.Equal(next.Targets, []cluster.RouteTarget{{Rank: 0, Peer: "mac1"}, {Rank: 1, Peer: "mac2"}}) {
		t.Fatalf("first route was not authorized as one round: %+v", next)
	}
	catalog.Body.RoutePlacement = &next
	if _, changed := nextOrderedRound(catalog, report, now.Add(time.Minute)); changed {
		t.Fatal("an in-flight route was reassigned before its lease expired")
	}
	report.Plan.Models = []placement.FleetRecommendation{{Alias: first.Alias, CurrentRouteReady: true}}
	next, changed = nextOrderedRound(catalog, report, now)
	if !changed || next.Model != second.Alias || next.Replica || len(next.Targets) != 2 {
		t.Fatalf("did not advance to the second route: %+v", next)
	}
	catalog.Body.RoutePlacement = &next
	report.Plan.Models = append(report.Plan.Models, placement.FleetRecommendation{Alias: second.Alias, CurrentRouteReady: true})
	report.serving = make(map[discovery.Stage]map[string]bool)
	for key, peer := range report.targets {
		report.serving[key.stage] = map[string]bool{peer: true}
	}
	report.workers = append(report.workers, placement.FleetWorker{Host: "mac3", Spare: one})
	report.models[1].Candidates = []placement.FleetRoute{{Stages: []placement.FleetStage{
		stage(0, "mac3"), {Rank: 1, Host: "mac2"},
	}}}
	report.targets[fleetTarget{discovery.Stage{Model: first.Alias, Bundle: first.Bundle, Rank: 0}, "mac3"}] = "mac3"
	next, changed = nextOrderedRound(catalog, report, now)
	if !changed || !next.Replica || len(next.Targets) != 1 || next.Targets[0].Peer != "mac3" {
		t.Fatalf("surplus did not go to a replica: %+v", next)
	}
}

func TestFleetInventoryReservesACompleteRouteAsWorkersJoin(t *testing.T) {
	earlier := cluster.Model{Alias: "z-first", Bundle: strings.Repeat("1", 64), Stages: 2, ArtifactURL: "https://example.com/first"}
	later := cluster.Model{Alias: "a-later", Bundle: strings.Repeat("2", 64), Stages: 2, ArtifactURL: "https://example.com/later"}
	var cat cluster.Catalog
	cat.Body.Revision = 7
	cat.Body.Models = []cluster.Model{earlier, later}
	cat.Body.RoutePlacement = &cluster.RoutePlacement{}
	spare := placement.FleetCapacity{MemoryBytes: 2 << 30, CacheBytes: 2 << 30, Sessions: 1}
	offers := []discovery.CapacityProvider{{Peer: "first-mac", Offer: placement.Offer{Host: "host1", Fleet: &spare, Weights: spare.MemoryBytes, RouteFirstPlacement: true}}}
	inspector := fleetInspector{
		capacity: func(context.Context) []discovery.CapacityProvider { return offers },
		cached:   func(context.Context, discovery.Stage) []string { return nil },
		inspect: func(context.Context, cluster.Model) peerstage.Availability {
			return peerstage.Availability{State: "Missing coverage"}
		},
		assets: func(_ context.Context, model cluster.Model) []assignment {
			shard := artifact.File{Name: "model.safetensors", Size: 128 << 20}
			index := artifact.Index{Stages: [][]artifact.File{{shard}, {shard}}}
			return []assignment{{index: index, rank: 0, model: model}, {index: index, rank: 1, model: model}}
		},
	}
	var rounds []cluster.RoutePlacement
	monitor := fleetMonitor{publishRound: func(revision uint64, round cluster.RoutePlacement) error {
		if revision != cat.Body.Revision {
			t.Fatalf("wrong catalog revision %d", revision)
		}
		rounds = append(rounds, round)
		return nil
	}}
	collect := func() liveFleetReport {
		r, err := inspector.collect(t.Context(), cat)
		if err != nil {
			t.Fatal(err)
		}
		monitor.placeOrdered(t.Context(), cat, r)
		return r
	}
	report := collect()
	if len(rounds) != 0 || report.RouteState[earlier.Alias] != "Waiting for capacity" ||
		report.RouteState[later.Alias] != "Waiting for earlier model" {
		t.Fatalf("one worker should not start downloads: %+v %+v", rounds, report.RouteState)
	}

	offers = append(offers, discovery.CapacityProvider{Peer: "second-mac", Offer: placement.Offer{Host: "host2", Fleet: &spare, Weights: spare.MemoryBytes, RouteFirstPlacement: true}})
	collect()
	if len(rounds) != 1 || rounds[0].Model != earlier.Alias ||
		!slices.Equal(rounds[0].Targets, []cluster.RouteTarget{{Rank: 0, Peer: "first-mac"}, {Rank: 1, Peer: "second-mac"}}) {
		t.Fatalf("joining workers did not get the same complete route: %+v", rounds)
	}
	cat.Body.RoutePlacement = &rounds[0]
	report = collect()
	if len(rounds) != 1 || report.RouteState[earlier.Alias] != "Preparing first route" {
		t.Fatalf("active preparation was replaced: %+v %+v", rounds, report.RouteState)
	}
	monitor.current = func() (cluster.Catalog, bool) { return cat, true }
	monitor.latest.Store(&report)
	page := httptest.NewRecorder()
	monitor.editor(nil).ServeHTTP(page, httptest.NewRequest("GET", "/catalog/placement", nil))
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, "Stage 0 reserved") ||
		!strings.Contains(body, "Preparing first route") || !strings.Contains(body, "Waiting for earlier model") {
		t.Fatalf("placement page omitted route order and targets: %d %s", page.Code, body)
	}
}

func TestOrderedPlacementCancelsRoundAfterAssignedWorkerDisappears(t *testing.T) {
	model := cluster.Model{Alias: "first", Bundle: strings.Repeat("a", 64), Stages: 2, HubRepo: "owner/model"}
	var cat cluster.Catalog
	cat.Body.Revision = 8
	cat.Body.Models = []cluster.Model{model}
	cat.Body.RoutePlacement = &cluster.RoutePlacement{Model: model.Alias, Bundle: model.Bundle,
		ExpiresAt: placementExpiry(time.Now(), 12<<30),
		Targets:   []cluster.RouteTarget{{Rank: 0, Peer: "returning"}, {Rank: 1, Peer: "online"}},
	}
	var rounds []cluster.RoutePlacement
	returning := false
	monitor := fleetMonitor{publishRound: func(_ uint64, next cluster.RoutePlacement) error {
		rounds = append(rounds, next)
		return nil
	}, workerSnapshots: func(_ context.Context, _ []string) map[string]discovery.WorkerSnapshot {
		return map[string]discovery.WorkerSnapshot{
			"returning": {Reachable: returning, Offer: &placement.WorkerOffer{}},
			"online":    {Reachable: true, Offer: &placement.WorkerOffer{}},
		}
	}}
	monitor.placeOrdered(t.Context(), cat, liveFleetReport{})
	returning = true
	monitor.placeOrdered(t.Context(), cat, liveFleetReport{})
	returning = false
	monitor.placeOrdered(t.Context(), cat, liveFleetReport{})
	if len(rounds) != 0 {
		t.Fatal("released the route on one failed probe")
	}
	monitor.placeOrdered(t.Context(), cat, liveFleetReport{})
	if len(rounds) != 1 || len(rounds[0].Targets) != 0 {
		t.Fatalf("failed to release an unreachable worker's round: %+v", rounds)
	}
	if lease := time.Until(time.Unix(cat.Body.RoutePlacement.ExpiresAt, 0)); lease < 48*time.Hour {
		t.Fatalf("large download received a short deadline: %s", lease)
	}
}
