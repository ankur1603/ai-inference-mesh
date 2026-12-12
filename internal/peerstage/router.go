package peerstage

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"mlx-inference-mesh/internal/checkpoint"
	"mlx-inference-mesh/internal/inference"
)

// Router coordinates a request across an ordered set of provider candidates.
type Router struct {
	model          string
	bundle         string
	candidates     func(context.Context) ([][]string, error)
	credentials    Credentials
	checkpointRoot string
	checkpointTTL  time.Duration
}

func NewRouter(model string, slots []string, credentials Credentials, checkpointRoot string, checkpointTTL time.Duration) (*Router, error) {
	if len(slots) < 2 {
		return nil, errors.New("a peer route needs at least two stage slots")
	}
	seen := make(map[string]bool)
	candidates := make([][]string, len(slots))
	for i, slot := range slots {
		for _, value := range strings.Split(slot, "|") {
			address := strings.TrimSpace(value)
			host, port, err := net.SplitHostPort(address)
			if err != nil || host == "" || port == "" || seen[address] {
				return nil, fmt.Errorf("invalid or repeated stage address %q", address)
			}
			candidates[i] = append(candidates[i], address)
			seen[address] = true
		}
	}
	return &Router{model: model, candidates: func(context.Context) ([][]string, error) {
		return candidates, nil
	}, credentials: credentials,
		checkpointRoot: checkpointRoot, checkpointTTL: checkpointTTL}, nil
}

type route struct {
	links  []*link
	stages []stageInfo
}

func (p *route) close() {
	for _, peer := range p.links {
		if peer != nil {
			peer.close()
		}
	}
}

