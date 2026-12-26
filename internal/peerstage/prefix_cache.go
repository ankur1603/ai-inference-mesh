package peerstage

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ai-inference-mesh/internal/artifact"
	"golang.org/x/sync/errgroup"
)

const (
	prefixStride       = 256
	maxPrefix          = 4096
	prefixTTL          = 2 * time.Minute
	legacyPrefixBytes  = 128 << 20
	prefixFileOverhead = 1 << 20 // Safetensors headers, metadata, and padding.
)

var errPrefixMiss = errors.New("stage prompt prefix is no longer available")

type promptPrefix struct {
	Key     string `json:"key"`
	Tokens  int    `json:"tokens"`
	Session string `json:"session,omitempty"`
}

func prefixFor(tokens []int) promptPrefix {
	hash := sha256.New()
	var word [4]byte
	for _, token := range tokens {
		binary.LittleEndian.PutUint32(word[:], uint32(token))
		_, _ = hash.Write(word[:])
	}
	return promptPrefix{Key: hex.EncodeToString(hash.Sum(nil)), Tokens: len(tokens)}
}

func (p promptPrefix) valid() bool {
	return p.Tokens >= prefixStride && p.Tokens <= maxPrefix && p.Tokens%prefixStride == 0 && validPeerFingerprint(p.Key)
}

func (p *route) matchPrefix(tokens []int) *promptPrefix {
	entry := p.links[0].prefix
	if entry == nil || !entry.valid() || entry.Tokens >= len(tokens) ||
		!validSessionID(entry.Session) || entry.Key != prefixFor(tokens[:entry.Tokens]).Key {
		return nil
	}
	for _, link := range p.links[1:] {
		// A common session ensures these states came from one ordered route.
		if link.prefix == nil || *link.prefix != *entry {
			return nil
		}
	}
	return entry
}

func (p *route) prefixOperation(kind string, prefix promptPrefix) (bool, error) {
	var group errgroup.Group
	hits := make([]bool, len(p.links))
	for rank, link := range p.links {
		group.Go(func() error {
			link.deadline()
			if err := writeFrame(link.stream, frame{Kind: kind, Prefix: &prefix}, nil); err != nil {
				return stageTransportFailure(rank, err)
			}
			reply, _, err := readFrameLimit(link.stream, 0)
			if err != nil {
				return stageTransportFailure(rank, err)
			}
			switch reply.Kind {
			case "prefix_ready":
				hits[rank] = true
				return nil
			case "prefix_miss":
				return nil
			default:
				return stageTransportFailure(rank, errors.New("unexpected stage prompt cache response"))
			}
		})
	}
	if err := group.Wait(); err != nil {
		return false, err
	}
	for _, hit := range hits {
		if !hit {
			return false, nil
		}
	}
	return true, nil
}

type stagePrefix struct {
	promptPrefix
	owner, dir string
	expires    time.Time
	inputBytes int64
}

// Each stage retains one private disk snapshot. Keeping the corresponding
// prefill input records also preserves the requester's existing failover path.
type prefixCache struct {
	mu      sync.Mutex
	dir     string
	entry   *stagePrefix
	timer   *time.Timer
	scratch *artifact.StageScratch
	sized   bool
}

func (c *prefixCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.entry = nil
	_ = os.RemoveAll(c.dir)
}

func (c *prefixCache) current(owner string) *stagePrefix {
	if c.entry != nil && time.Now().After(c.entry.expires) {
		_ = os.RemoveAll(c.entry.dir)
		c.entry = nil
	}
	if c.entry == nil || c.entry.owner != owner {
		return nil
	}
	return c.entry
}

func (c *prefixCache) offer(owner string) *promptPrefix {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.current(owner); entry != nil {
		prefix := entry.promptPrefix
		return &prefix
	}
	return nil
}

func (session *stageSession) prefixIPC(message frame) (frame, error) {
	_ = session.local.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(session.local, message, nil); err != nil {
		return frame{}, err
	}
	reply, _, err := readFrameLimit(session.local, 0)
	return reply, err
}

func (session *stageSession) prefixFile(message frame) (bool, error) {
	reply, err := session.prefixIPC(message)
	if err != nil {
		return false, err
	}
	switch reply.Kind {
	case "prefix_ready":
		return true, nil
	case "prefix_miss":
		return false, nil
	default:
		return false, errors.New("unexpected worker prompt cache response")
	}
}

func copyPrefixInputs(src *os.File, path string) error {
	size, err := src.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, io.NewSectionReader(src, 0, size))
	return errors.Join(copyErr, dst.Close())
}

