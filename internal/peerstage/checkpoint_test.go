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

func TestActivationCheckpointRoundTripsBF16AndFloat32(t *testing.T) {
	for _, raw := range [][]byte{
		{0x00, 0x00, 0x80, 0x3f, 0x00, 0x00, 0x00, 0x80},
		{0x01, 0x00, 0x80, 0x3f, 0x00, 0x00, 0x00, 0x80},
	} {
		wantPacked := raw[0] == 0
		packed, used := packActivation(raw)
		if used != wantPacked {
			t.Fatalf("packing decision %t for %x", used, raw)
		}
		decoded, err := unpackActivation(packed, used, 1, 2)
		if err != nil || !bytes.Equal(decoded, raw) {
			t.Fatalf("round trip got %x, %v; want %x", decoded, err, raw)
		}
		if _, err := unpackActivation(packed[:len(packed)-1], used, 1, 2); err == nil {
			t.Fatal("accepted a truncated activation record")
		}
	}
}
