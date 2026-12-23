package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/telemetry"
)

const (
	resumeMetadata  = ".verified-ranges"
	resumeChunkSize = 32 << 20
)

// Strict requests contain only selected tensor bytes. Splitting a contiguous
// request lets us commit progress even when an individual tensor is large.
func strictChunks(plan shardRanges) []byteRange {
	var chunks []byteRange
	for _, block := range plan.requests {
		for start := block.start; start < block.end; {
			end := start + min(int64(resumeChunkSize), block.end-start)
			chunks = append(chunks, byteRange{start, end})
			start = end
		}
	}
	return chunks
}

type strictShard struct {
	file                   File
	path, journal, address string
	header                 []byte
	chunks                 []byteRange
	identity               [sha256.Size]byte
	done                   int
	reused                 int64
}

func newStrictShard(base, root, dir string, file File, plan shardRanges) (*strictShard, error) {
	address, err := url.JoinPath(base, url.PathEscape(file.Name))
	if err != nil {
		return nil, err
	}
	s := &strictShard{file: file, path: filepath.Join(dir, file.Name),
		journal: filepath.Join(root, resumeMetadata, file.Name+".sha256"), address: address,
		header: plan.header, chunks: strictChunks(plan)}
	// Include the pinned revision, the source shard and the exact destination
	// layout. Format and chunk size changes invalidate incompatible journals.
	s.identity = sha256.Sum256(fmt.Appendf(nil, "mesh-strict-ranges-v1\n%s\n%s\n%d\n%x\n%v",
		address, file.Hash, file.Size, sha256.Sum256(plan.header), s.chunks))
	return s, nil
}

func openPartial(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid partial artifact file %q", filepath.Base(path))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
}

// restore checks the saved prefix against the chunk journal. Data written
// before an interrupted checksum commit, or data after corruption, is dropped.
func (s *strictShard) restore(ctx context.Context) error {
	out, err := openPartial(s.path)
	if err != nil {
		return err
	}
	defer out.Close()
	journal, err := openPartial(s.journal)
	if err != nil {
		return err
	}
	defer journal.Close()
	var identity [sha256.Size]byte
	header := make([]byte, len(s.header))
	_, journalErr := io.ReadFull(journal, identity[:])
	_, headerErr := io.ReadFull(out, header)
	if journalErr == nil && headerErr == nil && identity == s.identity && bytes.Equal(header, s.header) {
		for _, block := range s.chunks {
			if err := ctx.Err(); err != nil {
				return err
			}
			var saved [sha256.Size]byte
			if _, err := io.ReadFull(journal, saved[:]); err != nil {
				break
			}
			hash := sha256.New()
			size := block.end - block.start
			if _, err := io.CopyN(hash, out, size); err != nil || !bytes.Equal(saved[:], hash.Sum(nil)) {
				break
			}
			s.done++
			s.reused += size
		}
	} else {
		if _, err := out.WriteAt(s.header, 0); err != nil {
			return err
		}
		if _, err := journal.WriteAt(s.identity[:], 0); err != nil {
			return err
		}
	}
	if err := out.Truncate(int64(len(s.header)) + s.reused); err != nil {
		return err
	}
	return journal.Truncate(int64(s.done+1) * sha256.Size)
}