func (c *prefixCache) save(session *stageSession, prefix promptPrefix, rank int, stateBytes int64) (bool, error) {
	if session.contextLease == nil || session.contextPosition != prefix.Tokens {
		return false, nil
	}
	dir, err := os.MkdirTemp(c.dir, "entry-")
	if err != nil {
		return false, nil
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dir)
		}
	}()
	prefix.Session = session.id
	entry := &stagePrefix{promptPrefix: prefix, owner: session.requester, dir: dir, expires: time.Now().Add(prefixTTL)}
	if rank != 0 {
		if session.inputLog == nil || session.inputTokens != prefix.Tokens {
			return false, nil
		}
		if err := copyPrefixInputs(session.inputLog, filepath.Join(dir, "inputs")); err != nil {
			return false, nil
		}
		entry.inputBytes = session.inputBytes
	}
	path := filepath.Join(dir, "state.safetensors")
	ready, err := session.prefixFile(frame{Kind: "prefix_save", Text: path, Position: prefix.Tokens, ArtifactBytes: stateBytes})
	if err != nil || !ready {
		return ready, err
	}
	if info, err := os.Stat(path); err != nil || info.Size() > stateBytes+prefixFileOverhead {
		return false, nil
	}
	if c.entry != nil {
		_ = os.RemoveAll(c.entry.dir)
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.entry, published = entry, true
	c.timer = time.AfterFunc(time.Until(entry.expires), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entry == entry {
			c.entry = nil
			_ = os.RemoveAll(entry.dir)
		}
	})
	return true, nil
}

func (c *prefixCache) load(session *stageSession, prefix promptPrefix, rank int) (bool, error) {
	entry := c.current(session.requester)
	if entry == nil || entry.promptPrefix != prefix || session.contextLease == nil ||
		session.contextPosition != 0 || prefix.Tokens >= session.contextLimit {
		return false, nil
	}
	if rank != 0 {
		if session.inputLog == nil || session.inputTokens != 0 {
			return false, nil
		}
		from, err := os.Open(filepath.Join(entry.dir, "inputs"))
		if err != nil {
			return false, nil
		}
		_, copyErr := io.Copy(session.inputLog, from)
		_ = from.Close()
		if copyErr != nil {
			_ = session.inputLog.Truncate(0)
			_, _ = session.inputLog.Seek(0, 0)
			return false, nil
		}
	}
	ready, err := session.prefixFile(frame{Kind: "prefix_load", Text: filepath.Join(entry.dir, "state.safetensors"), Position: prefix.Tokens})
	if ready {
		session.contextPosition = prefix.Tokens
		if rank != 0 {
			session.inputTokens, session.inputBytes = prefix.Tokens, entry.inputBytes
		}
	} else if rank != 0 {
		_ = session.inputLog.Truncate(0)
		_, _ = session.inputLog.Seek(0, 0)
	}
	return ready, err
}

func (s *stageServer) prefixCommand(session *stageSession, stream stageStream, message frame, payload []byte) error {
	if s.prefixes == nil || session.requester == "" || len(payload) != 0 || message.Prefix == nil || !message.Prefix.valid() {
		return errors.New("invalid stage prompt cache command")
	}
	c := s.prefixes
	c.mu.Lock()
	defer c.mu.Unlock()
	session.workerIO.Lock()
	defer session.workerIO.Unlock()
	session.inputMu.Lock()
	defer session.inputMu.Unlock()
	prefix := *message.Prefix
	save := message.Kind == "prefix_save"
	stateBytes := int64(legacyPrefixBytes)
	var needed int64
	if save {
		if c.sized {
			reply, err := session.prefixIPC(frame{Kind: "prefix_size", Position: prefix.Tokens})
			if err != nil {
				return err
			}
			stateBytes = reply.ArtifactBytes
			if reply.Kind != "prefix_size" || stateBytes <= 0 || stateBytes > math.MaxInt64-prefixFileOverhead-session.inputBytes {
				return writePrefixResult(stream, false)
			}
		}
		needed = stateBytes + prefixFileOverhead + session.inputBytes
	} else if c.entry != nil && s.info.Rank != 0 {
		needed = c.entry.inputBytes
	}
	var ready bool
	run := func() error {
		var err error
		if save {
			ready, err = c.save(session, prefix, s.info.Rank, stateBytes)
		} else {
			ready, err = c.load(session, prefix, s.info.Rank)
		}
		return err
	}
	var err error
	if c.scratch != nil {
		err = c.scratch.Write(needed, run)
	} else {
		err = run()
	}
	if errors.Is(err, artifact.ErrCacheFull) {
		err = nil
	}
	if err != nil {
		return err
	}
	return writePrefixResult(stream, ready)
}

func writePrefixResult(stream stageStream, ready bool) error {
	kind := "prefix_miss"
	if ready {
		kind = "prefix_ready"
	}
	_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
	return writeFrame(stream, frame{Kind: kind}, nil)
}
