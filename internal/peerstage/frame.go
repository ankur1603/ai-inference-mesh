package peerstage

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

const (
	maxHeader     = 2 << 20
	maxPayload    = 64 << 20
	controlHeader = 64 << 10
	maxChunk      = 2048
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
	PrefixCache  bool   `json:"prefix_cache,omitempty"`
	PrefixSizing bool   `json:"prefix_sizing,omitempty"`
}

// PeerIdentity is diagnostic metadata returned over authenticated QUIC. The
// name is chosen by the operator and the peer ID distinguishes duplicate names.
type PeerIdentity struct {
	Name   string         `json:"name,omitempty"`
	ID     string         `json:"id,omitempty"`
	Host   string         `json:"host,omitempty"`
	Worker *WorkerProfile `json:"worker,omitempty"`
}

// WorkerProfile describes a node's offered resources. Reservations enforce live capacity.
type WorkerProfile struct {
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Runtime      string `json:"runtime,omitempty"`
	State        string `json:"state,omitempty"`
	CachedBytes  int64  `json:"cached_bytes"`
	DiskBudget   int64  `json:"disk_budget,omitempty"`
	WeightBudget int64  `json:"weight_budget,omitempty"`
	Threads      int    `json:"threads,omitempty"`
	GPULayers    int    `json:"gpu_layers,omitempty"`
	Slots        int    `json:"slots,omitempty"`
}

type frame struct {
	Prefix          *promptPrefix              `json:"prompt_prefix,omitempty"`
	PrefillTransfer *telemetry.PrefillTransfer `json:"prefill_transfer,omitempty"`
	DynamicContext  bool                       `json:"dynamic_context,omitempty"`

	WorkerProfile  *telemetry.WorkerSample  `json:"worker_profile,omitempty"`
	Peer           *PeerIdentity            `json:"peer,omitempty"`
	Telemetry      *telemetry.PeerContext   `json:"telemetry,omitempty"`
	Expert         *inference.SpeechRequest `json:"expert,omitempty"`
	Model          string                   `json:"model,omitempty"`
	Bundle         string                   `json:"bundle,omitempty"`
	Text           string                   `json:"text,omitempty"`
	Busy           bool                     `json:"busy,omitempty"`
	Alternates     []string                 `json:"alternates,omitempty"`
	ActiveSessions int                      `json:"active_sessions,omitempty"`
	SessionLimit   int                      `json:"session_limit,omitempty"`
	Kind           string                   `json:"kind"`
	Session        string                   `json:"session,omitempty"`
	Next           string                   `json:"next,omitempty"`
	Upstream       string                   `json:"upstream,omitempty"`
	Stage          *stageInfo               `json:"stage,omitempty"`
	Generation     *inference.Request       `json:"generation,omitempty"`
	Messages       []inference.Message      `json:"messages,omitempty"`
	Tokens         []int                    `json:"tokens,omitempty"`
	Token          int                      `json:"token,omitempty"`
	ForcedToken    *int                     `json:"forced_token,omitempty"`
	Position       int                      `json:"position,omitempty"`
	Count          int                      `json:"count,omitempty"`
	Seed           int64                    `json:"seed,omitempty"`
	Pipelined      bool                     `json:"pipeline_prefill,omitempty"`
	Prefill        bool                     `json:"prefill,omitempty"`
	PrefillDeflate bool                     `json:"prefill_deflate,omitempty"`
	Packed         bool                     `json:"packed,omitempty"`
	Sample         bool                     `json:"sample,omitempty"`
	Event          *inference.Event         `json:"event,omitempty"`
	FailedRank     *int                     `json:"failed_rank,omitempty"`
	Error          string                   `json:"error,omitempty"`
	PayloadBytes   int                      `json:"payload_bytes,omitempty"`
	ArtifactBytes  int64                    `json:"artifact_bytes,omitempty"`
}

func readFrame(r io.Reader) (frame, []byte, error) {
	return readFrameLimit(r, maxPayload)
}

func readFrameLimit(r io.Reader, limit int) (frame, []byte, error) {
	return readFrameBounds(r, maxHeader, limit)
}

func readFrameBounds(r io.Reader, headerLimit uint32, limit int) (frame, []byte, error) {
	var header frame
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return header, nil, err
	}
	size := binary.BigEndian.Uint32(prefix[:])
	if size == 0 || size > headerLimit {
		return header, nil, errors.New("invalid stage frame header size")
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r, raw); err != nil {
		return header, nil, err
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return header, nil, err
	}
	if header.PayloadBytes < 0 || header.PayloadBytes > limit {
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
	case "context_capacity":
		return header, nil, inference.ErrContextCapacity
	case "error":
		return header, nil, fmt.Errorf("stage: %s", header.Error)
	case kind:
		return header, payload, nil
	default:
		return header, nil, fmt.Errorf("expected %s frame, received %s", kind, header.Kind)
	}
}
