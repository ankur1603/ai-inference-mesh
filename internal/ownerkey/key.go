package ownerkey

import (
	"ai-inference-mesh/internal/cluster"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
)

type Store func(string, ed25519.PrivateKey, bool) error

func Valid(k []byte) bool {
	return len(k) == ed25519.PrivateKeySize && bytes.Equal(k, ed25519.NewKeyFromSeed(k[:ed25519.SeedSize]))
}
func ReadFile(path string) (ed25519.PrivateKey, error) {
	info, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 64 {
		return nil, errors.New("expected a private 0600 authority file")
	}
	k, e := os.ReadFile(path)
	if e != nil || !Valid(k) {
		return nil, errors.New("invalid WireGuard authority file")
	}
	return k, nil
}

// Each profile gets a random Keychain account. A retry reuses the same account
// even after a partial registration. A missing saved key never silently rotates.
func Load(dir string) (ed25519.PrivateKey, error) { return resolve(dir, false, "", nil, access) }
func Prepare(dir, expected string, source ed25519.PrivateKey) (ed25519.PrivateKey, error) {
	return resolve(dir, true, expected, source, access)
}
func resolve(dir string, create bool, expected string, source ed25519.PrivateKey, store Store) (ed25519.PrivateKey, error) {
	path := filepath.Join(dir, "account")
	id, e := os.ReadFile(path)
	if errors.Is(e, os.ErrNotExist) && create {
		if expected != "" && source == nil {
			return nil, errors.New("the saved directory requires its matching authority. Configure the owner key or use Advanced settings")
		}
		if source != nil && (!Valid(source) || expected != "" && expected != base64.StdEncoding.EncodeToString(source[32:])) {
			return nil, errors.New("the owner key does not match the saved directory")
		}
		if e = os.MkdirAll(dir, 0700); e != nil {
			return nil, e
		}
		id = []byte(rand.Text())
		if source == nil {
			_, source, e = ed25519.GenerateKey(nil)
			if e != nil {
				return nil, e
			}
		}
		if e = store(string(id), source, true); e != nil {
			return nil, e
		}
		if e = cluster.WritePrivate(path, id); e != nil {
			return nil, e
		}
	} else if e != nil {
		return nil, e
	}
	if len(id) != 26 {
		return nil, errors.New("invalid owner Keychain account")
	}
	for _, c := range id {
		if !(c >= 'A' && c <= 'Z' || c >= '2' && c <= '7') {
			return nil, errors.New("invalid owner Keychain account")
		}
	}
	k := make(ed25519.PrivateKey, 64)
	if e = store(string(id), k, false); e != nil {
		return nil, e
	}
	if !Valid(k) || expected != "" && expected != base64.StdEncoding.EncodeToString(k[32:]) {
		return nil, errors.New("owner Keychain item does not match this directory")
	}
	return k, nil
}
