package peerstage

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
)

const (
	attachActivation   = "attach_v2"
	activationAttached = "attached_v2"
)

// packActivation strips the low half of a Float32 word only when it is zero
// for every value. It preserves the bits of BF16 values and falls back to F32.
func packActivation(raw []byte) ([]byte, bool) {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return raw, false
	}
	for i := 0; i < len(raw); i += 4 {
		if raw[i] != 0 || raw[i+1] != 0 {
			return raw, false
		}
	}
	packed := make([]byte, len(raw)/2)
	for i := 0; i < len(packed); i += 2 {
		copy(packed[i:i+2], raw[2*i+2:2*i+4])
	}
	return packed, true
}

func unpackActivation(data []byte, packed bool, count, hidden int) ([]byte, error) {
	if count < 1 || count > maxChunk || hidden < 1 || hidden > maxPayload/4/count {
		return nil, errors.New("invalid activation dimensions")
	}
	fullSize := count * hidden * 4
	if !packed {
		if len(data) != fullSize {
			return nil, errors.New("invalid Float32 activation size")
		}
		return data, nil
	}
	if len(data) != fullSize/2 {
		return nil, errors.New("invalid BF16 activation size")
	}
	raw := make([]byte, fullSize)
	for i := 0; i < len(data); i += 2 {
		copy(raw[2*i+2:2*i+4], data[i:i+2])
	}
	return raw, nil
}

// Prefill sends many tokens at once. Separating the two BF16 byte lanes
// groups the exponent-heavy high bytes for better lossless compression.
func deflatePrefill(packed []byte) ([]byte, bool) {
	if len(packed) < 64<<10 {
		return packed, false
	}
	shuffled := make([]byte, len(packed))
	half := len(shuffled) / 2
	for i := range half {
		shuffled[i], shuffled[half+i] = packed[2*i], packed[2*i+1]
	}

	var compressed bytes.Buffer
	writer, err := flate.NewWriter(&compressed, flate.BestSpeed)
	if err != nil {
		return packed, false
	}
	_, writeErr := writer.Write(shuffled)
	closeErr := writer.Close()
	if writeErr != nil || closeErr != nil || compressed.Len() >= len(packed)-len(packed)/8 {
		return packed, false
	}
	return compressed.Bytes(), true
}

func decodePeerActivation(message frame, payload []byte, hidden int) ([]byte, error) {
	if !message.PrefillDeflate {
		return unpackActivation(payload, message.Packed, message.Count, hidden)
	}
	count := message.Count
	if !message.Prefill || !message.Packed || count < 1 || count > maxChunk || hidden < 1 || hidden > maxPayload/4/count {
		return nil, errors.New("invalid compressed prefill activation")
	}
	half := count * hidden
	if len(payload) >= 2*half {
		return nil, errors.New("compressed prefill activation exceeds packed size")
	}
	source := bytes.NewReader(payload)
	reader := flate.NewReader(source)
	defer reader.Close()
	shuffled := make([]byte, 2*half)
	if _, err := io.ReadFull(reader, shuffled); err != nil {
		return nil, errors.New("invalid compressed prefill activation size")
	}
	// Require a clean end marker with no extra decoded or encoded bytes.
	var extra [1]byte
	if n, err := reader.Read(extra[:]); n != 0 || err != io.EOF || source.Len() != 0 {
		return nil, errors.New("invalid compressed prefill activation size")
	}
	raw := make([]byte, 4*half)
	for i := range half {
		raw[4*i+2], raw[4*i+3] = shuffled[i], shuffled[half+i]
	}
	return raw, nil
}
