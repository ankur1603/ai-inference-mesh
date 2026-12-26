package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/placement"
)

type fleetSnapshot struct {
	ClusterID       string                  `json:"cluster_id"`
	CatalogRevision uint64                  `json:"catalog_revision"`
	Workers         []placement.FleetWorker `json:"workers"`
	Models          []placement.FleetModel  `json:"models"`
}

func runFleetPlan(dir, path string, output io.Writer) error {
	if path == "" {
		return errors.New("provide -snapshot")
	}
	desc, err := cluster.ReadDescriptor(dir)
	if err != nil {
		return err
	}
	catalog, err := cluster.ReadCatalog(dir, desc)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return errors.New("placement snapshot exceeds 4 MiB")
	}
	var snapshot fleetSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snapshot); err != nil {
		return fmt.Errorf("read placement snapshot: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("placement snapshot must contain one JSON object")
	}
	if err := matchFleetCatalog(&snapshot, catalog); err != nil {
		return err
	}
	plan, err := placement.PlanFleet(snapshot.Workers, snapshot.Models)
	if err != nil {
		return err
	}
	report := struct {
		ClusterID       string `json:"cluster_id"`
		CatalogRevision uint64 `json:"catalog_revision"`
		placement.FleetPlan
	}{snapshot.ClusterID, snapshot.CatalogRevision, plan}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}

func matchFleetCatalog(snapshot *fleetSnapshot, catalog cluster.Catalog) error {
	if snapshot.ClusterID != catalog.Body.Cluster || snapshot.CatalogRevision != catalog.Body.Revision {
		return errors.New("placement snapshot does not match the signed catalog revision")
	}
	models := make(map[string]cluster.Model, len(catalog.Body.Models))
	for _, m := range catalog.Body.Models {
		models[m.Alias] = m
	}
	for i := range snapshot.Models {
		input := &snapshot.Models[i]
		model, ok := models[input.Alias]
		if !ok || input.Bundle != model.Bundle {
			return fmt.Errorf("placement snapshot has an unknown, duplicate, or changed model %q", input.Alias)
		}
		input.RankCount = model.Stages
		delete(models, input.Alias)
	}
	for _, model := range catalog.Body.Models {
		if _, missing := models[model.Alias]; missing {
			return fmt.Errorf("placement snapshot omits catalog model %q", model.Alias)
		}
	}
	return nil
}
