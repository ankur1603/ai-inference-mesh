package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const maxTensorRanges = 64
const mergeRangeGap = 64 << 10
const minimumRangeSavings = 1 << 20

type byteRange struct{ start, end int64 } // End is exclusive.

type tensorRange struct {
	name string
	hubTensor
}

type shardRanges struct {
	header   []byte
	tensors  []tensorRange
	requests []byteRange
	download int64
	size     int64
}

func validPackedTensor(tensor hubTensor, size int64) bool {
	width := int64(0)
	switch tensor.DType {
	case "BOOL", "I8", "U8":
		width = 1
	case "I16", "U16", "F16", "BF16":
		width = 2
	case "I32", "U32", "F32":
		width = 4
	case "I64", "U64", "F64":
		width = 8
	default:
		return false
	}
	if tensor.Shape == nil {
		return false
	}
	for _, dimension := range tensor.Shape {
		if dimension <= 0 || width > size/dimension {
			return false
		}
		width *= dimension
	}
	return width == size
}

// Strict plans coalesce adjacent tensors only. Adaptive plans may bridge gaps.
func (p HubPlan) rangesForShard(rank int, file File) (shardRanges, bool) {
	stage := p.Stages[rank]
	if p.Version != HubRangeVersion || !isWeight(file.Name) {
		return shardRanges{}, false
	}
	var plan shardRanges
	for name, shard := range stage.Tensors {
		if shard != file.Name {
			continue
		}
		tensor, ok := stage.Ranges[name]
		if !ok || len(tensor.Offsets) != 2 || tensor.Offsets[0] < 8 ||
			tensor.Offsets[1] <= tensor.Offsets[0] || tensor.Offsets[1] > file.Size ||
			!validPackedTensor(tensor, tensor.Offsets[1]-tensor.Offsets[0]) {
			return shardRanges{}, false
		}
		plan.tensors = append(plan.tensors, tensorRange{name, tensor})
	}
	if len(plan.tensors) == 0 {
		return shardRanges{}, false
	}
	slices.SortFunc(plan.tensors, func(a, b tensorRange) int {
		switch {
		case a.Offsets[0] < b.Offsets[0]:
			return -1
		case a.Offsets[0] > b.Offsets[0]:
			return 1
		default:
			return 0
		}
	})
	header := make(map[string]hubTensor, len(plan.tensors))
	var offset int64
	for _, item := range plan.tensors {
		start, end := item.Offsets[0], item.Offsets[1]
		last := len(plan.requests) - 1
		if last >= 0 && start < plan.requests[last].end {
			return shardRanges{}, false
		}
		if last >= 0 && (start == plan.requests[last].end || p.Adaptive && start-plan.requests[last].end <= mergeRangeGap) {
			plan.requests[last].end = end
		} else {
			plan.requests = append(plan.requests, byteRange{start, end})
		}
		size := end - start
		header[item.name] = hubTensor{DType: item.DType, Shape: item.Shape, Offsets: []int64{offset, offset + size}}
		offset += size
	}
	for _, req := range plan.requests {
		plan.download += req.end - req.start
	}
	if p.Adaptive && (len(plan.requests) > maxTensorRanges || file.Size-plan.download < max(minimumRangeSavings, file.Size/4)) {
		return shardRanges{}, false
	}
	encoded, err := json.Marshal(header)
	if err != nil {
		return shardRanges{}, false
	}
	if n := len(encoded) % 8; n != 0 {
		encoded = append(encoded, bytes.Repeat([]byte{' '}, 8-n)...)
	}
	plan.header = binary.LittleEndian.AppendUint64(nil, uint64(len(encoded)))
	plan.header = append(plan.header, encoded...)
	plan.size = int64(len(plan.header)) + offset
	if plan.size > file.Size {
		return shardRanges{}, false
	}
	return plan, true
}

func openHubRange(ctx context.Context, address string, from, to, total int64) (io.ReadCloser, error) {
	req, err := artifactRequest(ctx, address)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	req.Header.Set("Accept-Encoding", "identity")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	want := fmt.Sprintf("bytes %d-%d/%d", from, to, total)
	encoding := res.Header.Get("Content-Encoding")
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Range") != want ||
		(encoding != "" && encoding != "identity") || (res.ContentLength >= 0 && res.ContentLength != to-from+1) {
		res.Body.Close()
		return nil, fmt.Errorf("Hub origin did not serve the requested byte range (HTTP %d)", res.StatusCode)
	}
	return res.Body, nil
}

type rangeProgress struct {
	ctx         context.Context
	transferred int64
}

func (p *rangeProgress) Write(data []byte) (int, error) {
	p.transferred += int64(len(data))
	return (progressWriter{p.ctx}).Write(data)
}

func downloadShardRanges(ctx context.Context, address, dir string, file File, plan shardRanges) (File, int64, error) {
	path := filepath.Join(dir, file.Name)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return File{}, 0, err
	}
	installed := false
	defer func() {
		if !installed {
			out.Close()
			os.Remove(path)
		}
	}()

	hash := sha256.New()
	dst := io.MultiWriter(out, hash)
	if _, err := dst.Write(plan.header); err != nil {
		return File{}, 0, err
	}
	progress := &rangeProgress{ctx: ctx}
	nextTensor := 0
	for _, block := range plan.requests {
		request, cancel := context.WithTimeout(ctx, 30*time.Minute)
		body, err := openHubRange(request, address, block.start, block.end-1, file.Size)
		if err == nil {
			nextTensor, err = copyTensorRanges(dst, io.TeeReader(body, progress), block, plan.tensors, nextTensor)
			body.Close()
		}
		cancel()
		if err != nil {
			return File{}, progress.transferred, err
		}
	}
	if nextTensor != len(plan.tensors) {
		return File{}, progress.transferred, errors.New("incomplete stage weight slice")
	}
	if err := out.Close(); err != nil {
		return File{}, progress.transferred, err
	}
	installed = true
	return File{Name: file.Name, Size: plan.size, Hash: hex.EncodeToString(hash.Sum(nil))}, progress.transferred, nil
}

func copyTensorRanges(dst io.Writer, src io.Reader, block byteRange, tensors []tensorRange, next int) (int, error) {
	position := block.start
	for next < len(tensors) && tensors[next].Offsets[0] < block.end {
		start, end := tensors[next].Offsets[0], tensors[next].Offsets[1]
		if _, err := io.CopyN(io.Discard, src, start-position); err != nil {
			return next, err
		}
		if _, err := io.CopyN(dst, src, end-start); err != nil {
			return next, err
		}
		next++
		position = end
	}
	var extra [1]byte
	if n, err := io.ReadFull(src, extra[:]); position != block.end || n != 0 || err != io.EOF {
		return next, errors.New("unexpected bytes after the requested tensor range")
	}
	return next, nil
}
