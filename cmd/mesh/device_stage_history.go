package main

import (
	"bytes"
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/telemetry"
)

type stageHistorySource struct {
	lookup func(discovery.Stage) ([]stageHistoryWorker, bool)
	read   func(context.Context, string) ([]telemetry.NodeLogEntry, error)
}

type stageHistoryWorker struct {
	ID, Name string
	Local    bool
}

type stageHistoryRow struct {
	Worker  string                   `json:"worker"`
	State   string                   `json:"state"`
	Entries []telemetry.NodeLogEntry `json:"entries"`
	Timing  []stagePhaseTiming       `json:"timing,omitempty"`
}

type stagePhaseTiming struct {
	Time             time.Time `json:"time"`
	Event            string    `json:"msg"`
	Model            string    `json:"model"`
	Bundle           string    `json:"bundle"`
	Rank             int       `json:"rank"`
	Phase            string    `json:"phase"`
	ExecutionMS      int64     `json:"execution_ms"`
	DownstreamWaitMS int64     `json:"downstream_wait_ms"`
	ActivationBytes  int64     `json:"activation_bytes"`
}

func (d *devicePortal) serveStageHistory(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	source := d.stageHistory
	d.mu.Unlock()
	if source == nil {
		http.Error(w, "Start the cluster owner to view stage history.", http.StatusServiceUnavailable)
		return
	}
	rank, err := strconv.Atoi(r.URL.Query().Get("rank"))
	stage := discovery.Stage{Model: r.URL.Query().Get("model"), Bundle: r.URL.Query().Get("bundle"), Rank: rank}
	if err != nil || stage.Rank < 0 {
		http.Error(w, "Invalid stage rank.", http.StatusBadRequest)
		return
	}
	workers, ok := source.lookup(stage)
	if !ok {
		http.NotFound(w, r)
		return
	}
	progress := r.URL.Query().Get("format") == "progress"
	const maxRemoteWorkers = 24
	truncated := len(workers) > maxRemoteWorkers+1
	workers = workers[:min(len(workers), maxRemoteWorkers+1)]
	rows := make([]stageHistoryRow, len(workers))
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var group errgroup.Group
	group.SetLimit(8)
	for i, worker := range workers {
		group.Go(func() error {
			row := stageHistoryRow{Worker: worker.Name, State: "No recent stage decisions", Entries: []telemetry.NodeLogEntry{}}
			var entries []telemetry.NodeLogEntry
			if worker.Local {
				entries = d.nodeLogs.Tail()
			} else {
				var err error
				if entries, err = source.read(ctx, worker.ID); err != nil {
					row.State = "Worker diagnostics unavailable"
					rows[i] = row
					return nil
				}
			}
			for _, entry := range entries {
				if item := entry.Stage; item != nil && item.Model == stage.Model && item.Bundle == stage.Bundle && (progress || item.Rank == stage.Rank) {
					row.Entries = append(row.Entries, entry)
				}
			}
			slices.Reverse(row.Entries)
			if !progress {
				const recentTimingRows = 8
				for i := len(entries) - 1; i >= 0 && len(row.Timing) < recentTimingRows; i-- {
					entry := entries[i]
					if entry.Source != "telemetry" || !strings.Contains(entry.Message, `"worker.phase"`) {
						continue
					}
					var timing stagePhaseTiming
					if json.Unmarshal([]byte(entry.Message), &timing) == nil && timing.Event == "worker.phase" &&
						timing.Model == stage.Model && timing.Bundle == stage.Bundle && timing.Rank == stage.Rank &&
						(timing.Phase == "prefill" || timing.Phase == "decode") {
						timing.Time = entry.Time
						row.Timing = append(row.Timing, timing)
					}
				}
			}
			if progress {
				// One authenticated diagnostics read per worker covers all ranks of this bundle.
				seen := map[int]bool{}
				latest := row.Entries[:0]
				for _, e := range row.Entries {
					if !seen[e.Stage.Rank] {
						seen[e.Stage.Rank] = true
						latest = append(latest, telemetry.NodeLogEntry{Time: e.Time, Stage: e.Stage})
					}
				}
				row.Entries = latest
			}
			if len(row.Entries) != 0 {
				row.State = "Recent decisions"
			}
			rows[i] = row
			return nil
		})
	}
	_ = group.Wait()
	view := struct {
		Stage     discovery.Stage   `json:"stage"`
		Workers   []stageHistoryRow `json:"workers"`
		Truncated bool              `json:"truncated"`
	}{stage, rows, truncated}
	w.Header().Set("Cache-Control", "no-store")
	if progress || r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view)
		return
	}
	var body bytes.Buffer
	if err := stageHistoryPage.Execute(&body, view); err != nil {
		http.Error(w, "Could not render stage history.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	_, _ = body.WriteTo(w)
}

var stageHistoryPage = template.Must(template.New("stage history").Funcs(template.FuncMap{
	"decisionText": func(value string) string { return strings.ReplaceAll(value, "_", " ") },
	"toMiB":        func(value int64) float64 { return float64(value) / (1 << 20) },
	"seconds":      func(ms int64) float64 { return float64(ms) / 1000 },
}).Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Stage history</title><link rel="stylesheet" href="/catalog/app.css"></head>
<body><main id="main">
<p><a href="/catalog/status">Back to Cluster status</a></p>
<h1>{{.Stage.Model}} · Stage {{.Stage.Rank}}</h1>
<p>Recent inference timing and placement decisions for the current bundle, newest first per device.</p>
{{if .Truncated}}<p>The first 24 enrolled workers are shown.</p>{{end}}
{{range .Workers}}
<section class="section-gap">
<h2>{{.Worker}}</h2>
<h3>Inference timing</h3>
{{if .Timing}}
<p class="hint">Wait for next stage includes sending activations and waiting for its acknowledgement. It can include work on downstream stages.</p>
<div class="table-scroll" tabindex="0" role="region" aria-label="Stage inference timing">
<table class="member-device-table">
<thead><tr><th scope="col">Time</th><th scope="col">Phase</th><th scope="col">Compute</th><th scope="col">Wait for next stage</th><th scope="col">Data sent</th></tr></thead>
<tbody>{{range .Timing}}<tr>
<td><time datetime="{{.Time.Format "2006-01-02T15:04:05Z07:00"}}">{{.Time.UTC.Format "15:04:05 UTC"}}</time></td>
<td>{{if eq .Phase "prefill"}}Prompt processing{{else}}Token generation{{end}}</td>
<td>{{if .ExecutionMS}}{{printf "%.2f s" (seconds .ExecutionMS)}}{{else}}—{{end}}</td>
<td>{{if .ActivationBytes}}{{printf "%.2f s" (seconds .DownstreamWaitMS)}}{{else}}—{{end}}</td>
<td>{{if .ActivationBytes}}{{printf "%.2f MiB" (toMiB .ActivationBytes)}}{{else}}—{{end}}</td>
</tr>{{end}}</tbody></table>
</div>
{{else}}<p class="muted">No recent inference timing for this stage.</p>{{end}}
<h3>Placement history</h3><p>{{.State}}</p>
{{if .Entries}}<ul>
{{range .Entries}}<li><time>{{.Time.Format "15:04:05 UTC"}}</time>
· {{decisionText .Stage.Action}}{{if .Stage.Reason}} · {{decisionText .Stage.Reason}}{{end}}
{{if .Stage.RequiredBytes}} · Needs {{printf "%.1f" (toMiB .Stage.RequiredBytes)}} MiB, {{printf "%.1f" (toMiB .Stage.AvailableBytes)}} MiB available{{end}}
{{if .Stage.TransferBytes}} · {{printf "%.1f" (toMiB .Stage.TransferBytes)}} MiB transferred{{end}}
{{if .Stage.ReusedBytes}} · {{printf "%.1f" (toMiB .Stage.ReusedBytes)}} MiB reused after verification{{end}}
</li>{{end}}
</ul>{{end}}
</section>
{{end}}
</main></body></html>`))
