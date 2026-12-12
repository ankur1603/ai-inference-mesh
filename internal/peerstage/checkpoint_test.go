package peerstage

import (
	"bytes"
	"testing"
)

func TestCheckpointRequiresCompleteBoundedTransfer(t *testing.T) {
	var source bytes.Buffer
	if err := writeFrame(&source, frame{Kind: "checkpoint_data"}, []byte("cache")); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(&source, frame{Kind: "checkpoint_done"}, nil); err != nil {
		t.Fatal(err)
	}

	wire := source.Bytes()
	var saved bytes.Buffer
	consume := func(_ frame, data []byte) error {
		_, err := saved.Write(data)
		return err
	}
	if err := readSnapshot(bytes.NewReader(wire), 4, func() {}, consume); err == nil {
		t.Fatal("accepted a transfer larger than the stage limit")
	}
	if err := readSnapshot(bytes.NewReader(wire[:len(wire)-3]), 5, func() {}, consume); err == nil {
		t.Fatal("accepted a checkpoint without a complete end frame")
	}
	saved.Reset()
	if err := readSnapshot(bytes.NewReader(wire), 5, func() {}, consume); err != nil || saved.String() != "cache" {
		t.Fatalf("complete checkpoint got %q, %v", saved.String(), err)
	}
}
