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
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestDecodeSummaryAndPeerPaths(t *testing.T) {
	var logs bytes.Buffer
	rt := newRuntime(&logs)
	service := rt.Context(context.Background())
	ctx, id := newRequestID(WithRuntimeFrom(context.Background(), service))
	first := time.Unix(1, 0)
	DecodeAverage(ctx, first, first, 1)
	DecodeAverage(ctx, first, first.Add(500*time.Millisecond), 5)
	PeerStream(ctx, "activation", "direct")
	PeerStream(ctx, "status", "relay")

	scrape := httptest.NewRecorder()
	promhttp.HandlerFor(rt.registry, promhttp.HandlerOpts{}).ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, sample := range []string{
		"mesh_decode_seconds_per_token_sum 0.125\n",
		"mesh_decode_seconds_per_token_count 1\n",
		`mesh_peer_streams_total{path="direct",purpose="activation"} 1`,
		`mesh_peer_streams_total{path="relay",purpose="activation"} 0`,
		`mesh_peer_streams_total{path="relay",purpose="status"} 1`,
	} {
		if !strings.Contains(scrape.Body.String(), sample) {
			t.Errorf("missing metric sample %q", sample)
		}
	}
	rt.Close()
	if strings.Count(logs.String(), `"msg":"decode.summary"`) != 1 ||
		!strings.Contains(logs.String(), `"tokens_per_second":8`) ||
		!strings.Contains(logs.String(), `"request_id":"`+id+`"`) {
		t.Fatalf("unexpected decode telemetry: %s", logs.String())
	}
}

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
