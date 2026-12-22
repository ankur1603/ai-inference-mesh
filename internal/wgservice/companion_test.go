package wgservice

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompanionPreparesAnIdentityAndReadsServiceStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture for the companion executable")
	}
	state := t.TempDir()
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	identity, err := json.Marshal(struct{ SigningKey []byte }{key})
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(state, "mesh-vpn")
	script := "#!/bin/sh\numask 077\ncase \"$1\" in\n" +
		"device) printf '%s\\n' '" + string(identity) + "' > \"$3\" ;;\n" +
		"service) echo diagnostic >&2; printf '%s\\n' '{\"state\":\"running\"}' ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(fixture, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	companion, err := Open(fixture)
	if err != nil {
		t.Fatal(err)
	}
	setup := Setup{ClusterID: strings.Repeat("a", 64), StateDir: state}
	if setup.PublicKey() != "" {
		t.Fatal("a new setup already has a device identity")
	}
	if err := companion.Prepare(context.Background(), setup); err != nil {
		t.Fatal(err)
	}
	if got := setup.PublicKey(); got != base64.StdEncoding.EncodeToString(key[ed25519.SeedSize:]) {
		t.Fatalf("unexpected public signing key: %q", got)
	}
	if got := companion.Status(context.Background(), setup); got != "running" {
		t.Fatalf("status = %q", got)
	}
}

func TestRejectIncompleteClusterID(t *testing.T) {
	c := &Companion{}
	for _, id := range []string{"", "short", strings.Repeat("z", 64)} {
		setup := Setup{ClusterID: id, StateDir: t.TempDir()}
		if c.Status(t.Context(), setup) != "unavailable" || c.Prepare(t.Context(), setup) == nil {
			t.Fatalf("invalid setup accepted for ID %q", id)
		}
	}
}
