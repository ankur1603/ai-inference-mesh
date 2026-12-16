package discovery

import (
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
	_, logs, stopLogs := telemetry.CaptureNodeLogs(ctx)
	defer stopLogs()
	log.Print("stage 1 connected")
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
	if err != nil || len(entries) != 1 || entries[0].Message == "" {
		t.Fatalf("owner did not receive node logs: %+v, %v", entries, err)
	}
}