func (r *Router) reserve(ctx context.Context, request inference.Request, expected []stageInfo, seed int64) (*route, error) {
	candidates, err := r.candidates(ctx)
	if err != nil {
		return nil, err
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	session := hex.EncodeToString(key[:])
	p := &route{links: make([]*link, len(candidates)), stages: make([]stageInfo, len(candidates))}
	settings := request
	settings.Messages = nil
	next := ""
	// Reserve from the egress backwards so a stage always gets its actual next address.
	for index := len(candidates) - 1; index >= 0; index-- {
		var lastErr error
		for _, address := range candidates[index] {
			peer, info, err := r.reservePeer(ctx, address, frame{
				Kind: "reserve", Session: session, Next: next, Generation: &settings, Seed: seed,
			})
			if err != nil {
				lastErr = err
				continue
			}
			if info.Rank != index || info.Model != r.model || (r.bundle != "" && info.Bundle != r.bundle) ||
				(expected != nil && info != expected[index]) {
				peer.close()
				lastErr = fmt.Errorf("peer %s has an incompatible identity for stage %d", address, index)
				continue
			}
			p.links[index], p.stages[index] = peer, info
			next = address
			break
		}
		if p.links[index] == nil {
			p.close()
			if r.bundle != "" && !errors.Is(lastErr, inference.ErrBusy) {
				lastErr = errors.Join(inference.ErrUnavailable, lastErr)
			}
			return nil, fmt.Errorf("reserve stage %d: %w", index, lastErr)
		}
	}
	if err := validateRoute(r.model, p.stages); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (r *Router) reservePeer(ctx context.Context, address string, request frame) (*link, stageInfo, error) {
	peer, err := r.credentials.connect(ctx, address)
	if err != nil {
		return nil, stageInfo{}, err
	}
	peer.deadline()
	if err := writeFrame(peer.stream, request, nil); err != nil {
		peer.close()
		return nil, stageInfo{}, err
	}
	ready, _, err := expectFrame(peer.stream, "reserved")
	if err != nil || ready.Stage == nil {
		peer.close()
		if err == nil {
			err = errors.New("stage peer omitted its identity")
		}
		return nil, stageInfo{}, err
	}
	return peer, *ready.Stage, nil
}

// Use the same chunk boundaries for the initial prefill and its replay.
func prefillChunks(tokens []int) iter.Seq[[]int] {
	return func(yield func([]int) bool) {
		if len(tokens) == 0 {
			return
		}
		for offset := 0; offset < len(tokens)-1; offset += maxChunk {
			end := min(offset+maxChunk, len(tokens)-1)
			if !yield(tokens[offset:end]) {
				return
			}
		}
		yield(tokens[len(tokens)-1:])
	}
}

func (p *route) prefill(request inference.Request) ([]int, frame, error) {
	first := p.links[0]
	first.deadline()
	if err := writeFrame(first.stream, frame{Kind: "tokenize", Messages: request.Messages}, nil); err != nil {
		return nil, frame{}, err
	}
	prompt, _, err := expectFrame(first.stream, "tokens")
	if err != nil {
		return nil, frame{}, err
	}
	length := len(prompt.Tokens)
	if length == 0 || length+request.MaxTokens > p.stages[0].ContextLimit {
		return nil, frame{}, errors.New("prompt and requested output exceed the stage route's context limit")
	}
	var result frame
	position := 0
	for chunk := range prefillChunks(prompt.Tokens) {
		position += len(chunk)
		result, err = p.step(chunk, position == length, nil, true)
		if err != nil {
			return nil, frame{}, err
		}
	}
	return prompt.Tokens, result, nil
}

func (p *route) step(tokens []int, sample bool, forced *int, prefill bool) (frame, error) {
	first, last := p.links[0], p.links[len(p.links)-1]
	first.deadline()
	last.deadline()
	if err := writeFrame(first.stream, frame{Kind: "forward", Tokens: tokens, Count: len(tokens), Sample: sample, ForcedToken: forced, Prefill: prefill}, nil); err != nil {
		return frame{}, err
	}
	if _, _, err := expectFrame(first.stream, "ack"); err != nil {
		return frame{}, err
	}
	result, _, err := expectFrame(last.stream, "result")
	return result, err
}

func (r *Router) Generate(ctx context.Context, request inference.Request, emit func(inference.Event) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	seed := int64(binary.LittleEndian.Uint32(random[:]) & 0x7fffffff)
	p, err := r.reserve(ctx, request, nil, seed)
	if err != nil {
		return err
	}
	defer func() { p.close() }()
	tokens, next, err := p.prefill(request)
	position := len(tokens)
	if err != nil {
		return err
	}

	var lease *checkpoint.Lease
	var dir string
	if next.Event != nil && next.Event.FinishReason == "" && r.checkpointRoot != "" {
		dir, err = os.MkdirTemp(r.checkpointRoot, "session-")
		if err != nil {
			return fmt.Errorf("create requestor checkpoint: %w", err)
		}
		lease = checkpoint.NewLease(dir, r.checkpointTTL)
		defer lease.Close()
		if err := writeTokenInputs(snapshotPath(dir, 0), tokens); err != nil {
			return fmt.Errorf("save prompt token checkpoint: %w", err)
		}
		for rank, peer := range p.links[1:] {
			rank++
			if err := downloadSnapshot(peer, snapshotPath(dir, rank), p.stages[rank], position, lease.Touch); err != nil {
				return fmt.Errorf("save stage %d checkpoint: %w", rank, err)
			}
			lease.Touch()
		}
	}

	delivered := make([]int, 0, request.MaxTokens)
	recovered := false
	for index := 0; index < request.MaxTokens; index++ {
		if next.Event == nil || next.Event.CompletionTokens != index+1 {
			return errors.New("egress returned an invalid token event")
		}
		next.Event.PromptTokens = position
		token := next.Token
		next.Event.TokenID = &token
		if err := emit(*next.Event); err != nil {
			return err
		}
		if next.Event.FinishReason != "" {
			releaseRoute(p.links)
			return nil
		}
		delivered = append(delivered, next.Token)
		if lease != nil {
			lease.Touch()
		}
		next, err = p.step([]int{next.Token}, true, nil, false)
		if err == nil {
			continue
		}
		if recovered || lease == nil || !lease.Touch() || ctx.Err() != nil {
			return err
		}
		p.close()
		replacement, err := r.restore(ctx, request, p.stages, dir, position, delivered, lease, seed)
		if err != nil {
			return err
		}
		p = replacement
		recovered = true
		next, err = p.step([]int{delivered[len(delivered)-1]}, true, nil, false)
		if err != nil {
			return err
		}
	}
	return errors.New("egress exceeded the requested token limit")
}

func (r *Router) restore(ctx context.Context, request inference.Request, expected []stageInfo,
	dir string, position int, delivered []int, lease *checkpoint.Lease, seed int64) (*route, error) {
	log.Printf("restoring QUIC route from %d-token prefill checkpoint (%d emitted tokens)", position, len(delivered))
	var p *route
	var err error
	// Healthy stages may still be releasing the old control streams.
	for attempt := 0; attempt < 4; attempt++ {
		p, err = r.reserve(ctx, request, expected, seed)
		if err == nil || (!errors.Is(err, inference.ErrBusy) && !errors.Is(err, inference.ErrUnavailable)) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, fmt.Errorf("reserve replacement route: %w", err)
	}
	for rank, peer := range p.links {
		if !lease.Touch() {
			p.close()
			return nil, errors.New("requestor checkpoint expired during recovery")
		}
		if err := replaySnapshot(peer, snapshotPath(dir, rank), p.stages[rank], position, delivered[0], lease.Touch); err != nil {
			p.close()
			return nil, fmt.Errorf("restore stage %d checkpoint: %w", rank, err)
		}
	}
	// The egress restores the first token's detokenizer state from its snapshot.
	for i := 1; i < len(delivered); i++ {
		if _, err := p.step([]int{delivered[i-1]}, true, &delivered[i], false); err != nil {
			p.close()
			return nil, fmt.Errorf("replay emitted tokens: %w", err)
		}
	}
	return p, nil
}

// Acknowledge release quickly so a following request can reuse the stages.
func releaseRoute(peers []*link) {
	deadline := time.Now().Add(2 * time.Second)
	for _, peer := range peers {
		_ = peer.stream.SetDeadline(deadline)
		_ = writeFrame(peer.stream, frame{Kind: "release"}, nil)
	}
	for _, peer := range peers {
		_, _, _ = expectFrame(peer.stream, "released")
	}
}

func validateRoute(model string, parts []stageInfo) error {
	first := parts[0]
	end := 0
	for index, part := range parts {
		if part.Rank != index || part.Stages != len(parts) || part.Start != end || part.End <= part.Start ||
			part.Bundle == "" || part.Bundle != first.Bundle || part.Config == "" || part.Config != first.Config ||
			part.Hidden <= 0 || part.Hidden != first.Hidden || part.ContextLimit <= 0 ||
			part.ContextLimit != first.ContextLimit || part.Layers != first.Layers || part.Model != model {
			return fmt.Errorf("incompatible stage %d for model %s", index, model)
		}
		end = part.End
	}
	if end != first.Layers {
		return errors.New("stage route does not cover all model layers")
	}
	return nil
}
