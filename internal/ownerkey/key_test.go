package ownerkey

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestOwnerKeyLifecycle(t *testing.T) {
	m := map[string][]byte{}
	store := func(id string, k ed25519.PrivateKey, create bool) error {
		if create {
			m[id] = bytes.Clone(k)
			return nil
		}
		if m[id] == nil {
			return os.ErrNotExist
		}
		copy(k, m[id])
		return nil
	}
	dir := t.TempDir()
	first, e := resolve(dir, true, "", nil, store)
	if e != nil {
		t.Fatal(e)
	}
	expected := base64.StdEncoding.EncodeToString(first[32:])
	again, e := resolve(dir, true, expected, nil, store)
	if e != nil || !bytes.Equal(first, again) || len(m) != 1 {
		t.Fatal("retry changed key")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "account"))
	if len(raw) != 26 || bytes.Contains(raw, first[:16]) {
		t.Fatal("unsafe account file")
	}
	if _, e = resolve(t.TempDir(), true, expected, nil, store); e == nil {
		t.Fatal("replaced registered owner")
	}
	if _, e = resolve(t.TempDir(), true, expected, first, store); e != nil {
		t.Fatal(e)
	}
	clear(m)
	if _, e = resolve(dir, true, "", nil, store); e == nil || len(m) != 0 {
		t.Fatal("silently regenerated missing authority")
	}
}
