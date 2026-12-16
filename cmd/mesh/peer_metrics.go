package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"ai-inference-mesh/internal/enrollment"
)

type peerMetricsTarget struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// mountPeerMetrics serves Prometheus HTTP discovery and per-peer scrapes on the
// existing loopback metrics listener. The requester never supplies a dial address.
func mountPeerMetrics(mux *http.ServeMux, owner string, entries func() []enrollment.Entry, read func(context.Context, string) ([]byte, error)) {
	var mu sync.RWMutex
	var members map[string]struct{}
	scrapes := make(chan struct{}, 32)
	mux.HandleFunc("GET /mesh/targets", func(w http.ResponseWriter, r *http.Request) {
		targets := []peerMetricsTarget{}
		approved := make(map[string]struct{})
		for _, entry := range entries() {
			if entry.Status.State != enrollment.Approved {
				continue
			}
			id := entry.PeerID()
			if id == "" || id == owner {
				continue
			}
			if _, listed := approved[id]; listed {
				continue
			}
			approved[id] = struct{}{}
			targets = append(targets, peerMetricsTarget{Targets: []string{r.Host}, Labels: map[string]string{
				"__metrics_path__": "/mesh/peers/" + id + "/metrics",
				"node":             entry.Request.Name + " (" + id[len(id)-8:] + ")",
				"instance":         id,
				"role":             "worker",
			}})
		}
		mu.Lock()
		members = approved
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("GET /mesh/peers/{peer}/metrics", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("peer")
		mu.RLock()
		_, enrolled := members[id]
		mu.RUnlock()
		if !enrolled {
			http.NotFound(w, r)
			return
		}
		select {
		case scrapes <- struct{}{}:
			defer func() { <-scrapes }()
		default:
			http.Error(w, "too many concurrent peer scrapes", http.StatusServiceUnavailable)
			return
		}
		data, err := read(r.Context(), id)
		if err != nil {
			http.Error(w, "worker metrics unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(data)
	})
}
