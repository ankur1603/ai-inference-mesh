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
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/checkpoint"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

// Router coordinates a request across an ordered set of provider candidates.
type Router struct {
	model             string
	bundle            string
	candidates        func(context.Context) ([][]string, error)
	refresh           StageLookup
	credentials       Credentials
	checkpointRoot    string
	checkpointTTL     time.Duration
	checkpointScratch *artifact.StageScratch
}

var requestorCheckpoints = semaphore.NewWeighted(maxRouteCheckpoint)

// WithCheckpointScratch accounts for recovery files in the worker cache.
func (r *Router) WithCheckpointScratch(scratch *artifact.StageScratch) *Router {
	r.checkpointScratch = scratch
	return r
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
	links        []*link
	stages       []stageInfo
	addresses    []string
	prefixChunks bool
	cachedTokens int
	prefixOffers int
	prefixSave   string
}

func (p *route) close() {
	for _, peer := range p.links {
		if peer != nil {
			peer.close()
		}
	}
}

func (r *Router) reserve(ctx context.Context, request inference.Request, recovery *routeRecovery, seed int64) (_ *route, err error) {
	ctx, finish := telemetry.Start(ctx, "route.reserve", telemetry.String("model", r.model))
	defer func() { finish(err) }()
	lookupCtx, lookupDone := telemetry.Start(ctx, "route.lookup")
	candidates, err := r.candidates(lookupCtx)
	lookupDone(err, telemetry.Int("stages", len(candidates)))
	if err != nil {
		return nil, err
	}
	candidates = slices.Clone(candidates)
	if recovery != nil && recovery.refreshRank >= 0 {
		rank := recovery.refreshRank
		if !recovery.lookedUp {
			if rank > 0 {
				// Ask the upstream worker from the interrupted route first.
				previous := recovery.previous.addresses[rank-1]
				if !recovery.excluded[previous] {
					candidates[rank-1] = nextAddresses([]string{previous}, candidates[rank-1])
				}
			}
			recovery.alternates = r.findAlternates(ctx, candidates, rank)
			recovery.lookedUp = true
		}
		candidates[rank] = nextAddresses(recovery.alternates, candidates[rank])
	}
	p, err := r.reserveCandidates(ctx, request, recovery, seed, candidates, nil)
	if err == nil || recovery != nil || ctx.Err() != nil {
		return p, err
	}
	var layout *invalidRouteLayout
	var failure *stageReservationError
	if !errors.As(err, &layout) &&
		!(errors.As(err, &failure) && slices.ContainsFunc(candidates, func(addrs []string) bool { return len(addrs) > 1 })) {
		return p, err
	}
	// Keep the healthy route fast. Use the status planner when a route
	// reservation failed and there may be a compatible alternative.
	return r.reserveCompatible(ctx, request, seed, candidates, err)
}

type invalidRouteLayout struct{ error }

type stageReservationError struct {
	rank int
	err  error
}

func (e *stageReservationError) Error() string {
	return fmt.Sprintf("reserve stage %d: %v", e.rank, e.err)
}
func (e *stageReservationError) Unwrap() error { return e.err }

