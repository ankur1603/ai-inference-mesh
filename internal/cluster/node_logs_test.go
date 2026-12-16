package cluster

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestNodeLogProofIsBoundToThePeerAndChallenge(t *testing.T) {
	root := filepath.Join(t.TempDir(), "owner")
	desc, err := Create(root, "mesh logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	challenge := bytes.Repeat([]byte{1}, 32)
	proof, err := SignNodeLogChallenge(root, desc, "worker-a", challenge)
	if err != nil || !desc.VerifyNodeLogChallenge("worker-a", challenge, proof) {
		t.Fatalf("owner proof was rejected: %v", err)
	}
	if desc.VerifyNodeLogChallenge("worker-b", challenge, proof) {
		t.Fatal("accepted a proof issued to a different peer")
	}
	challenge[0]++
	if desc.VerifyNodeLogChallenge("worker-a", challenge, proof) {
		t.Fatal("accepted a proof for a different challenge")
	}
	if _, err := SignNodeLogChallenge(t.TempDir(), desc, "worker-a", challenge); err == nil {
		t.Fatal("a peer without the owner signing key produced a proof")
	}
}
