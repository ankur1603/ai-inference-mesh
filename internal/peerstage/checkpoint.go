package peerstage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const checkpointChunk = 1 << 20
const maxCheckpoint = int64(8 << 30)

// maxSnapshot bounds transfer and disk usage, including Safetensors metadata.
func (s stageInfo) maxSnapshot(position int) int64 {
	if s.CacheBytesPerToken <= 0 || position <= 0 || position > s.ContextLimit {
		return 0
	}
	if s.CacheBytesPerToken > (maxCheckpoint-checkpointChunk)/int64(position) {
		return maxCheckpoint
	}
	return s.CacheBytesPerToken*int64(position) + checkpointChunk
}

func readSnapshot(src io.Reader, limit int64, advance func(), consume func(frame, []byte) error) error {
	var total int64
	for {
		advance()
		message, data, err := readFrame(src)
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

func snapshotPath(dir string, rank int) string {
	return filepath.Join(dir, fmt.Sprintf("stage-%03d.safetensors", rank))
}

func downloadSnapshot(l *link, path string, info stageInfo, position, firstToken int, active func() bool) error {
	l.deadline()
	if err := writeFrame(l.stream, frame{Kind: "snapshot", Position: position, Token: firstToken}, nil); err != nil {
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

func uploadSnapshot(l *link, path string, position int, active func() bool) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	l.deadline()
	if err := writeFrame(l.stream, frame{Kind: "restore", Position: position}, nil); err != nil {
		return err
	}
	buf := make([]byte, checkpointChunk)
	for {
		count, err := file.Read(buf)
		if count > 0 {
			if !active() {
				return errors.New("requestor checkpoint expired during upload")
			}
			l.deadline()
			if err := writeFrame(l.stream, frame{Kind: "checkpoint_data"}, buf[:count]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	l.deadline()
	if err := writeFrame(l.stream, frame{Kind: "checkpoint_done"}, nil); err != nil {
		return err
	}
	_, _, err = expectFrame(l.stream, "restored")
	return err
}
