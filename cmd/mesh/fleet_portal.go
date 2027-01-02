package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"html/template"
	"math"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/peerstage"
)

//go:embed fleet_portal.html
var fleetHTML string

var fleetTemplate = template.Must(catalogui.ParseDevicePage(template.New("placement"), fleetHTML))

func newFleetMonitor(author string, worker workerNode) *fleetMonitor {
	type cachedModel struct {
		model   cluster.Model
		checked time.Time
		stages  []assignment
	}
	// The metadata cache is scoped to the running owner. Reuse checked
	// manifests and headers across inventory polls without fetching weights.
	var cache sync.Map
	assets := func(ctx context.Context, model cluster.Model) []assignment {
		if value, ok := cache.Load(model.Alias); ok {
			cached := value.(cachedModel)
			if cached.model.SameAssignment(model) && time.Since(cached.checked) < 5*time.Minute {
				return cached.stages
			}
		}
		p := provisioner{rank: -1, disk: math.MaxInt64, weights: math.MaxInt64, cache: worker.stageCache, hybridText: true, qwenMoE: true, metadataOnly: true}
		var catalog cluster.Catalog
		catalog.Body.Models = []cluster.Model{model}
		stages, _ := p.downloadable(ctx, catalog)
		if len(stages) > 0 {
			cache.Store(model.Alias, cachedModel{model, time.Now(), stages})
		}
		return stages
	}
	lookup := freshStageLookup(worker.node)
	return &fleetMonitor{current: worker.store.Current, wake: worker.node.WakeCachedStageOn, workerSnapshots: worker.node.WorkerSnapshots,
		publishRound: func(revision uint64, next cluster.RoutePlacement) error {
			if err := cluster.WriteRoutePlacement(author, revision, next); err != nil {
				return err
			}
			worker.store.Refresh()
			return nil
		},
		retire: func(ctx context.Context, source string, handoff cluster.StageHandoff) error {
			return worker.node.RetireStage(ctx, author, worker.store.Descriptor, source, handoff)
		},
		autoWarm: os.Getenv("MESH_AUTO_REBALANCE") == "1",
		inspector: fleetInspector{
			capacity: worker.node.CapacityProviders,
			cached:   worker.node.CachedStagePeers,
			inspect: func(ctx context.Context, model cluster.Model) peerstage.Availability {
				return peerstage.Inspect(ctx, peerstage.StatusQuery{
					Model: model.Alias, Bundle: model.Bundle, Stages: model.Stages, Capability: model.Capability,
				}, lookup, worker.creds)
			},
			assets: assets,
		},
	}
}

func (m *fleetMonitor) editor(editor http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		report := m.latest.Load()
		catalog, _ := m.current()
		if report != nil && (report.Revision != catalog.Body.Revision || time.Since(report.CheckedAt) > 2*time.Minute) {
			report = nil
		}
		if r.URL.Path != "/catalog/placement" {
			var snapshot catalogui.LivePlacementSnapshot
			if report != nil {
				snapshot.Revision = report.Revision
				for alias, model := range report.Coverage {
					snapshot.Models = append(snapshot.Models, catalogui.LivePlacementModel{
						Alias: alias, Repo: model.Repo, Revision: model.Revision, State: model.State,
						Redundancy: model.Redundancy, Stages: len(model.Stages),
					})
				}
				slices.SortFunc(snapshot.Models, func(a, b catalogui.LivePlacementModel) int { return cmp.Compare(a.Alias, b.Alias) })
			}
			editor.ServeHTTP(w, r.WithContext(catalogui.WithLivePlacement(r.Context(), snapshot)))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		view := struct {
			Report     *liveFleetReport
			AutoWarm   bool
			Navigation catalogui.Navigation
		}{report, m.autoWarm, catalogui.ClusterNavigation(r.Context(), "", "Placement plan", true)}
		if r.URL.Query().Get("format") == "json" {
			w.Header().Set("Content-Type", "application/json")
			if view.Report == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "waiting for current placement inventory"})
			} else {
				_ = json.NewEncoder(w).Encode(view.Report)
			}
			return
		}
		catalogui.RenderDevicePage(w, http.StatusOK, fleetTemplate, view)
	})
}
