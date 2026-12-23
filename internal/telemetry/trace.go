package telemetry

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"ai-inference-mesh/internal/inference"
)

type Attr = attribute.KeyValue

func String(key, value string) Attr  { return attribute.String(key, value) }
func Int(key string, value int) Attr { return attribute.Int(key, value) }

type requestIDKey struct{}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// PeerContext is the observability metadata allowed on an authenticated mesh frame.
type PeerContext struct {
	RequestID   string `json:"request_id,omitempty"`
	Traceparent string `json:"traceparent,omitempty"`
	Tracestate  string `json:"tracestate,omitempty"`
}

func Peer(ctx context.Context) *PeerContext {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	id := requestID(ctx)
	if id == "" && carrier.Get("traceparent") == "" {
		return nil
	}
	return &PeerContext{id, carrier.Get("traceparent"), carrier.Get("tracestate")}
}

func Receive(ctx context.Context, metadata *PeerContext) context.Context {
	if metadata == nil {
		return ctx
	}
	if validID(metadata.RequestID) {
		ctx = context.WithValue(ctx, requestIDKey{}, metadata.RequestID)
	}
	if len(metadata.Traceparent) <= 128 && len(metadata.Tracestate) <= 512 {
		ctx = propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
			"traceparent": metadata.Traceparent, "tracestate": metadata.Tracestate,
		})
	}
	return ctx
}

func validID(id string) bool {
	if len(id) != 26 {
		return false
	}
	for _, char := range id {
		if (char < 'A' || char > 'Z') && (char < '2' || char > '7') {
			return false
		}
	}
	return true
}

func outcome(err error) string {
	var overflow *inference.ContextLengthError
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, inference.ErrBusy):
		return "busy"
	case errors.Is(err, inference.ErrWarming):
		return "warming"
	case errors.Is(err, inference.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, inference.ErrInvalidAudio):
		return "invalid_audio"
	case errors.As(err, &overflow):
		return "context_length_exceeded"
	case errors.Is(err, inference.ErrContextCapacity):
		return "insufficient_context_capacity"
	default:
		return "error"
	}
}

type Finish func(error, ...Attr)

// Start measures one lifecycle operation. Errors are categorized instead of
// recording error messages, which may include application data.
func Start(ctx context.Context, operation string, fields ...Attr) (context.Context, Finish) {
	rt := runtimeFrom(ctx)
	if rt == nil {
		return ctx, func(error, ...Attr) {}
	}
	ctx, span := rt.tracer.Start(ctx, operation, trace.WithAttributes(fields...))
	if id := requestID(ctx); id != "" {
		span.SetAttributes(String("request.id", id))
	}
	started := time.Now()
	inflight := rt.inflight.WithLabelValues(operation)
	inflight.Inc()
	return ctx, func(err error, detail ...Attr) {
		state := outcome(err)
		elapsed := time.Since(started)
		inflight.Dec()
		rt.latency.WithLabelValues(operation, state).Observe(elapsed.Seconds())
		span.SetAttributes(String("outcome", state))
		span.SetAttributes(detail...)
		if err != nil {
			span.SetStatus(codes.Error, state)
		}
		span.End()
		level := slog.LevelInfo
		if err != nil && state != "canceled" {
			level = slog.LevelWarn
		}
		writeLog(ctx, rt, level, operation, slices.Concat(fields, detail), slog.String("outcome", state), slog.Int64("duration_ms", elapsed.Milliseconds()))
	}
}

func Event(ctx context.Context, operation string, fields ...Attr) {
	if rt := runtimeFrom(ctx); rt != nil {
		trace.SpanFromContext(ctx).AddEvent(operation, trace.WithAttributes(fields...))
		writeLog(ctx, rt, slog.LevelInfo, operation, fields)
	}
}

func Set(ctx context.Context, fields ...Attr) {
	trace.SpanFromContext(ctx).SetAttributes(fields...)
}

func Payload(ctx context.Context, operation string, size int) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.bytes.WithLabelValues(operation).Observe(float64(size))
	}
}

func writeLog(ctx context.Context, rt *Runtime, level slog.Level, operation string, fields []Attr, attrs ...slog.Attr) {
	if id := requestID(ctx); id != "" {
		attrs = append(attrs, slog.String("request_id", id))
	}
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		attrs = append(attrs, slog.String("trace_id", span.TraceID().String()), slog.String("span_id", span.SpanID().String()))
	}
	for _, field := range fields {
		attrs = append(attrs, slog.Any(string(field.Key), field.Value.AsInterface()))
	}
	rt.enqueue(logEntry{level, operation, attrs})
}

func newRequestID(ctx context.Context) (context.Context, string) {
	id := rand.Text()
	return context.WithValue(ctx, requestIDKey{}, id), id
}
