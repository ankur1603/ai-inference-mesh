// Package telemetry owns observability policy and exporters. Mesh components
// call hooks using their request context.
package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type runtimeKey struct{}

type logEntry struct {
	level   slog.Level
	message string
	attrs   []slog.Attr
}

type Runtime struct {
	log                              *slog.Logger
	tracer                           trace.Tracer
	provider                         *sdktrace.TracerProvider
	registry                         *prometheus.Registry
	latency                          *prometheus.HistogramVec
	bytes                            *prometheus.HistogramVec
	inflight                         *prometheus.GaugeVec
	requests                         *prometheus.CounterVec
	first                            prometheus.Histogram
	decode                           prometheus.Histogram
	logs                             chan logEntry
	stopLogs                         chan struct{}
	logsDone                         chan struct{}
	dropped                          prometheus.Counter
	instance                         string
	nodeInfo                         *prometheus.GaugeVec
	infra                            infrastructure
	coverageMu                       sync.Mutex
	coverageSeen                     map[[2]string]time.Time
	coverageState, coverageTimestamp *prometheus.GaugeVec
	publishedStages                  *prometheus.GaugeVec
	kvMu                             sync.Mutex
	kvLiveBytes                      int64
	kvPeakBytes                      int64
}

func newRuntime(out io.Writer) *Runtime {
	registry := prometheus.NewRegistry()
	host, _ := os.Hostname()
	instance := host + "-" + strconv.Itoa(os.Getpid())
	rt := &Runtime{
		logs: make(chan logEntry, 256), stopLogs: make(chan struct{}), logsDone: make(chan struct{}), instance: instance,
		dropped: prometheus.NewCounter(prometheus.CounterOpts{Name: "mesh_telemetry_dropped_logs_total", Help: "Logs dropped because the local queue was full."}),
		log:     slog.New(slog.NewJSONHandler(out, nil)).With("instance", instance),
		tracer:  noop.NewTracerProvider().Tracer("ai-inference-mesh"), registry: registry,
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "mesh_operation_duration_seconds", Help: "Duration of completed mesh operations.",
			Buckets: []float64{.001, .01, .05, .1, .25, .5, 1, 2, 5, 10, 30, 60},
		}, []string{"operation", "outcome"}),
		bytes: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "mesh_payload_bytes", Help: "Payload sizes by mesh operation.",
			Buckets: prometheus.ExponentialBuckets(1024, 2, 18),
		}, []string{"operation"}),
		inflight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_operations_in_flight", Help: "In-flight mesh operations.",
		}, []string{"operation"}),
		nodeInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_node_info", Help: "Identity of this mesh process.",
		}, []string{"node_name", "peer_id", "role"}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mesh_requests_total", Help: "Completed API requests by operation, response status and outcome.",
		}, []string{"operation", "status", "outcome"}),
		first: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "mesh_time_to_first_output_seconds", Help: "Time from chat ingress to first visible streamed text.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2, 5, 10, 30, 60},
		}),
		decode: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "mesh_decode_seconds_per_token", Help: "Per-request mean time between emitted decode tokens, including interruptions.",
			Buckets: []float64{.005, .01, .02, .05, .1, .25, .5, 1, 2, 5, 10},
		}),
	}
	registry.MustRegister(rt.latency, rt.bytes, rt.inflight, rt.requests, rt.first, rt.decode, rt.dropped, rt.nodeInfo)
	rt.infra = newInfrastructure(registry)
	rt.coverageSeen = make(map[[2]string]time.Time)
	rt.coverageState = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "mesh_stage_coverage_state", Help: "Latest on-demand requester check by model and rank (0 unknown, 1 unavailable, 2 cold, 3 busy, 4 ready)."}, []string{"model", "rank"})
	rt.coverageTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "mesh_stage_coverage_checked_timestamp_seconds", Help: "Unix time of the latest completed on-demand stage coverage check."}, []string{"model", "rank"})
	rt.publishedStages = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "mesh_worker_stage_published", Help: "Stages currently advertised by this worker. Does not indicate available session slots."}, []string{"model", "rank", "bundle"})
	registry.MustRegister(rt.coverageState, rt.coverageTimestamp, rt.publishedStages)
	go rt.serveLogs()
	return rt
}

