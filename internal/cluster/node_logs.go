package cluster

import (
	"crypto/ed25519"
	"errors"
)

// SignNodeLogChallenge proves catalog ownership for one peer and stream challenge.
func SignNodeLogChallenge(dir string, desc Descriptor, peerID string, challenge []byte) ([]byte, error) {
	message, err := desc.nodeLogMessage(peerID, challenge)
	if err != nil {
		return nil, err
	}
	key, err := loadSigningKey(dir, desc)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(key, message), nil
}

func (desc Descriptor) VerifyNodeLogChallenge(peerID string, challenge, signature []byte) bool {
	message, err := desc.nodeLogMessage(peerID, challenge)
	return err == nil && len(desc.Body.Key) == ed25519.PublicKeySize &&
		ed25519.Verify(ed25519.PublicKey(desc.Body.Key), message, signature)
}

func (desc Descriptor) nodeLogMessage(peerID string, challenge []byte) ([]byte, error) {
	if peerID == "" || len(peerID) > 128 || len(challenge) != 32 {
		return nil, errors.New("invalid peer log challenge")
	}
	return signedBytes("mesh-node-logs-v1", struct {
		Cluster   string
		Peer      string
		Challenge []byte
	}{desc.Body.ID, peerID, challenge})
}
