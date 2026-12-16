package cluster

import (
	"crypto/ed25519"
	"errors"

	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// MembershipPeerID derives the libp2p identity bound to an enrolled certificate.
func MembershipPeerID(publicKey any) (peer.ID, error) {
	public, ok := publicKey.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("peer membership requires an Ed25519 key")
	}
	key, err := libcrypto.UnmarshalEd25519PublicKey(public)
	if err != nil {
		return "", err
	}
	return peer.IDFromPublicKey(key)
}