func (rt *Runtime) serveLogs() {
	defer close(rt.logsDone)
	write := func(entry logEntry) {
		rt.log.LogAttrs(context.Background(), entry.level, entry.message, entry.attrs...)
	}
	for {
		select {
		case entry := <-rt.logs:
			write(entry)
		case <-rt.stopLogs:
			for {
				select {
				case entry := <-rt.logs:
					write(entry)
				default:
					return
				}
			}
		}
	}
}

func (rt *Runtime) enqueue(entry logEntry) {
	select {
	case <-rt.stopLogs:
		return
	default:
	}
	select {
	case rt.logs <- entry:
	default:
		rt.dropped.Inc()
	}
}

// Open constructs a process-local runtime. Traces are exported only when an
// OTLP endpoint is configured. A bounded batch queue decouples export from inference.
func Open(ctx context.Context, out io.Writer) (*Runtime, error) {
	rt := newRuntime(NodeLogOutput(ctx, out, "telemetry"))
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return rt, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		rt.Close()
		return nil, err
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(String("service.name", serviceName()), String("service.instance.id", rt.instance)))
	if err != nil {
		_ = exporter.Shutdown(ctx)
		rt.Close()
		return nil, err
	}
	rt.provider = sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exporter, sdktrace.WithMaxQueueSize(512), sdktrace.WithExportTimeout(3*time.Second)),
	)
	rt.tracer = rt.provider.Tracer("ai-inference-mesh")
	return rt, nil
}

func serviceName() string {
	if name := os.Getenv("OTEL_SERVICE_NAME"); name != "" {
		return name
	}
	return "ai-inference-mesh"
}

// Identify records one profile per process. Request metrics retain bounded labels.
func (rt *Runtime) Identify(name, id, role string) {
	rt.nodeInfo.WithLabelValues(name, id, role).Set(1)
}

func (rt *Runtime) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, runtimeKey{}, rt)
}

// WithRuntimeFrom carries the service's telemetry runtime into an incoming request.
func WithRuntimeFrom(ctx, service context.Context) context.Context {
	if rt := runtimeFrom(service); rt != nil {
		return rt.Context(ctx)
	}
	return ctx
}

func (rt *Runtime) Close() {
	if rt.provider != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := rt.provider.Shutdown(ctx); err != nil {
			rt.enqueue(logEntry{slog.LevelWarn, "trace exporter shutdown", nil})
		}
		cancel()
	}
	close(rt.stopLogs)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-rt.logsDone:
	case <-timer.C:
	}
}

// ListenMetrics enables an independent, loopback-only scrape endpoint.
func (rt *Runtime) ListenMetrics(address, scrapeHost string, routes *http.ServeMux) (string, func(), error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return "", nil, errors.New("-metrics-listen must use a loopback IP")
	}
	if strings.ContainsAny(scrapeHost, " :/\\") {
		return "", nil, errors.New("-metrics-host must be a hostname")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return "", nil, err
	}
	if routes == nil {
		routes = http.NewServeMux()
	}
	scrape := promhttp.HandlerFor(rt.registry, promhttp.HandlerOpts{})
	routes.Handle("GET /metrics", scrape)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "[::1]" && !net.ParseIP(host).IsLoopback() &&
			(scrapeHost == "" || !strings.EqualFold(host, scrapeHost)) {
			http.Error(w, "metrics require a loopback host", http.StatusForbidden)
			return
		}
		routes.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 7 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().String(), func() {
		_ = listener.Close()
		_ = server.Close()
	}, nil
}

// WriteMetrics exposes the same registry to an authenticated Mesh scrape.
func (rt *Runtime) WriteMetrics(w io.Writer) error {
	families, err := rt.registry.Gather()
	if err != nil {
		return err
	}
	for _, family := range families {
		if _, err := expfmt.MetricFamilyToText(w, family); err != nil {
			return err
		}
	}
	return nil
}

func runtimeFrom(ctx context.Context) *Runtime {
	rt, _ := ctx.Value(runtimeKey{}).(*Runtime)
	return rt
}
