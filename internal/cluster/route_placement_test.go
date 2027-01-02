package cluster

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

func TestSignedRoutePlacementPreservesApprovalOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "owner")
	desc, err := Create(dir, "Ordered mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := ReadCatalog(dir, desc)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteRoutePlacement(dir, initial.Body.Revision, RoutePlacement{}); err != nil {
		t.Fatal(err)
	}
	first := Model{Alias: "z-first", Bundle: strings.Repeat("a", 64), Stages: 2,
		HubRepo: "publisher/model", HubRevision: strings.Repeat("b", 40)}
	second := first
	second.Alias, second.Bundle = "a-second", strings.Repeat("c", 64)
	if _, err := addModel(dir, first); err != nil {
		t.Fatal(err)
	}
	cat, err := addModel(dir, second)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := crypto.GenerateEd25519Key(nil)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if cat.Body.RoutePlacement == nil || cat.Body.Models[0].Alias != first.Alias ||
		cat.AllowsStagePlacement(first, 0, worker.String(), now) {
		t.Fatalf("catalog reordered models or allowed an unreserved stage: %+v", cat.Body)
	}
	round := RoutePlacement{Model: first.Alias, Bundle: first.Bundle, ExpiresAt: now.Add(time.Minute).Unix(),
		Targets: []RouteTarget{{Rank: 0, Peer: worker.String()}}}
	if err := WriteRoutePlacement(dir, cat.Body.Revision-1, round); !errors.Is(err, ErrPlacementRevision) {
		t.Fatalf("accepted stale revision: %v", err)
	}
	if err := WriteRoutePlacement(dir, cat.Body.Revision, round); err != nil {
		t.Fatal(err)
	}
	cat, err = ReadCatalog(dir, desc)
	if err != nil {
		t.Fatal(err)
	}
	if !cat.AllowsStagePlacement(first, 0, worker.String(), now) ||
		cat.AllowsStagePlacement(first, 1, worker.String(), now) ||
		cat.AllowsStagePlacement(first, 0, "another peer", now) ||
		cat.AllowsStagePlacement(second, 0, worker.String(), now) ||
		cat.AllowsStagePlacement(first, 0, worker.String(), now.Add(2*time.Minute)) {
		t.Fatal("stage placement assignment escaped its model, target, or expiry")
	}
	cat.Body.RoutePlacement.Targets[0].Rank = 1
	raw, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := desc.VerifyCatalog(raw); err == nil {
		t.Fatal("accepted a tampered placement")
	}
	if _, err := RemoveModel(dir, first.Alias); err != nil {
		t.Fatal(err)
	}
	cat, err = ReadCatalog(dir, desc)
	if err != nil || len(cat.Body.RoutePlacement.Targets) != 0 {
		t.Fatalf("removed model retained its placement: %v", err)
	}
}
