//go:build !darwin || !cgo

package ownerkey

import (
	"crypto/ed25519"
	"errors"
)

const Available = false

func access(string, ed25519.PrivateKey, bool) error {
	return errors.New("managed WireGuard needs the macOS Keychain build")
}
