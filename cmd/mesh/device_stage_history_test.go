package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

func TestStageHistoryExplainsAdmissionAndUnavailableWorker(t *testing.T) {
	ctx, logs, stop := telemetry.CaptureNodeLogs(t.Context())
	defer stop()
	id := discovery.Stage{Model: "qwen", Bundle: strings.Repeat("a", 64), Rank: 1}
	stageFailure(ctx, id, "worker_stopped", &placement.CapacityError{Required: 2444 << 20, Available: 2114 << 20})
	stageDecision(ctx, discovery.Stage{Model: id.Model, Bundle: id.Bundle, Rank: 0}, telemetry.StageDecision{Action: "ready"})
	d := &devicePortal{nodeLogs: logs, stageHistory: &stageHistorySource{
		lookup: func(got discovery.Stage) ([]stageHistoryWorker, bool) {
			return []stageHistoryWorker{{Name: "Mac", Local: true}, {ID: "other", Name: "Windows"}}, got == id
		},
		read: func(context.Context, string) ([]telemetry.NodeLogEntry, error) {
			return nil, errors.New("internal transport detail")
		},
	}}
	query := "/debug/stage-history?model=qwen&bundle=" + id.Bundle + "&rank=1"
	for _, test := range []struct {
		suffix string
		want   []string
	}{
		{"", []string{"insufficient memory", "Needs 2444.0 MiB, 2114.0 MiB available", "Worker diagnostics unavailable"}},
		{"&format=json", []string{"insufficient_memory", "required_bytes", "available_bytes", "Worker diagnostics unavailable"}},
	} {
		w := httptest.NewRecorder()
		d.serveStageHistory(w, httptest.NewRequest(http.MethodGet, query+test.suffix, nil))
		body := w.Body.String()
		for _, part := range test.want {
			if w.Code != 200 || !strings.Contains(body, part) {
				t.Errorf("response %d missing %q: %s", w.Code, part, body)
			}
		}
		if strings.Contains(body, "internal transport detail") || strings.Contains(body, `"rank":0`) {
			t.Fatalf("unrelated details in response: %s", body)
		}
	}
	w := httptest.NewRecorder()
	d.serveStageHistory(w, httptest.NewRequest(http.MethodGet, strings.Replace(query, "rank=1", "rank=0", 1), nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown stage returned %d", w.Code)
	}
}

func TestStageProgressReturnsLatestPerWorkerAndRank(t *testing.T) {
	ctx, logs, stop := telemetry.CaptureNodeLogs(t.Context())
	defer stop()
	id := discovery.Stage{Model: "test", Bundle: strings.Repeat("c", 64)}
	stageDecision(ctx, id, telemetry.StageDecision{Action: "preparing"})
	stageDecision(ctx, id, telemetry.StageDecision{Action: "downloading", TransferBytes: 25, ExpectedBytes: 100})
	other := id
	other.Rank = 1
	stageDecision(ctx, other, telemetry.StageDecision{Action: "ready"})
	other.Bundle = "old"
	stageDecision(ctx, other, telemetry.StageDecision{Action: "failed"})
	d := devicePortal{nodeLogs: logs, stageHistory: &stageHistorySource{lookup: func(s discovery.Stage) ([]stageHistoryWorker, bool) {
		return []stageHistoryWorker{{Name: "Mac", Local: true}}, s == id
	}}}
	w := httptest.NewRecorder()
	d.serveStageHistory(w, httptest.NewRequest("GET", "/debug/stage-history?model=test&bundle="+id.Bundle+"&rank=0&format=progress", nil))
	b := w.Body.String()
	if w.Code != 200 || !strings.Contains(b, `"expected_bytes":100`) || !strings.Contains(b, `"transfer_bytes":25`) || !strings.Contains(b, `"ready"`) || strings.Contains(b, "preparing") || strings.Contains(b, "failed") {
		t.Fatal(b)
	}
}
