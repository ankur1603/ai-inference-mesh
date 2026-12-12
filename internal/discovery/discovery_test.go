package discovery

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestStageKeyIsScopedByModelBundleAndRank(t *testing.T) {
	stage := Stage{Model: "qwen3", Bundle: strings.Repeat("11", 32), Rank: 1}
	key, err := stageKey(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []Stage{
		{Model: "another", Bundle: stage.Bundle, Rank: 1},
		{Model: stage.Model, Bundle: strings.Repeat("22", 32), Rank: 1},
		{Model: stage.Model, Bundle: stage.Bundle, Rank: 2},
	} {
		otherKey, err := stageKey(other)
		if err != nil || key.Equals(otherKey) {
			t.Fatalf("stage %+v got %v, %v", other, otherKey, err)
		}
	}
}

func TestIdentitySurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peer.key")
	first, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := peer.IDFromPrivateKey(first)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := peer.IDFromPrivateKey(second)
	if err != nil || secondID != firstID {
		t.Fatalf("reopened identity: %v, %v; want %v", secondID, err, firstID)
	}
}
