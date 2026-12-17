package peerstage

import "errors"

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
