package catalogui

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/telemetry"
)

func TestStatusCheckPublishesCoverageMetrics(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	rt, err := telemetry.Open(context.Background(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	status := NewStaticStatus("test", peerstage.PeerIdentity{}, func(context.Context) peerstage.Availability {
		return peerstage.Availability{
			Model: "qwen3.6-27b-4bit",
			Stages: []peerstage.StageAvailability{
				{Rank: 0, State: "Ready"},
				{Rank: 1, State: "No providers found"},
			},
		}
	})
	request := httptest.NewRequest(http.MethodGet, "/catalog/status?format=json", nil)
	response := httptest.NewRecorder()
	status.ServeHTTP(response, request.WithContext(rt.Context(request.Context())))
	if response.Code != http.StatusOK {
		t.Fatalf("status request returned %d", response.Code)
	}
	var metrics bytes.Buffer
	if err := rt.WriteMetrics(&metrics); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []string{
		`mesh_stage_coverage_state{model="qwen3.6-27b-4bit",rank="0"} 4`,
		`mesh_stage_coverage_state{model="qwen3.6-27b-4bit",rank="1"} 1`,
		`mesh_stage_coverage_checked_timestamp_seconds{model="qwen3.6-27b-4bit",rank="0"} `,
		`mesh_stage_coverage_checked_timestamp_seconds{model="qwen3.6-27b-4bit",rank="1"} `,
	} {
		if !strings.Contains(metrics.String(), sample) {
			t.Errorf("missing stage check metric %s", sample)
		}
	}
}
