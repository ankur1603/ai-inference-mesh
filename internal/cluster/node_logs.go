package cluster

import (
	"crypto/ed25519"
	"errors"
)

// SignNodeLogChallenge proves catalog ownership for one peer and stream challenge.
func SignNodeLogChallenge(dir string, desc Descriptor, peerID string, challenge []byte) ([]byte, error) {
	return signNodeChallenge(dir, desc, "mesh-node-logs-v1", peerID, challenge)
}

func SignNodeMetricsChallenge(dir string, desc Descriptor, peerID string, challenge []byte) ([]byte, error) {
	return signNodeChallenge(dir, desc, "mesh-node-metrics-v1", peerID, challenge)
}

func workerControlDomain(paused bool) string {
	if paused {
		return "mesh-worker-pause-v1"
	}
	return "mesh-worker-resume-v1"
}

func SignWorkerControl(dir string, desc Descriptor, peerID string, challenge []byte, paused bool) ([]byte, error) {
	return signNodeChallenge(dir, desc, workerControlDomain(paused), peerID, challenge)
}

func (desc Descriptor) VerifyWorkerControl(peerID string, challenge, signature []byte, paused bool) bool {
	return desc.verifyNodeChallenge(workerControlDomain(paused), peerID, challenge, signature)
}

func signNodeChallenge(dir string, desc Descriptor, domain, peerID string, challenge []byte) ([]byte, error) {
	message, err := desc.nodeChallengeMessage(domain, peerID, challenge)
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
	return desc.verifyNodeChallenge("mesh-node-logs-v1", peerID, challenge, signature)
}

func (desc Descriptor) VerifyNodeMetricsChallenge(peerID string, challenge, signature []byte) bool {
	return desc.verifyNodeChallenge("mesh-node-metrics-v1", peerID, challenge, signature)
}

func (desc Descriptor) verifyNodeChallenge(domain, peerID string, challenge, signature []byte) bool {
	message, err := desc.nodeChallengeMessage(domain, peerID, challenge)
	return err == nil && len(desc.Body.Key) == ed25519.PublicKeySize &&
		ed25519.Verify(ed25519.PublicKey(desc.Body.Key), message, signature)
}

func (desc Descriptor) nodeChallengeMessage(domain, peerID string, challenge []byte) ([]byte, error) {
	if peerID == "" || len(peerID) > 128 || len(challenge) != 32 {
		return nil, errors.New("invalid peer diagnostics challenge")
	}
	return signedBytes(domain, struct {
		Cluster   string
		Peer      string
		Challenge []byte
	}{desc.Body.ID, peerID, challenge})
}
