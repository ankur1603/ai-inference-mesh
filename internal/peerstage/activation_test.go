package peerstage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"
)

func TestActivationSenderRequiresUpdatedPeer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		legacy  bool
		raw     []byte
		packed  bool
		payload []byte
	}{
		{"lossless BF16", false, []byte{0, 0, 128, 63}, true, []byte{128, 63}},
		{"legacy receiver rejected", true, []byte{0, 0, 128, 63}, false, nil},
		{"Float32 precision fallback", false, []byte{1, 0, 128, 63}, false, []byte{1, 0, 128, 63}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			requester, ingress := net.Pipe()
			worker, local := net.Pipe()
			for _, conn := range []net.Conn{requester, ingress, worker, local} {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			}
			defer context.AfterFunc(ctx, func() { _ = ingress.Close() })()
			workerDone := make(chan error, 1)
			go func() {
				if _, _, err := expectFrame(worker, "forward"); err != nil {
					workerDone <- err
					return
				}
				workerDone <- writeFrame(worker, frame{Kind: "activation", Count: 1}, tc.raw)
			}()
			peerDone := make(chan error, 1)
			credentials := Credentials{localStreams: &sync.Map{}}
			credentials.localStreams.Store("next", &localPeerListener{ctx: ctx, handle: func(_ context.Context, stream peerStream) {
				peerDone <- checkActivationWire(stream, tc.legacy, tc.packed, tc.payload)
			}})
			server := stageServer{credentials: credentials}
			session := stageSession{ctx: ctx, next: "next", local: local}
			done := make(chan error, 1)
			go func() { done <- server.drive(&session, ingress, true) }()
			if err := writeFrame(requester, frame{Kind: "forward", Count: 1, Tokens: []int{7}}, nil); err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				if err := <-done; err == nil {
					t.Fatal("sender accepted the legacy attach response")
				}
				if err := <-peerDone; err != nil {
					t.Fatal(err)
				}
				return
			}
			if _, _, err := expectFrame(requester, "ack"); err != nil {
				t.Fatal(err)
			}
			if err := writeFrame(requester, frame{Kind: "release"}, nil); err != nil {
				t.Fatal(err)
			}
			for _, result := range []<-chan error{done, workerDone, peerDone} {
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func checkActivationWire(stream peerStream, legacy, packed bool, payload []byte) error {
	_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := expectFrame(stream, attachActivation); err != nil {
		return err
	}
	if legacy {
		if err := writeFrame(stream, frame{Kind: "attached"}, nil); err != nil {
			return err
		}
		if _, _, err := readFrame(stream); err == nil {
			return errors.New("sender forwarded activation after a legacy reply")
		}
		return nil
	}
	if err := writeFrame(stream, frame{Kind: activationAttached}, nil); err != nil {
		return err
	}
	message, raw, err := expectFrame(stream, "activation")
	if err != nil {
		return err
	}
	if message.Packed != packed || !bytes.Equal(raw, payload) {
		return errors.New("sender sent the wrong activation encoding")
	}
	return writeFrame(stream, frame{Kind: "ack"}, nil)
}

func TestPrefillDeflateRoundTrip(t *testing.T) {
	const count, hidden = 256, 5120
	raw := make([]byte, 4*count*hidden)
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < len(raw); i += 4 {
		bf16 := math.Float32bits(float32(rng.NormFloat64())) & 0xffff0000
		binary.LittleEndian.PutUint32(raw[i:], bf16)
	}
	packed, ok := packActivation(raw)
	if !ok {
		t.Fatal("test data failed BF16 packing")
	}
	encoded, ok := deflatePrefill(packed)
	if !ok {
		t.Fatal("expected BF16 fixture to compress")
	}
	t.Logf("packed %d bytes, compressed %d bytes (%.1f%% smaller)", len(packed), len(encoded), 100*(1-float64(len(encoded))/float64(len(packed))))
	message := frame{Count: count, Prefill: true, Packed: true, PrefillDeflate: true}
	decoded, err := decodePeerActivation(message, encoded, hidden)
	if err != nil || !bytes.Equal(decoded, raw) {
		t.Fatalf("prefill differs after decoding: %v", err)
	}
	for _, bad := range [][]byte{encoded[:len(encoded)-1], append(bytes.Clone(encoded), 0), encoded[:0]} {
		if _, err := decodePeerActivation(message, bad, hidden); err == nil {
			t.Fatal("accepted malformed payload")
		}
	}
	if _, err := decodePeerActivation(message, encoded, hidden-1); err == nil {
		t.Fatal("accepted an oversized expansion")
	}
	if _, err := decodePeerActivation(message, encoded, hidden+1); err == nil {
		t.Fatal("accepted a short expansion")
	}
	message.Prefill = false
	if _, err := decodePeerActivation(message, encoded, hidden); err == nil {
		t.Fatal("accepted compressed decode activation")
	}
	for i := range packed {
		packed[i] = byte(rng.Intn(256))
	}
	uncompressed, ok := deflatePrefill(packed)
	if ok || !bytes.Equal(uncompressed, packed) {
		t.Fatal("incompressible data should retain its original format")
	}
}
