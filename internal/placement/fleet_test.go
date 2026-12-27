package placement

import "testing"

func TestFleetPrefersCachedBackupAfterRestoringServingRoutes(t *testing.T) {
	workers := []FleetWorker{{Host: "b", Spare: FleetCapacity{6, 8, 1}}}
	current := FleetRoute{Stages: []FleetStage{{Rank: 0, Host: "a"}, {Rank: 1, Host: "b"}}}
	cachedRank := FleetStage{Rank: 0, Host: "b", Additional: FleetCapacity{5, 0, 1}}
	serving := FleetModel{Alias: "alpha", RankCount: 2, Current: current,
		SoleReadyHosts: map[int]string{0: "a"},
		Candidates:     []FleetRoute{{Stages: []FleetStage{cachedRank, current.Stages[1]}}}}

	plan, err := PlanFleet(workers, []FleetModel{serving})
	if err != nil {
		t.Fatal(err)
	}
	got := plan.Models[0]
	if got.Status != "replica" || got.Backup == nil || *got.Backup != cachedRank ||
		got.Stages[0] != current.Stages[0] || plan.Remaining[0].Spare != (FleetCapacity{1, 8, 0}) {
		t.Fatalf("expected cached backup without moving the current rank: %+v", plan)
	}

	missingRank := FleetStage{Rank: 0, Host: "b", Additional: FleetCapacity{5, 4, 1}, DownloadBytes: 4}
	missing := FleetModel{Alias: "beta", RankCount: 1, Candidates: []FleetRoute{{Stages: []FleetStage{missingRank}}}}
	plan, err = PlanFleet(workers, []FleetModel{serving, missing})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Models[0].Status != "keep" || plan.Models[0].Backup != nil || plan.Models[1].Status != "prewarm" {
		t.Fatalf("expected missing route to get the only spare slot: %+v", plan)
	}
}

func TestFleetKeepsTwoServingModelsAndFavorsCachedHandoff(t *testing.T) {
	workers := []FleetWorker{{Host: "returning", Spare: FleetCapacity{6, 8, 1}}}
	current := FleetRoute{Stages: []FleetStage{{Rank: 0, Host: "old-a"}, {Rank: 1, Host: "old-b"}}, EstimatedMillis: 200}
	alpha := FleetModel{Alias: "alpha", RankCount: 2, Current: current, Candidates: []FleetRoute{
		{Stages: []FleetStage{{Rank: 0, Host: "returning", Additional: FleetCapacity{5, 0, 1}},
			{Rank: 1, Host: "old-b"}}, EstimatedMillis: 130},
	}}
	beta := FleetModel{Alias: "beta", RankCount: 2, Current: current, Candidates: []FleetRoute{
		{Stages: []FleetStage{{Rank: 0, Host: "returning", Additional: FleetCapacity{5, 6, 1}, DownloadBytes: 6},
			{Rank: 1, Host: "old-b"}}, EstimatedMillis: 90},
	}}
	plan, err := PlanFleet(workers, []FleetModel{beta, alpha})
	if err != nil {
		t.Fatal(err)
	}
	a, b := plan.Models[0], plan.Models[1]
	if a.Alias != "alpha" || a.Status != "prewarm" || !a.CurrentRouteReady ||
		a.CurrentStages[0].Host != "old-a" || a.Stages[0].Host != "returning" ||
		b.Status != "keep" || !b.CurrentRouteReady || plan.DownloadBytes != 0 {
		t.Fatalf("wrong handoff plan: %+v", plan)
	}
	if plan.Remaining[0].Spare != (FleetCapacity{1, 8, 0}) || workers[0].Spare != (FleetCapacity{6, 8, 1}) {
		t.Fatalf("wrong capacity accounting: %+v", plan.Remaining)
	}
}

func TestFleetChoosesLayoutsTogether(t *testing.T) {
	workers := []FleetWorker{{Host: "x", Spare: FleetCapacity{5, 6, 1}}, {Host: "y", Spare: FleetCapacity{5, 6, 1}}}
	route := func(host string, download int64) FleetRoute {
		return FleetRoute{Stages: []FleetStage{{Rank: 0, Host: host, Additional: FleetCapacity{5, download, 1}, DownloadBytes: download}}}
	}
	plan, err := PlanFleet(workers, []FleetModel{
		{Alias: "flexible", RankCount: 1, Candidates: []FleetRoute{route("x", 0), route("y", 6)}},
		{Alias: "restricted", RankCount: 1, Candidates: []FleetRoute{route("x", 0)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Models[0].Status != "prewarm" || plan.Models[0].Stages[0].Host != "y" ||
		plan.Models[1].Status != "prewarm" || plan.Models[1].Stages[0].Host != "x" || plan.DownloadBytes != 6 {
		t.Fatalf("planner missed the joint placement: %+v", plan)
	}
}

func TestFleetNeverSpendsTheSameSpareCapacityTwice(t *testing.T) {
	for _, test := range []struct {
		name  string
		spare FleetCapacity
	}{
		{"memory", FleetCapacity{7, 20, 8}},
		{"cache", FleetCapacity{10, 7, 8}},
		{"sessions", FleetCapacity{10, 20, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			route := FleetRoute{Stages: []FleetStage{
				{Rank: 0, Host: "returning", Additional: FleetCapacity{4, 4, 1}, DownloadBytes: 4},
			}}
			plan, err := PlanFleet([]FleetWorker{{Host: "returning", Spare: test.spare}}, []FleetModel{
				{Alias: "alpha", RankCount: 1, Candidates: []FleetRoute{route}},
				{Alias: "beta", RankCount: 1, Candidates: []FleetRoute{route}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if plan.Models[0].Status != "prewarm" || plan.Models[1].Status != "waiting" || plan.DownloadBytes != 4 {
				t.Fatalf("double-spent %s or missed a feasible route: %+v", test.name, plan)
			}
		})
	}
}

func TestFleetDoesNotCreditCapacityFromRetiringStage(t *testing.T) {
	workers := []FleetWorker{{Host: "x"}, {Host: "y"}}
	model := func(alias, incumbent, target string) FleetModel {
		return FleetModel{Alias: alias, RankCount: 1,
			Current: FleetRoute{Stages: []FleetStage{{Rank: 0, Host: incumbent}}, EstimatedMillis: 100},
			Candidates: []FleetRoute{{Stages: []FleetStage{{Rank: 0, Host: target, Additional: FleetCapacity{5, 0, 1}}},
				EstimatedMillis: 10}}}
	}
	plan, err := PlanFleet(workers, []FleetModel{model("alpha", "x", "y"), model("beta", "y", "x")})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range plan.Models {
		if m.Status != "keep" || !m.CurrentRouteReady {
			t.Fatalf("unsafe swap: %+v", plan)
		}
	}
}
