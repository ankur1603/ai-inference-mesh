package telemetry

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestStageCoverageUpdatesAndExpires(t *testing.T) {
	rt := newRuntime(io.Discard)
	defer rt.Close()
	ctx := rt.Context(context.Background())
	ObserveCoverage(ctx, "coding", []StageCoverage{{Rank: 0, State: "Ready"}})
	ObserveCoverage(ctx, "coding", []StageCoverage{{Rank: 0, State: "No providers found"}})
	rt.coverageSeen[[2]string{"coding", "0"}] = time.Now().Add(-6 * time.Minute)
	ObserveCoverage(ctx, "other", []StageCoverage{{Rank: 1, State: "Busy"}})
	var output bytes.Buffer
	if err := rt.WriteMetrics(&output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), `model="coding"`) || !strings.Contains(output.String(), `mesh_stage_coverage_state{model="other",rank="1"} 3`) {
		t.Fatal("coverage metrics did not remove the expired observation or report the busy rank")
	}
}
