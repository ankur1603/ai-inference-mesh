package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/placement"
)

func TestFleetPlanRequiresEverySignedCatalogModel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(dir, "Placement test", nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "bundle-manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"format":"safetensors","stage_count":2,"layer_count":12}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"alpha", "beta"} {
		if _, err := cluster.AddModel(dir, alias, manifest); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := cluster.ReadCatalog(dir, desc)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := fleetSnapshot{ClusterID: desc.Body.ID, CatalogRevision: cat.Body.Revision}
	for _, model := range cat.Body.Models {
		snapshot.Models = append(snapshot.Models, placement.FleetModel{Alias: model.Alias, Bundle: model.Bundle})
	}
	path := filepath.Join(dir, "placement.json")
	write := func(input fleetSnapshot) {
		t.Helper()
		data, err := json.Marshal(input)
		if err == nil {
			err = os.WriteFile(path, data, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("complete snapshot", func(t *testing.T) {
		write(snapshot)
		var result bytes.Buffer
		if err := runFleetPlan(dir, path, &result); err != nil {
			t.Fatal(err)
		}
		var plan placement.FleetPlan
		if err := json.Unmarshal(result.Bytes(), &plan); err != nil || len(plan.Models) != 2 {
			t.Fatalf("expected both catalog entries: %s, %v", &result, err)
		}
	})
	t.Run("missing entry", func(t *testing.T) {
		incomplete := snapshot
		incomplete.Models = incomplete.Models[:1]
		write(incomplete)
		if err := runFleetPlan(dir, path, new(bytes.Buffer)); err == nil || !strings.Contains(err.Error(), "omits catalog model") {
			t.Fatalf("accepted an incomplete catalog snapshot: %v", err)
		}
	})
	t.Run("stale revision", func(t *testing.T) {
		stale := snapshot
		stale.CatalogRevision--
		write(stale)
		if err := runFleetPlan(dir, path, new(bytes.Buffer)); err == nil || !strings.Contains(err.Error(), "revision") {
			t.Fatalf("accepted a stale revision: %v", err)
		}
	})
}