func (r *Router) reserveCompatible(ctx context.Context, request inference.Request, seed int64, candidates [][]string, initial error) (*route, error) {
	stages := make([]StageAvailability, len(candidates))
	query := StatusQuery{Model: r.model, Bundle: r.bundle, Stages: len(candidates)}
	var probes errgroup.Group
	probes.SetLimit(8)
	for rank, addresses := range candidates {
		stages[rank].Peers = make([]PeerAvailability, len(addresses))
		for i, address := range addresses {
			probes.Go(func() error {
				stages[rank].Peers[i] = probePeer(ctx, r.credentials, query, rank, address, false)
				return nil
			})
		}
	}
	_ = probes.Wait()
	failed := make(map[string]bool)
	ready := func(peer PeerAvailability) bool { return peer.State == readyState && !failed[peer.Address] }
	for ctx.Err() == nil {
		path := compatibleRoute(r.model, stages, ready)
		if path == nil {
			if compatibleRoute(r.model, stages, func(peer PeerAvailability) bool {
				return ready(peer) || (peer.State == busyState && !failed[peer.Address])
			}) != nil {
				return nil, errors.Join(inference.ErrBusy, initial)
			}
			break
		}
		addresses := make([][]string, len(path))
		expected := make([]stageInfo, len(path))
		for rank, peer := range path {
			addresses[rank] = []string{peer.Address}
			expected[rank] = peer.stage
		}
		p, err := r.reserveCandidates(ctx, request, nil, seed, addresses, expected)
		if err == nil {
			return p, nil
		}
		initial = err
		var failure *stageReservationError
		if !errors.As(err, &failure) || failed[path[failure.rank].Address] {
			break
		}
		failed[path[failure.rank].Address] = true
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, initial
}

func (r *Router) reserveCandidates(ctx context.Context, request inference.Request, recovery *routeRecovery,
	seed int64, candidates [][]string, expected []stageInfo) (*route, error) {
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	session := hex.EncodeToString(key[:])
	p := &route{links: make([]*link, len(candidates)), stages: make([]stageInfo, len(candidates)),
		addresses: make([]string, len(candidates))}
	settings := request
	settings.Messages = nil
	var preference routePreference
	if r.bundle != "" && recovery == nil && expected == nil {
		preference = preferStageRoutes(candidates, r.credentials.routeTimings.recent(time.Now()))
	}
	next := ""
	// Reserve from the egress backwards so a stage always gets its actual next address.
	for index := len(candidates) - 1; index >= 0; index-- {
		var lastErr error
		addresses := preference.order(index, candidates[index], next)
		lookedUp := expected != nil || (recovery != nil && recovery.refreshRank == index)
		if recovery != nil {
			addresses = recovery.candidates(index, addresses)
		}
		find := func() {
			alternates := r.findAlternates(ctx, candidates, index)
			lookedUp = true
			candidates[index] = nextAddresses(alternates, candidates[index])
			if recovery != nil {
				alternates = recovery.candidates(index, alternates)
			}
			addresses = nextAddresses(alternates, addresses)
		}
		attempted := make(map[string]bool, len(addresses))
		busy := false
		for ctx.Err() == nil {
			if len(addresses) == 0 {
				if lookedUp || r.bundle == "" {
					break
				}
				find()
				continue
			}
			address := addresses[0]
			addresses = addresses[1:]
			if attempted[address] {
				continue
			}
			attempted[address] = true
			peerCtx, peerDone := telemetry.Start(ctx, "peer.reserve", telemetry.String("peer", address),
				telemetry.Int("rank", index))
			peer, info, err := r.reservePeer(peerCtx, address, frame{
				Kind: "reserve", Session: session, Next: next, Generation: &settings, Seed: seed, DynamicContext: true,
			})
			if err != nil {
				peerDone(err)
				lastErr = err
				if errors.Is(err, inference.ErrBusy) {
					busy = true
					if !lookedUp && r.bundle != "" {
						find()
					}
				}
				continue
			}
			if info.Rank != index || info.Model != r.model || (r.bundle != "" && info.Bundle != r.bundle) ||
				(expected != nil && info != expected[index]) ||
				(recovery != nil && !sameStageLayout(info, recovery.previous.stages[index])) {
				releaseRoute([]*link{peer})
				peer.close()
				lastErr = fmt.Errorf("peer %s has an incompatible identity for stage %d", address, index)
				peerDone(lastErr)
				continue
			}
			peerDone(nil)
			if busy || (recovery != nil && recovery.previous.addresses[index] != address) {
				telemetry.Event(ctx, "route.redirected", telemetry.Int("rank", index), telemetry.String("peer", address))
			}
			p.links[index], p.stages[index], p.addresses[index] = peer, info, address
			next = address
			break
		}
		if p.links[index] == nil {
			releaseRoute(p.links)
			p.close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if busy && !errors.Is(lastErr, inference.ErrBusy) {
				lastErr = errors.Join(inference.ErrBusy, lastErr)
			} else if !busy {
				lastErr = errors.Join(inference.ErrUnavailable, lastErr)
			}
			return nil, &stageReservationError{rank: index, err: lastErr}
		}
	}
	if err := validateRoute(r.model, p.stages); err != nil {
		releaseRoute(p.links)
		p.close()
		return nil, &invalidRouteLayout{err}
	}
	for rank := 1; rank < len(p.links); rank++ {
		link := p.links[rank]
		link.deadline()
		err := writeFrame(link.stream, frame{Kind: "bind_upstream", Upstream: p.links[rank-1].identity}, nil)
		if err == nil {
			_, _, err = expectFrame(link.stream, "bound")
		}
		if err != nil {
			releaseRoute(p.links)
			p.close()
			return nil, &stageReservationError{rank: rank, err: err}
		}
	}
	return p, nil
}

func nextAddresses(preferred, previous []string) []string {
	merged := slices.Clone(preferred)
	for _, address := range previous {
		if !slices.Contains(merged, address) {
			merged = append(merged, address)
		}
	}
	return merged
}

func (r *Router) reservePeer(ctx context.Context, address string, request frame) (*link, stageInfo, error) {
	peer, err := r.credentials.connect(ctx, address, "reserve")
	if err != nil {
		return nil, stageInfo{}, err
	}
	peer.deadline()
	request.Telemetry = telemetry.Peer(ctx)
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
	peer.pipelined = ready.Pipelined
	peer.dynamicContext = ready.DynamicContext
	peer.prefix = ready.Prefix
	return peer, *ready.Stage, nil
}

// Use the same chunk boundaries for saved prefixes, prefill and recovery.
func routePrefillChunks(tokens []int, start int, prefixChunks bool) iter.Seq[[]int] {
	return func(yield func([]int) bool) {
		if start >= len(tokens) {
			return
		}
		for offset := start; offset < len(tokens)-1; {
			size := maxChunk
			if prefixChunks && offset < maxPrefix {
				size = prefixStride
			}
			end := min(offset+size, len(tokens)-1)
			if !yield(tokens[offset:end]) {
				return
			}
			offset = end
		}
		yield(tokens[len(tokens)-1:])
	}
}

func (p *route) supportsPipeline() bool {
	for _, peer := range p.links {
		if !peer.pipelined {
			return false
		}
	}
	return len(p.links) > 1
}

func (p *route) prefill(request inference.Request) ([]int, frame, error) {
	return p.prefillWithCache(request, true)
}

func (p *route) prefillWithCache(request inference.Request, useCache bool) ([]int, frame, error) {
	p.prefixChunks = false
	p.cachedTokens = 0
	p.prefixOffers = 0
	p.prefixSave = "skipped"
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
	if err := p.prepareContext(length, request.MaxTokens); err != nil {
		return prompt.Tokens, frame{}, err
	}
	var result frame
	pipeline := p.supportsPipeline()
	p.prefixChunks = useCache && !slices.ContainsFunc(p.stages, func(stage stageInfo) bool { return !stage.PrefixCache })
	saveAt := 0
	if p.prefixChunks {
		for _, link := range p.links {
			if link.prefix != nil {
				p.prefixOffers++
			}
		}
		saveAt = min((length-1)/prefixStride*prefixStride, maxPrefix)
		if prefix := p.matchPrefix(prompt.Tokens); prefix != nil {
			loaded, err := p.prefixOperation("prefix_load", *prefix)
			if err != nil {
				return nil, frame{}, errors.Join(errPrefixMiss, err)
			}
			if !loaded {
				return nil, frame{}, errPrefixMiss
			}
			p.cachedTokens = prefix.Tokens
		}
	}
	position := p.cachedTokens
	for chunk := range routePrefillChunks(prompt.Tokens, position, p.prefixChunks) {
		position += len(chunk)
		// Snapshot only after every stage has finished the prefix. The last
		// token is also a barrier and always goes through the sampler.
		save := position == saveAt
		result, err = p.sendStep(frame{Kind: "forward", Tokens: chunk, Count: len(chunk), Sample: position == length, Prefill: true, Pipelined: pipeline && position < length && !save})
		if err != nil {
			return nil, frame{}, err
		}
		if save {
			saved, err := p.prefixOperation("prefix_save", prefixFor(prompt.Tokens[:position]))
			if err != nil {
				return nil, frame{}, errors.Join(errPrefixMiss, err)
			}
			p.prefixSave = "miss"
			if saved {
				p.prefixSave = "saved"
			}
		}
	}
	return prompt.Tokens, result, nil
}

func (p *route) prepareContext(prompt, output int) error {
	limitingRank := 0
	for rank, stage := range p.stages {
		if stage.ContextLimit < p.stages[limitingRank].ContextLimit {
			limitingRank = rank
		}
	}
	limit := p.stages[limitingRank].ContextLimit
	if prompt == 0 {
		return errors.New("stage tokenizer returned an empty prompt")
	}
	if prompt+output > limit {
		overflow := &inference.ContextLengthError{
			PromptTokens: prompt, CompletionTokens: output, Limit: limit,
		}
		// A fixed-context peer can have a smaller window than another
		// replica serving the same signed stage.
		if !p.links[limitingRank].dynamicContext {
			return &failedStage{rank: limitingRank, cause: overflow}
		}
		return overflow
	}
	for rank, link := range p.links {
		if !link.dynamicContext {
			continue
		}
		link.deadline()
		if err := writeFrame(link.stream, frame{Kind: "prepare_context", Count: prompt + output}, nil); err != nil {
			return stageTransportFailure(rank, err)
		}
		if _, _, err := expectFrame(link.stream, "context_ready"); err != nil {
			if errors.Is(err, inference.ErrContextCapacity) {
				return &failedStage{rank: rank, cause: err}
			}
			return stageTransportFailure(rank, err)
		}
	}
	return nil
}

func (p *route) step(tokens []int, sample bool, forced *int, prefill bool) (frame, error) {
	return p.sendStep(frame{Kind: "forward", Tokens: tokens, Count: len(tokens), Sample: sample, ForcedToken: forced, Prefill: prefill})
}

func (p *route) sendStep(message frame) (frame, error) {
	first, last := p.links[0], p.links[len(p.links)-1]
	first.deadline()
	last.deadline()
	if err := writeFrame(first.stream, message, nil); err != nil {
		return frame{}, stageTransportFailure(0, err)
	}
	if ack, _, err := expectFrame(first.stream, "ack"); err != nil {
		if rank, ok := reportedFailedRank(ack, 0, len(p.links)); ok {
			return frame{}, &failedStage{rank: rank, cause: err}
		}
		return frame{}, stageTransportFailure(0, err)
	}
	if message.Pipelined {
		return frame{}, nil
	}
	result, _, err := expectFrame(last.stream, "result")
	return result, stageTransportFailure(len(p.links)-1, err)
}

func (r *Router) Generate(ctx context.Context, request inference.Request, emit func(inference.Event) error) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, finish := telemetry.Start(ctx, "route.generate", telemetry.String("model", r.model))
	defer func() { finish(err) }()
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
	_, prefillDone := telemetry.Start(ctx, "route.prefill")
	tokens, next, err := p.prefill(request)
	prefixRetried := errors.Is(err, errPrefixMiss)
	if prefixRetried {
		// Cache I/O can fail or an entry can change after reservation. Some
		// stages may have loaded it already, so start on a fresh route.
		releaseRoute(p.links)
		p.close()
		replacement, reserveErr := r.reserve(ctx, request, nil, seed)
		if reserveErr == nil {
			p = replacement
			tokens, next, err = p.prefillWithCache(request, false)
		} else {
			err = reserveErr
		}
	}
	var failed *failedStage
	excluded := make(map[string]bool)
	for attempt := 0; attempt < 3 && err != nil && ctx.Err() == nil && errors.As(err, &failed); attempt++ {
		var contextLimit *inference.ContextLengthError
		budgetFailure := errors.Is(err, inference.ErrContextCapacity) || errors.As(err, &contextLimit)
		if attempt > 0 && !budgetFailure {
			break
		}
		// No tokens have reached the client. Restart prefill on the replacement
		// route so no worker skips or duplicates part of the prompt.
		recovery := p.recovery(ctx, err)
		for address := range recovery.excluded {
			excluded[address] = true
		}
		for address := range excluded {
			recovery.excluded[address] = true
		}
		releaseRoute(p.links)
		p.close()
		replacement, reserveErr := r.reserve(ctx, request, recovery, seed)
		if reserveErr != nil {
			if !budgetFailure || !errors.Is(reserveErr, inference.ErrUnavailable) {
				err = reserveErr
			}
			break
		}
		p = replacement
		tokens, next, err = p.prefillWithCache(request, false)
	}
	position := len(tokens)
	prefillDetails := []telemetry.Attr{
		telemetry.Int("prompt_tokens", position),
		telemetry.Int("requested_output_tokens", request.MaxTokens),
		telemetry.Int("cached_prompt_tokens", p.cachedTokens),
		telemetry.String("prefix_cache_enabled", fmt.Sprint(p.prefixChunks)),
		telemetry.Int("prefix_cache_offers", p.prefixOffers),
		telemetry.String("prefix_cache_save", p.prefixSave),
		telemetry.String("prefix_cache_retried", fmt.Sprint(prefixRetried)),
		telemetry.String("pipeline_supported", fmt.Sprint(p.supportsPipeline())),
	}
	var overflow *inference.ContextLengthError
	if errors.As(err, &overflow) {
		prefillDetails[0] = telemetry.Int("prompt_tokens", overflow.PromptTokens)
		prefillDetails = append(prefillDetails, telemetry.Int("context_limit", overflow.Limit))
	}
	prefillDone(err, prefillDetails...)
	if err != nil {
		if overflow != nil {
			// No generation started. Return reservation slots to both workers
			// before responding, as for a completed request.
			releaseRoute(p.links)
		}
		return err
	}

	var lease *checkpoint.Lease
	var dir string
	budget := checkpointBudget(p.stages, position)
	if next.Event != nil && next.Event.FinishReason == "" && r.checkpointRoot != "" && budget > 0 && requestorCheckpoints.TryAcquire(budget) {
		save := func() error {
			path, err := os.MkdirTemp(r.checkpointRoot, "session-")
			if err != nil {
				return fmt.Errorf("create requestor checkpoint: %w", err)
			}
			dir = path
			lease = checkpoint.NewLease(dir, r.checkpointTTL)
			return saveRouteCheckpoint(ctx, p, dir, tokens, lease)
		}
		var saveErr error
		if r.checkpointScratch != nil {
			saveErr = r.checkpointScratch.Write(budget, save)
		} else {
			saveErr = save()
		}
		if saveErr == nil {
			defer requestorCheckpoints.Release(budget)
			defer lease.Close()
		} else {
			requestorCheckpoints.Release(budget)
			if lease != nil {
				lease.Close()
				dir, lease = "", nil
			}
			if !errors.Is(saveErr, errCheckpointUnavailable) && !errors.Is(saveErr, artifact.ErrCacheFull) {
				return saveErr
			}
		}
	}

	delivered := make([]int, 0, request.MaxTokens)
	recovered := false
	var firstOutput, lastOutput, recoveryStarted time.Time
	outputs := 0
	defer func() { telemetry.DecodeAverage(ctx, firstOutput, lastOutput, outputs) }()
	for index := 0; index < request.MaxTokens; index++ {
		if next.Event == nil || next.Event.CompletionTokens != index+1 {
			return errors.New("egress returned an invalid token event")
		}
		next.Event.PromptTokens = position
		next.Event.CachedPromptTokens = p.cachedTokens
		token := next.Token
		next.Event.TokenID = &token
		if err := emit(*next.Event); err != nil {
			return err
		}
		lastOutput = time.Now()
		if !recoveryStarted.IsZero() {
			telemetry.RecoveryGap(ctx, lastOutput.Sub(recoveryStarted))
			recoveryStarted = time.Time{}
		}
		if outputs == 0 {
			firstOutput = lastOutput
		}
		outputs++
		if next.Event.FinishReason != "" {
			releaseRouteWithTiming(p.links, func(rank int, transfer *telemetry.PrefillTransfer) {
				if !recovered && rank+1 < len(p.addresses) {
					r.credentials.routeTimings.record(stageHop{p.addresses[rank], p.addresses[rank+1]}, transfer, time.Now())
				}
			})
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
		telemetry.Event(ctx, "route.interrupted", telemetry.Int("emitted_tokens", len(delivered)))
		if recovered || lease == nil || !lease.Touch() || ctx.Err() != nil {
			return err
		}
		recoveryStarted = lastOutput
		recovery := p.recovery(ctx, err)
		p.close()
		replacement, err := r.restore(ctx, request, recovery, dir, position, delivered, lease, seed)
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

func (r *Router) restore(ctx context.Context, request inference.Request, recovery *routeRecovery,
	dir string, position int, delivered []int, lease *checkpoint.Lease, seed int64) (_ *route, err error) {
	ctx, finish := telemetry.Start(ctx, "checkpoint.restore", telemetry.Int("position", position),
		telemetry.Int("emitted_tokens", len(delivered)))
	defer func() { finish(err) }()
	log.Printf("restoring QUIC route from %d-token prefill checkpoint (%d emitted tokens)", position, len(delivered))
	var p *route
	// Healthy stages may still be releasing the old control streams.
	for attempt := 0; attempt < 4; attempt++ {
		p, err = r.reserve(ctx, request, recovery, seed)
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
	if err := p.prepareContext(position, request.MaxTokens); err != nil {
		releaseRoute(p.links)
		p.close()
		return nil, err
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
	releaseRouteWithTiming(peers, nil)
}

func releaseRouteWithTiming(peers []*link, observe func(int, *telemetry.PrefillTransfer)) {
	deadline := time.Now().Add(2 * time.Second)
	for _, peer := range peers {
		if peer == nil {
			continue
		}
		_ = peer.stream.SetDeadline(deadline)
		_ = writeFrame(peer.stream, frame{Kind: "release"}, nil)
	}
	for rank, peer := range peers {
		if peer == nil {
			continue
		}
		released, _, err := expectFrame(peer.stream, "released")
		if err == nil && observe != nil {
			observe(rank, released.PrefillTransfer)
		}
	}
}

func validateRoute(model string, parts []stageInfo) error {
	first := parts[0]
	end := 0
	for index, part := range parts {
		if !compatibleStage(model, first, part, index, len(parts), end) {
			return fmt.Errorf("incompatible stage %d for model %s", index, model)
		}
		end = part.End
	}
	if end != first.Layers {
		return errors.New("stage route does not cover all model layers")
	}
	return nil
}

func compatibleStage(model string, first, part stageInfo, rank, stages, start int) bool {
	return part.Rank == rank && part.Stages == stages && part.Start == start && part.End > start &&
		part.End <= part.Layers && part.Bundle != "" && part.Bundle == first.Bundle &&
		part.Config != "" && part.Config == first.Config && part.Hidden > 0 && part.Hidden == first.Hidden &&
		part.ContextLimit > 0 && part.Layers == first.Layers &&
		part.Model == model
}

func sameStageLayout(a, b stageInfo) bool {
	a.ContextLimit = b.ContextLimit
	return a == b
}
