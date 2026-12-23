package telemetry

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type infrastructure struct {
	hostUsage, hostAvailable *prometheus.GaugeVec
	kvLive, kvPeak           prometheus.Gauge
	rtt, packetLoss          *prometheus.HistogramVec
	connections, packets     *prometheus.CounterVec
	peerStreams              *prometheus.CounterVec
	poolReuse                *prometheus.CounterVec
	placement                *prometheus.GaugeVec
	artifactProgress         *prometheus.GaugeVec
	artifactDownloaded       prometheus.Counter
	artifactEvents           *prometheus.CounterVec
	cacheDisk                *prometheus.GaugeVec
}

func newInfrastructure(registry *prometheus.Registry) infrastructure {
	m := infrastructure{
		hostUsage: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_host_utilization_ratio", Help: "Sampled utilization across the host, from zero to one.",
		}, []string{"resource"}),
		hostAvailable: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_host_sample_available", Help: "Whether the daemon has a valid utilization sample for this resource.",
		}, []string{"resource"}),
		kvLive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mesh_worker_kv_allocated_bytes", Help: "Allocated K/V array bytes across active staged sessions on this worker.",
		}),
		kvPeak: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mesh_worker_kv_peak_allocated_bytes", Help: "Peak observed allocated K/V array bytes since the daemon started.",
		}),
		rtt: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "mesh_quic_rtt_seconds", Help: "Last smoothed RTT reported by a completed outbound QUIC connection.",
			Buckets: []float64{.0005, .001, .002, .005, .01, .025, .05, .1, .25, .5, 1, 2},
		}, []string{"purpose"}),
		packetLoss: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "mesh_quic_packet_loss_ratio", Help: "Last reported lost-to-sent packet ratio on a completed outbound connection.",
			Buckets: []float64{0, .001, .005, .01, .025, .05, .1, .25, .5, 1},
		}, []string{"purpose"}),
		connections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mesh_quic_connections_total", Help: "Outbound QUIC connection attempts by result.",
		}, []string{"purpose", "outcome"}),
		peerStreams: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mesh_peer_streams_total", Help: "Authenticated outbound libp2p streams by purpose and transport path.",
		}, []string{"purpose", "path"}),
		poolReuse: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mesh_quic_pool_reuses_total", Help: "Acquisitions that reused an authenticated peer connection.",
		}, []string{"purpose"}),
		packets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mesh_quic_packets_total", Help: "Final outbound QUIC connection packet observations by state.",
		}, []string{"purpose", "state"}),
		placement: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_placement_state", Help: "Current automatic stage provisioning state of the daemon.",
		}, []string{"state"}),
		artifactProgress: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_placement_artifact_bytes", Help: "Transferred and expected artifact bytes in the current placement.",
		}, []string{"kind"}),
		artifactEvents: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "mesh_artifact_events_total", Help: "Hub range failures, retries and whole shard fallbacks."}, []string{"event"}),
		artifactDownloaded: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mesh_artifact_download_bytes_total", Help: "Bytes written by the stage downloader, including partial downloads.",
		}),
		cacheDisk: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mesh_worker_cache_disk_bytes", Help: "Managed model cache byte budget, actual bytes, temporary bytes, and orphaned temporary bytes.",
		}, []string{"kind"}),
	}
	registry.MustRegister(m.hostUsage, m.hostAvailable, m.kvLive, m.kvPeak, m.rtt, m.packetLoss,
		m.connections, m.peerStreams, m.poolReuse, m.packets, m.placement, m.artifactProgress, m.artifactDownloaded, m.artifactEvents, m.cacheDisk)
	for _, path := range []string{"direct", "relay"} {
		m.peerStreams.WithLabelValues("activation", path)
	}
	return m
}

func WorkerCacheDisk(ctx context.Context, allocated, used, temporary, orphaned int64) {
	if rt := runtimeFrom(ctx); rt != nil {
		for kind, bytes := range map[string]int64{"allocated": allocated, "used": used, "temporary": temporary, "orphaned": orphaned} {
			rt.infra.cacheDisk.WithLabelValues(kind).Set(float64(bytes))
		}
	}
}

