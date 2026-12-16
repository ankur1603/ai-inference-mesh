package telemetry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceAndRequestIDReachWorker(t *testing.T) {
	var logs bytes.Buffer
	requester := newRuntime(&logs)
	worker := newRuntime(io.Discard)
	defer worker.Close()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer provider.Shutdown(context.Background())
	requester.tracer = provider.Tracer("requester")
	worker.tracer = provider.Tracer("worker")

	handler := HTTP("api.chat", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		parent := trace.SpanContextFromContext(ctx)
		metadata := Peer(ctx)
		if metadata == nil || metadata.RequestID != w.Header().Get("X-Request-ID") || !validID(metadata.RequestID) {
			t.Fatalf("invalid outgoing metadata: %+v", metadata)
		}
		remote := Receive(worker.Context(context.Background()), metadata)
		remote, finish := Start(remote, "worker.session")
		if trace.SpanContextFromContext(remote).TraceID() != parent.TraceID() || requestID(remote) != requestID(ctx) {
			t.Fatal("worker lost request correlation")
		}
		finish(nil)
		if _, err := w.Write([]byte("first response")); err != nil {
			t.Fatal(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatal(err)
		}
		FirstOutput(ctx)
		FirstOutput(ctx)
		FailRequest(ctx, errors.New("private prompt data"))
	})
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(requester.Context(context.Background())))
	requester.Close()
	if !response.Flushed || response.Code != http.StatusOK {
		t.Fatalf("stream behavior changed: status %d flushed %v", response.Code, response.Flushed)
	}
	if strings.Contains(logs.String(), "private prompt data") || strings.Count(logs.String(), "first_output") != 1 ||
		!strings.Contains(logs.String(), "\"outcome\":\"error\"") {
		t.Fatalf("unexpected telemetry logs: %s", logs.String())
	}
	spans := exporter.GetSpans()
	if len(spans) != 2 || spans[0].Parent.SpanID() != spans[1].SpanContext.SpanID() {
		t.Fatalf("unexpected trace: %+v", spans)
	}
}
