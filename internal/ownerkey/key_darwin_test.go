//go:build darwin && cgo

package ownerkey

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"testing"
)

func TestTemporaryKeychainItem(t *testing.T) {
	if os.Getenv("MESH_TEST_KEYCHAIN") != "1" {
		t.Skip("explicit Keychain integration test")
	}
	id := rand.Text()
	_, k, _ := ed25519.GenerateKey(nil)
	if err := access(id, k, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := removeTestItem(id); err != nil {
			t.Error(err)
		}
	}()
	got := make(ed25519.PrivateKey, 64)
	if err := access(id, got, false); err != nil || !bytes.Equal(got, k) {
		t.Fatal("Keychain read failed", err)
	}
}
