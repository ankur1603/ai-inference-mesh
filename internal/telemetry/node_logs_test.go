package telemetry

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestNodeLogTailBoundsOutputAndRedactsSecrets(t *testing.T) {
	logs := &NodeLogs{}
	output := io.Writer(&nodeLogWriter{logs: logs, source: "test"})
	for i := range nodeLogLimit + 1 {
		fmt.Fprintf(output, "line %d\n", i)
	}
	fmt.Fprint(output, "GET https://models.example/file?signature=secret bearer ")
	fmt.Fprintln(output, "token-value")
	entries := logs.Tail()
	if len(entries) != nodeLogLimit || entries[0].Message != "line 2" {
		t.Fatalf("unexpected log tail: %d entries starting with %q", len(entries), entries[0].Message)
	}
	got := entries[len(entries)-1].Message
	if strings.Contains(got, "secret") || strings.Contains(got, "token-value") || !strings.Contains(got, "[redacted]") {
		t.Fatalf("unredacted log line: %q", got)
	}
}
