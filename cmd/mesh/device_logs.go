package main

import (
	"encoding/json"
	"net/http"

	"ai-inference-mesh/internal/telemetry"
)

func (d *devicePortal) serveNodeLogs(w http.ResponseWriter, _ *http.Request) {
	writeNodeLogs(w, d.nodeLogs.Tail())
}

func (d *devicePortal) servePeerLogs(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	read := d.readPeerLogs
	d.mu.Unlock()
	if read == nil {
		http.Error(w, "Start the cluster owner to read peer logs", http.StatusServiceUnavailable)
		return
	}
	logs, err := read(r.Context(), r.PathValue("peer"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeNodeLogs(w, logs)
}

func writeNodeLogs(w http.ResponseWriter, logs []telemetry.NodeLogEntry) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Entries []telemetry.NodeLogEntry `json:"entries"`
	}{logs})
}
