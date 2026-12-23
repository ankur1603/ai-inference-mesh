package discovery

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/telemetry"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

func TestNodeMetricsRequireMetricsProof(t *testing.T) {
	author := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(author, "metrics cluster", nil)
	if err != nil {
		t.Fatal(err)
	}
	mesh, err := mocknet.FullMeshConnected(2)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	hosts := mesh.Hosts()
	owner := &Node{host: hosts[0], protocol: "/mesh-tests/metrics"}
	worker := &Node{host: hosts[1], protocol: owner.protocol}
	sample := []byte("mesh_test 1\n")
	worker.ServeNodeMetrics(desc, func(w io.Writer) error {
		_, err := w.Write(sample)
		return err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	id := worker.ID()
	if err := owner.readOwnerStream(ctx, id, owner.protocol+"/metrics/1", func(id string, challenge []byte) ([]byte, error) {
		return cluster.SignNodeLogChallenge(author, desc, id, challenge)
	}, func(r io.Reader) error {
		data, err := io.ReadAll(r)
		if len(data) != 0 {
			t.Fatal("worker exposed metrics in response to a logs proof")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	data, err := owner.ReadNodeMetrics(ctx, author, desc, id)
	if err != nil || !bytes.Equal(data, sample) {
		t.Fatalf("metrics = %q, err = %v", data, err)
	}
}

func TestNodeLogsRequireOwnerProof(t *testing.T) {
	author := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(author, "logs cluster", nil)
	if err != nil {
		t.Fatal(err)
	}
	net, err := mocknet.FullMeshConnected(2)
	if err != nil {
		t.Fatal(err)
	}
	defer net.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx, logs, stopLogs := telemetry.CaptureNodeLogs(ctx)
	defer stopLogs()
	log.Print("stage 1 connected")
	decision := telemetry.StageDecision{Model: "qwen", Bundle: "bundle", Rank: 1, Action: "ready"}
	telemetry.RecordStageDecision(ctx, decision)
	hosts := net.Hosts()
	owner := &Node{host: hosts[0], protocol: "/mesh-tests/logs"}
	worker := &Node{host: hosts[1], protocol: owner.protocol}
	worker.ServeNodeLogs(desc, logs)
	stream, err := owner.host.NewStream(ctx, worker.host.ID(), owner.protocol+"/logs/1")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var challenge [32]byte
	if _, err := io.ReadFull(stream, challenge[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(make([]byte, ed25519.SignatureSize)); err != nil {
		t.Fatal(err)
	}
	if unauthorized, _ := io.ReadAll(stream); len(unauthorized) != 0 {
		t.Fatal("peer received logs without an owner signature")
	}
	entries, err := owner.ReadNodeLogs(ctx, author, desc, worker.ID())
	if err != nil || len(entries) != 2 || entries[0].Message == "" || entries[1].Stage == nil || *entries[1].Stage != decision {
		t.Fatalf("owner did not receive node logs: %+v, %v", entries, err)
	}
}
