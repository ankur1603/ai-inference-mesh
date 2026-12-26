package discovery

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

func TestStageHandoffRequiresOwnerProofOfExactRankAndReplacement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(dir, "handoff cluster", nil)
	if err != nil {
		t.Fatal(err)
	}
	mesh, err := mocknet.FullMeshConnected(2)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hosts := mesh.Hosts()
	owner := &Node{host: hosts[0], protocol: "/mesh-tests/handoff", ctx: ctx}
	worker := &Node{host: hosts[1], protocol: owner.protocol, ctx: ctx}
	applied := make(chan cluster.StageHandoff, 1)
	stop := worker.ServeStageHandoffs(desc, func(_ context.Context, cmd cluster.StageHandoff) error {
		applied <- cmd
		return nil
	})
	defer stop()
	command := cluster.StageHandoff{Revision: 7, Model: "alpha", Bundle: strings.Repeat("a", 64), Rank: 0, Replacement: owner.ID()}
	err = owner.readOwnerStream(ctx, worker.ID(), worker.stageHandoffPath(), func(id string, nonce []byte) ([]byte, error) {
		sig, err := cluster.SignStageHandoff(dir, desc, id, nonce, command)
		if err != nil {
			return nil, err
		}
		tampered := command
		tampered.Rank++
		return json.Marshal(stageHandoffRequest{Handoff: tampered, Signature: sig})
	}, func(response io.Reader) error {
		b, err := io.ReadAll(response)
		if len(b) != 0 {
			t.Fatal("worker accepted a handoff signed for a different rank")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-applied:
		t.Fatal("tampered command reached the worker")
	default:
	}
	if err := owner.RetireStage(ctx, dir, desc, worker.ID(), command); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-applied:
		if got != command {
			t.Fatalf("applied wrong stage: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
