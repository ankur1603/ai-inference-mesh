package telemetry

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type requestKey struct{}

type requestStats struct {
	started time.Time
	first   bool
	failed  error
	model   string
}

func HTTP(operation string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := Receive(r.Context(), &PeerContext{
			Traceparent: r.Header.Get("traceparent"), Tracestate: r.Header.Get("tracestate"),
		})
		ctx, id := newRequestID(ctx)
		w.Header().Set("X-Request-ID", id)
		rt := runtimeFrom(ctx)
		if rt == nil {
			next(w, r.WithContext(ctx))
			return
		}
		stats := &requestStats{started: time.Now()}
		ctx = context.WithValue(ctx, requestKey{}, stats)
		ctx, finish := Start(ctx, operation)
		if span := trace.SpanContextFromContext(ctx); span.IsValid() {
			w.Header().Set("X-Trace-ID", span.TraceID().String())
		}
		response := &statusWriter{ResponseWriter: w}
		defer func() {
			status := response.status
			if status == 0 {
				status = http.StatusOK
			}
			err := stats.failed
			if err == nil {
				err = ctx.Err()
			}
			if err == nil && status >= 400 {
				err = errors.New("HTTP request failed")
			}
			rt.requests.WithLabelValues(operation, strconv.Itoa(status), outcome(err)).Inc()
			finish(err, Int("http_status", status), String("model", stats.model))
		}()
		next(response, r.WithContext(ctx))
	}
}

func SetModel(ctx context.Context, model string) {
	if stats, ok := ctx.Value(requestKey{}).(*requestStats); ok {
		stats.model = model
		Set(ctx, String("model", model))
	}
}

func FailRequest(ctx context.Context, err error) {
	if stats, ok := ctx.Value(requestKey{}).(*requestStats); ok {
		stats.failed = err
	}
}

func FirstOutput(ctx context.Context) {
	if stats, ok := ctx.Value(requestKey{}).(*requestStats); ok && !stats.first {
		stats.first = true
		elapsed := time.Since(stats.started)
		runtimeFrom(ctx).first.Observe(elapsed.Seconds())
		Event(ctx, "first_output", Int("elapsed_ms", int(elapsed.Milliseconds())))
	}
}

func DecodeAverage(ctx context.Context, first, last time.Time, tokens int) {
	if rt := runtimeFrom(ctx); rt != nil && tokens > 1 && last.After(first) {
		seconds := last.Sub(first).Seconds()
		intervals := float64(tokens - 1)
		rt.decode.Observe(seconds / intervals)
		Event(ctx, "decode.summary", Int("output_tokens", tokens),
			attribute.Float64("elapsed_seconds", seconds), attribute.Float64("tokens_per_second", intervals/seconds))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

// RecoveryGap measures the pause from the last output before a route broke to the first resumed output.
func RecoveryGap(ctx context.Context, gap time.Duration) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.latency.WithLabelValues("route.recovery_gap", "ok").Observe(gap.Seconds())
		Event(ctx, "route.resumed", Int("gap_ms", int(gap.Milliseconds())))
	}
}
