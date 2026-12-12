package peerstage

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"mlx-inference-mesh/internal/inference"
)

const (
	maxHeader  = 2 << 20
	maxPayload = 64 << 20
	maxChunk   = 2048
)

type stageInfo struct {
	Bundle       string `json:"bundle"`
	Config       string `json:"config"`
	Model        string `json:"model,omitempty"`
	Rank         int    `json:"rank"`
	Stages       int    `json:"stages"`
	Start        int    `json:"start"`
	End          int    `json:"end"`
	Layers       int    `json:"layers"`
	Hidden       int    `json:"hidden"`
	ContextLimit int    `json:"context_limit"`
}

type frame struct {
	Kind         string              `json:"kind"`
	Session      string              `json:"session,omitempty"`
	Next         string              `json:"next,omitempty"`
	Stage        *stageInfo          `json:"stage,omitempty"`
	Generation   *inference.Request  `json:"generation,omitempty"`
	Messages     []inference.Message `json:"messages,omitempty"`
	Tokens       []int               `json:"tokens,omitempty"`
	Token        int                 `json:"token,omitempty"`
	ForcedToken  *int                `json:"forced_token,omitempty"`
	Position     int                 `json:"position,omitempty"`
	Count        int                 `json:"count,omitempty"`
	Seed         int64               `json:"seed,omitempty"`
	Prefill      bool                `json:"prefill,omitempty"`
	Packed       bool                `json:"packed,omitempty"`
	Sample       bool                `json:"sample,omitempty"`
	Event        *inference.Event    `json:"event,omitempty"`
	Error        string              `json:"error,omitempty"`
	PayloadBytes int                 `json:"payload_bytes,omitempty"`
}

func readFrame(r io.Reader) (frame, []byte, error) {
	var header frame
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return header, nil, err
	}
	size := binary.BigEndian.Uint32(prefix[:])
	if size == 0 || size > maxHeader {
		return header, nil, errors.New("invalid stage frame header size")
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r, raw); err != nil {
		return header, nil, err
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return header, nil, err
	}
	if header.PayloadBytes < 0 || header.PayloadBytes > maxPayload {
		return header, nil, errors.New("invalid stage frame payload size")
	}
	payload := make([]byte, header.PayloadBytes)
	_, err := io.ReadFull(r, payload)
	return header, payload, err
}

func writeFrame(w io.Writer, header frame, payload []byte) error {
	header.PayloadBytes = len(payload)
	raw, err := json.Marshal(header)
	if err != nil {
		return err
	}
	if len(raw) > maxHeader || len(payload) > maxPayload {
		return errors.New("stage frame exceeds transport limits")
	}
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(raw)))
	for _, block := range [][]byte{prefix[:], raw, payload} {
		if len(block) == 0 {
			continue
		}
		n, err := w.Write(block)
		if err != nil {
			return err
		}
		if n != len(block) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func expectFrame(r io.Reader, kind string) (frame, []byte, error) {
	header, payload, err := readFrame(r)
	if err != nil {
		return header, nil, fmt.Errorf("read %s: %w", kind, err)
	}
	switch header.Kind {
	case "busy":
		return header, nil, inference.ErrBusy
	case "error":
		return header, nil, fmt.Errorf("stage: %s", header.Error)
	case kind:
		return header, payload, nil
	default:
		return header, nil, fmt.Errorf("expected %s frame, received %s", kind, header.Kind)
	}
}
