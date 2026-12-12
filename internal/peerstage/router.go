package peerstage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"mlx-inference-mesh/internal/checkpoint"
	"mlx-inference-mesh/internal/inference"
)

// Router coordinates a request across a statically configured route.
type Router struct {
	model          string
	candidates     [][]string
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
	return &Router{model: model, candidates: candidates, credentials: credentials,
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

func (r *Router) reserve(ctx context.Context, request inference.Request, expected []stageInfo) (*route, error) {
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	session := hex.EncodeToString(key[:])
	p := &route{links: make([]*link, len(r.candidates)), stages: make([]stageInfo, len(r.candidates))}
	settings := request
	settings.Messages = nil
	next := ""
	// Reserve from the egress backwards so a stage always gets its actual next address.
	for index := len(r.candidates) - 1; index >= 0; index-- {
		var lastErr error
		for _, address := range r.candidates[index] {
			peer, info, err := r.reservePeer(ctx, address, frame{
				Kind: "reserve", Session: session, Next: next, Generation: &settings,
			})
			if err != nil {
				lastErr = err
				continue
			}
			if info.Rank != index || info.Model != r.model ||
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

func (p *route) prefill(request inference.Request) (int, frame, error) {
	first := p.links[0]
	first.deadline()
	if err := writeFrame(first.stream, frame{Kind: "tokenize", Messages: request.Messages}, nil); err != nil {
		return 0, frame{}, err
	}
	prompt, _, err := expectFrame(first.stream, "tokens")
	if err != nil {
		return 0, frame{}, err
	}
	length := len(prompt.Tokens)
	if length == 0 || length+request.MaxTokens > p.stages[0].ContextLimit {
		return 0, frame{}, errors.New("prompt and requested output exceed the stage route's context limit")
	}
	for offset := 0; offset < length-1; offset += maxChunk {
		end := min(offset+maxChunk, length-1)
		if _, err := p.step(prompt.Tokens[offset:end], false, nil); err != nil {
			return 0, frame{}, err
		}
	}
	result, err := p.step(prompt.Tokens[length-1:], true, nil)
	return length, result, err
}

func (p *route) step(tokens []int, sample bool, forced *int) (frame, error) {
	first, last := p.links[0], p.links[len(p.links)-1]
	first.deadline()
	last.deadline()
	if err := writeFrame(first.stream, frame{Kind: "forward", Tokens: tokens, Count: len(tokens), Sample: sample, ForcedToken: forced}, nil); err != nil {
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
	p, err := r.reserve(ctx, request, nil)
	if err != nil {
		return err
	}
	defer func() { p.close() }()
	position, next, err := p.prefill(request)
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
		for rank, peer := range p.links {
			if err := downloadSnapshot(peer, snapshotPath(dir, rank), p.stages[rank], position, next.Token, lease.Touch); err != nil {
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
		next, err = p.step([]int{next.Token}, true, nil)
		if err == nil {
			continue
		}
		if recovered || lease == nil || !lease.Touch() || ctx.Err() != nil {
			return err
		}
		p.close()
		replacement, err := r.restore(ctx, request, p.stages, dir, position, delivered, lease)
		if err != nil {
			return err
		}
		p = replacement
		recovered = true
		next, err = p.step([]int{delivered[len(delivered)-1]}, true, nil)
		if err != nil {
			return err
		}
	}
	return errors.New("egress exceeded the requested token limit")
}

func (r *Router) restore(ctx context.Context, request inference.Request, expected []stageInfo,
	dir string, position int, delivered []int, lease *checkpoint.Lease) (*route, error) {
	log.Printf("restoring QUIC route from %d-token prefill checkpoint (%d emitted tokens)", position, len(delivered))
	var p *route
	var err error
	// Healthy stages may still be releasing the old control streams.
	for attempt := 0; attempt < 4; attempt++ {
		p, err = r.reserve(ctx, request, expected)
		if err == nil || !errors.Is(err, inference.ErrBusy) {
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
		if err := uploadSnapshot(peer, snapshotPath(dir, rank), position, lease.Touch); err != nil {
			p.close()
			return nil, fmt.Errorf("restore stage %d checkpoint: %w", rank, err)
		}
	}
	// The egress restores the first token's detokenizer state from its snapshot.
	for i := 1; i < len(delivered); i++ {
		if _, err := p.step([]int{delivered[i-1]}, true, &delivered[i]); err != nil {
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
			part.ContextLimit != first.ContextLimit || part.Layers != first.Layers || part.Model != model ||
			part.CacheBytesPerToken <= 0 {
			return fmt.Errorf("incompatible stage %d for model %s", index, model)
		}
		end = part.End
	}
	if end != first.Layers {
		return errors.New("stage route does not cover all model layers")
	}
	return nil
}