func (s *strictShard) download(ctx context.Context, expected *int64) (File, error) {
	out, err := os.OpenFile(s.path, os.O_WRONLY, 0600)
	if err != nil {
		return File{}, err
	}
	defer out.Close()
	journal, err := os.OpenFile(s.journal, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return File{}, err
	}
	defer journal.Close()
	position := int64(len(s.header)) + s.reused
	progress := &rangeProgress{ctx: ctx}
	for _, block := range s.chunks[s.done:] {
		before := progress.transferred
		sum, err := s.fetchChunk(ctx, out, progress, position, block)
		var diskError *os.PathError
		if err != nil && ctx.Err() == nil && !errors.As(err, &diskError) {
			telemetry.ArtifactEvent(ctx, "range_failure")
			*expected += progress.transferred - before
			if budgetErr := checkDownload(ctx, *expected); budgetErr != nil {
				return File{}, budgetErr
			}
			telemetry.ArtifactExpected(ctx, *expected)
			telemetry.ArtifactEvent(ctx, "retry")
			sum, err = s.fetchChunk(ctx, out, progress, position, block)
		}
		if err != nil {
			telemetry.ArtifactEvent(ctx, "range_failure")
			return File{}, fmt.Errorf("strict range download of %s failed: %w", s.file.Name, err)
		}
		// Persist data before its checksum so a durable checkpoint never
		// claims bytes that were left in the filesystem buffers.
		if err := out.Sync(); err != nil {
			return File{}, err
		}
		if _, err := journal.Write(sum); err != nil {
			return File{}, err
		}
		if err := journal.Sync(); err != nil {
			return File{}, err
		}
		position += block.end - block.start
	}
	if err := out.Close(); err != nil {
		return File{}, err
	}
	record, err := fileRecord(filepath.Dir(s.path), s.file.Name)
	if err == nil && record.Size != position {
		return File{}, errors.New("resumed stage weight slice has the wrong size")
	}
	return record, err
}

func (s *strictShard) fetchChunk(ctx context.Context, out *os.File, progress *rangeProgress, position int64, block byteRange) ([]byte, error) {
	if _, err := out.Seek(position, io.SeekStart); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	body, err := openHubRange(ctx, s.address, block.start, block.end-1, s.file.Size)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	hash := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(out, hash), io.TeeReader(body, progress), block.end-block.start); err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := io.ReadFull(body, extra[:]); n != 0 || err != io.EOF {
		return nil, errors.New("unexpected bytes after the requested tensor range")
	}
	return hash.Sum(nil), nil
}

func (p HubPlan) downloadStrictStage(ctx context.Context, root, dir string, rank int, files []File, estimated int64) ([]File, error) {
	if err := ensurePrivateDirectory(filepath.Join(root, resumeMetadata)); err != nil {
		return nil, err
	}
	base := hubURL(p.Repo, "resolve", p.Revision)
	shards := make(map[string]*strictShard)
	cached := make(map[string]bool)
	var reused int64
	for _, file := range files {
		if plan, ok := p.rangesForShard(rank, file); ok {
			shard, err := newStrictShard(base, root, dir, file, plan)
			if err != nil {
				return nil, err
			}
			if err := shard.restore(ctx); err != nil {
				return nil, err
			}
			shards[file.Name] = shard
			reused += shard.reused
			continue
		}
		if isWeight(file.Name) {
			return nil, fmt.Errorf("strict download refused whole shard %s", file.Name)
		}
		path := filepath.Join(dir, file.Name)
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == file.Size {
			if got, err := fileRecord(dir, file.Name); err == nil && got == file {
				cached[file.Name] = true
				reused += file.Size
			}
		}
	}
	expected := estimated - reused
	if err := checkDownload(ctx, expected); err != nil {
		return nil, err
	}
	telemetry.ArtifactExpected(ctx, expected)
	if reused > 0 {
		telemetry.ArtifactResume(ctx, reused)
		telemetry.ArtifactEvent(ctx, "resume")
		log.Printf("stage %d resuming with %d verified bytes and %d bytes left to download", rank, reused, expected)
	} else {
		log.Printf("downloading approximately %d bytes from %s for stage %d", expected, p.Repo, rank)
	}
	installed := make([]File, 0, len(files))
	for _, file := range files {
		if shard := shards[file.Name]; shard != nil {
			record, err := shard.download(ctx, &expected)
			if err != nil {
				return nil, err
			}
			installed = append(installed, record)
			continue
		}
		if !cached[file.Name] {
			if err := os.Remove(filepath.Join(dir, file.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			if err := download(ctx, base, dir, file); err != nil {
				return nil, err
			}
		}
		installed = append(installed, file)
	}
	return installed, nil
}
