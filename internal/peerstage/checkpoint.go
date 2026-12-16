package peerstage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"ai-inference-mesh/internal/checkpoint"
	"ai-inference-mesh/internal/telemetry"
)

const checkpointChunk = 1 << 20
const maxCheckpoint = int64(256 << 20)
const maxRouteCheckpoint = int64(512 << 20)

// maxSnapshot bounds transfer and disk usage even for Float32 activations.
func (s stageInfo) maxSnapshot(position int) int64 {
	if s.Hidden <= 0 || position <= 0 || position > s.ContextLimit {
		return 0
	}
	if int64(s.Hidden) > (maxCheckpoint-checkpointChunk)/int64(position)/4 {
		return 0
	}
	return int64(s.Hidden)*4*int64(position) + checkpointChunk
}

func checkpointBudget(stages []stageInfo, position int) int64 {
	available := maxRouteCheckpoint
	for _, stage := range stages {
		worst := stage.maxSnapshot(position)
		if worst == 0 || worst > available {
			return 0
		}
		available -= worst
	}
	return maxRouteCheckpoint - available
}

func readSnapshot(src io.Reader, limit int64, advance func(), consume func(frame, []byte) error) error {
	var total int64
	for {
		advance()
		message, data, err := readFrameBounds(src, controlHeader, checkpointChunk)
		if err != nil {
			return err
		}
		switch message.Kind {
		case "checkpoint_data":
			total += int64(len(data))
			if len(data) == 0 || len(data) > checkpointChunk || total > limit {
				return errors.New("invalid checkpoint chunk or size")
			}
		case "checkpoint_done":
			if total == 0 || len(data) != 0 {
				return errors.New("empty or malformed checkpoint")
			}
			return consume(message, nil)
		case "error":
			return fmt.Errorf("stage: %s", message.Error)
		default:
			return fmt.Errorf("unexpected checkpoint frame %q", message.Kind)
		}
		if err := consume(message, data); err != nil {
			return err
		}
	}
}

// packActivation strips the low half of a Float32 word only when it is zero
// for every value. It preserves the bits of BF16 values and falls back to F32.
func packActivation(raw []byte) ([]byte, bool) {
	if len(raw)%4 != 0 {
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
		return nil, errors.New("invalid checkpoint activation dimensions")
	}
	fullSize := count * hidden * 4
	if !packed {
		if len(data) != fullSize {
			return nil, errors.New("invalid Float32 checkpoint activation size")
		}
		return data, nil
	}
	if len(data) != fullSize/2 {
		return nil, errors.New("invalid BF16 checkpoint activation size")
	}
	raw := make([]byte, fullSize)
	for i := 0; i < len(data); i += 2 {
		copy(raw[2*i+2:2*i+4], data[i:i+2])
	}
	return raw, nil
}

func snapshotPath(dir string, rank int) string {
	return filepath.Join(dir, fmt.Sprintf("stage-%03d.inputs", rank))
}

func writeTokenInputs(path string, tokens []int) error {
	file, err := os.OpenFile(path, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	for chunk := range prefillChunks(tokens) {
		data := make([]byte, len(chunk)*4)
		for i, token := range chunk {
			binary.LittleEndian.PutUint32(data[i*4:], uint32(token))
		}
		if err := writeFrame(file, frame{Kind: "input", Count: len(chunk)}, data); err != nil {
			_ = file.Close()
			return err
		}
	}
	return file.Close()
}

func downloadSnapshot(l *link, path string, info stageInfo, position int, active func() bool) error {
	l.deadline()
	if err := writeFrame(l.stream, frame{Kind: "snapshot", Position: position}, nil); err != nil {
		return err
	}
	file, err := os.OpenFile(path+".partial", os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = readSnapshot(l.stream, info.maxSnapshot(position), l.deadline, func(_ frame, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		if !active() {
			return errors.New("requestor checkpoint expired during download")
		}
		_, err := file.Write(data)
		return err
	})
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".partial", path)
}

func replaySnapshot(l *link, path string, info stageInfo, position, firstToken int, active func() bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	rebuilt := 0
	for {
		message, data, err := readFrame(file)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !active() {
			return errors.New("requestor checkpoint expired during recovery")
		}
		if message.Kind != "input" || message.Count < 1 || message.Count > maxChunk || message.Count > position-rebuilt {
			return errors.New("invalid prefill record in checkpoint")
		}
		message.Kind = "rebuild"
		l.deadline()
		if err := writeFrame(l.stream, message, data); err != nil {
			return err
		}
		if _, _, err := expectFrame(l.stream, "rebuilt"); err != nil {
			return err
		}
		rebuilt += message.Count
	}
	if rebuilt != position {
		return errors.New("checkpoint did not cover all prompt tokens")
	}
	if info.Rank == info.Stages-1 {
		l.deadline()
		if err := writeFrame(l.stream, frame{Kind: "resume", Position: position, Token: firstToken}, nil); err != nil {
			return err
		}
		_, _, err := expectFrame(l.stream, "restored")
		return err
	}
	return nil
}

// saveRouteCheckpoint stores a complete set of prefill inputs before streaming.
func saveRouteCheckpoint(ctx context.Context, p *route, dir string, tokens []int, lease *checkpoint.Lease) (err error) {
	ctx, finish := telemetry.Start(ctx, "checkpoint.save")
	total := 0
	defer func() {
		telemetry.Payload(ctx, "checkpoint.save", total)
		finish(err, telemetry.Int("checkpoint_bytes", total))
	}()
	for rank, peer := range p.links {
		path := snapshotPath(dir, rank)
		if rank == 0 {
			err = writeTokenInputs(path, tokens)
		} else {
			err = downloadSnapshot(peer, path, p.stages[rank], len(tokens), lease.Touch)
			lease.Touch()
		}
		if err != nil {
			return fmt.Errorf("save stage %d checkpoint: %w", rank, err)
		}
		if file, statErr := os.Stat(path); statErr == nil {
			total += int(file.Size())
		}
	}
	return nil
}