func PeerStream(ctx context.Context, purpose, path string) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.peerStreams.WithLabelValues(purpose, path).Inc()
		Event(ctx, "peer.membership_stream", String("path", path), String("purpose", purpose))
	}
}

func QUICConnection(ctx context.Context, purpose string, err error) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.connections.WithLabelValues(purpose, outcome(err)).Inc()
	}
}

func QUICPoolReuse(ctx context.Context, purpose string) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.poolReuse.WithLabelValues(purpose).Inc()
	}
}

func QUICStats(ctx context.Context, purpose string, rtt time.Duration, sent, lost uint64) {
	if rt := runtimeFrom(ctx); rt != nil {
		if rtt > 0 {
			rt.infra.rtt.WithLabelValues(purpose).Observe(rtt.Seconds())
		}
		rt.infra.packets.WithLabelValues(purpose, "sent").Add(float64(sent))
		rt.infra.packets.WithLabelValues(purpose, "lost").Add(float64(lost))
		if sent > 0 {
			rt.infra.packetLoss.WithLabelValues(purpose).Observe(float64(lost) / float64(sent))
		}
	}
}

type PlacementState string

const (
	PlacementWaiting     PlacementState = "waiting"
	PlacementSelecting   PlacementState = "selecting"
	PlacementDownloading PlacementState = "downloading"
	PlacementVerifying   PlacementState = "verifying"
	PlacementLoading     PlacementState = "loading"
	PlacementReady       PlacementState = "ready"
)

func Placement(ctx context.Context, state PlacementState) {
	if rt := runtimeFrom(ctx); rt != nil {
		for _, value := range []PlacementState{
			PlacementWaiting, PlacementSelecting, PlacementDownloading, PlacementVerifying, PlacementLoading, PlacementReady,
		} {
			active := float64(0)
			if state == value {
				active = 1
			}
			rt.infra.placement.WithLabelValues(string(value)).Set(active)
		}
	}
}

func ArtifactStart(ctx context.Context, expected int64) {
	if t, _ := ctx.Value(transferCountKey{}).(*stageTransfer); t != nil {
		t.expected.Store(expected)
	}
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactProgress.WithLabelValues("selected_weights").Set(0)
		rt.infra.artifactProgress.WithLabelValues("whole_files").Set(0)
		rt.infra.artifactProgress.WithLabelValues("planned").Set(0)
		rt.infra.artifactProgress.WithLabelValues("transferred").Set(0)
		rt.infra.artifactProgress.WithLabelValues("reused").Set(0)
		rt.infra.artifactProgress.WithLabelValues("expected").Set(float64(expected))
	}
}

func ArtifactSelection(ctx context.Context, weights, planned, whole int64) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactProgress.WithLabelValues("selected_weights").Set(float64(weights))
		rt.infra.artifactProgress.WithLabelValues("whole_files").Set(float64(whole))
		rt.infra.artifactProgress.WithLabelValues("planned").Set(float64(planned))
	}
}
func ArtifactEvent(ctx context.Context, event string) {
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactEvents.WithLabelValues(event).Inc()
	}
}

// ArtifactExpected revises the estimate without resetting downloaded bytes.
func ArtifactExpected(ctx context.Context, bytes int64) {
	if t, _ := ctx.Value(transferCountKey{}).(*stageTransfer); t != nil {
		t.expected.Store(bytes)
	}
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactProgress.WithLabelValues("expected").Set(float64(bytes))
	}
}

func ArtifactProgress(ctx context.Context, count int) {
	recordStageTransfer(ctx, count)
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactProgress.WithLabelValues("transferred").Add(float64(count))
		rt.infra.artifactDownloaded.Add(float64(count))
	}
}

// ArtifactResume records the verified local payload separately from network traffic.
func ArtifactResume(ctx context.Context, bytes int64) {
	if t, _ := ctx.Value(transferCountKey{}).(*stageTransfer); t != nil {
		t.reused.Store(bytes)
		if t.progress != nil {
			t.progress(t.bytes.Load(), t.expected.Load(), bytes)
		}
	}
	if rt := runtimeFrom(ctx); rt != nil {
		rt.infra.artifactProgress.WithLabelValues("reused").Set(float64(bytes))
	}
}
