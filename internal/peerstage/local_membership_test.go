package peerstage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

type noRemoteStreams struct{}

func (noRemoteStreams) OpenStream(context.Context, peer.ID) (network.Stream, error) {
	return nil, errors.New("must not dial the local peer over libp2p")
}

func (noRemoteStreams) ServeStreams(network.StreamHandler) func() { return func() {} }

func TestPortalCanProbeItsOwnCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	creds := testQUICCredentials(t).WithPeerStreams(noRemoteStreams{}, noRemoteStreams{}, "cluster")
	address := "p2p:12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	ready := make(chan struct{})
	result := make(chan error, 1)
	svc := WholeService{Model: "qwen", Digest: "bundle", Bytes: 10}
	go func() {
		result <- svc.Serve(ctx, address, creds, func(string) error { close(ready); return nil })
	}()
	defer func() { cancel(); <-result }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	available := probePeer(ctx, creds, StatusQuery{Model: svc.Model, Bundle: svc.Digest}, 0, address, true)
	if available.State != "Cached" {
		t.Fatalf("local cache state = %q", available.State)
	}
}
