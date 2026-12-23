package telemetry

import (
	"context"
	"fmt"
	"testing"
)

func TestStageDecisionHistorySurvivesGeneralLogChurn(t *testing.T) {
	logs := &NodeLogs{}
	ctx := context.WithValue(t.Context(), nodeLogKey{}, logs)
	item := StageDecision{Model: "qwen", Bundle: "bundle", Rank: 1, Action: "skipped", Reason: "weight_budget"}
	RecordStageDecision(ctx, item)
	RecordStageDecision(ctx, item)
	writer := &nodeLogWriter{logs: logs, source: "mesh"}
	for i := 0; i < 2*nodeLogLimit; i++ {
		fmt.Fprintln(writer, "unrelated diagnostics")
	}
	var decisions int
	for _, entry := range logs.Tail() {
		if entry.Stage != nil {
			decisions++
			if *entry.Stage != item {
				t.Fatalf("wrong event: %+v", entry.Stage)
			}
			entry.Stage.Model = "mutated"
		}
	}
	if decisions != 1 || *logs.Tail()[0].Stage != item {
		t.Fatal("history lost its independent record")
	}
}

func TestCountStageTransfer(t *testing.T) {
	var first int64
	ctx, count := CountStageTransfer(t.Context(), func(bytes, expected, reused int64) {
		first = bytes
		if expected != 22 || reused != 9 {
			t.Fatalf("expected=%d reused=%d", expected, reused)
		}
	})
	ArtifactStart(ctx, 20)
	ArtifactExpected(ctx, 22)
	ArtifactResume(ctx, 9)
	ArtifactProgress(ctx, 7)
	ArtifactProgress(ctx, 13)
	if got := count(); got != 20 || first != 7 {
		t.Fatalf("transfer bytes = %d, want 20", got)
	}
}
