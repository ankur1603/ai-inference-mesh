package peerstage

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/localworker"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
)

type stageServer struct {
	info            stageInfo
	identity        PeerIdentity
	scratchDir      string
	dialWorker      func(context.Context) (net.Conn, error)
	credentials     Credentials
	mu              sync.Mutex
	active          map[string]*stageSession
	limit           int
	drained         chan struct{}
	lastActive      time.Time
	workerEnd       bool
	lookup          StageLookup
	lifetime        context.Context
	nextLookup      singleflight.Group
	admission       ContextAdmission
	onUse           func()
	onSingleRequest func(bool)
	prefixes        *prefixCache
}

// ContextAdmission holds each reservation until the runtime releases the cache.
// Retain keeps reservations without a cleanup acknowledgement until runtime exit.
type ContextAdmission struct {
	Reserve     func(context.Context, int) (io.Closer, error)
	Retain      func(io.Closer)
	ManagedDisk bool
	Scratch     *artifact.StageScratch
}

type stageSession struct {
	scratch            *artifact.StageScratch
	requester          string
	id                 string
	ctx                context.Context
	local              net.Conn
	control            stageStream
	next               string
	attached           bool
	workerIO           sync.Mutex
	inputMu            sync.Mutex
	inputLog           *os.File
	inputTokens        int
	stats              *telemetry.WorkerStats
	rebuilt            int
	upstream           string
	inputBytes         int64
	checkpointTooLarge bool
	dynamicContext     bool
	contextLimit       int
	contextPosition    int
	contextLease       io.Closer
	used               atomic.Bool
}

// Registration describes a stage only after its worker and listener are ready.
type Registration struct {
	Model     string
	Bundle    string
	Rank      int
	Address   string
	Drain     func() <-chan struct{}
	IdleFor   func() time.Duration
	DrainIdle func(time.Duration) bool
}

// Serve exposes the verified local stage to authenticated peers.
func Serve(ctx context.Context, address, socket, model string, slots int, credentials Credentials, identity PeerIdentity,
	lookup StageLookup, admission ContextAdmission, onUse func(), ready func(Registration) error) error {
	return serveWorker(ctx, address, filepath.Dir(socket), model, slots, credentials, identity,
		lookup, admission, onUse, ready, func(ctx context.Context) (net.Conn, error) {
			return localworker.DialStage(ctx, socket)
		}, nil, nil)
}

func serveWorker(ctx context.Context, address, scratchDir, model string, slots int, credentials Credentials, identity PeerIdentity,
	lookup StageLookup, admission ContextAdmission, onUse func(), ready func(Registration) error,
	dialWorker func(context.Context) (net.Conn, error), validate func(stageInfo) error, onSingleRequest func(bool)) error {
	if admission.Reserve != nil && admission.Retain == nil {
		return errors.New("context admission needs runtime cleanup tracking")
	}
	info, workerSlots, err := readWorkerInfo(ctx, dialWorker)
	if err != nil {
		return fmt.Errorf("get local stage: %w", err)
	}
	if validate != nil {
		if err := validate(info); err != nil {
			return err
		}
	}
	info.Model = model
	server := &stageServer{info: info, scratchDir: scratchDir, dialWorker: dialWorker, credentials: credentials, identity: identity,
		lookup: lookup, lifetime: ctx, admission: admission, onUse: onUse,
		onSingleRequest: onSingleRequest,
		active:          make(map[string]*stageSession), limit: max(1, min(slots, workerSlots)), workerEnd: workerSlots > 0, lastActive: time.Now()}
	if admission.Scratch != nil {
		scratchDir = admission.Scratch.Dir
	}
	server.info.PrefixCache = false
	server.info.PrefixSizing = false // Snapshot sizing is private to the local worker.
	if info.PrefixCache && admission.Reserve != nil && (!admission.ManagedDisk || admission.Scratch != nil) {
		if dir, err := os.MkdirTemp(scratchDir, "prompt-prefix-"); err == nil {
			server.prefixes = &prefixCache{dir: dir, scratch: admission.Scratch, sized: info.PrefixSizing}
			defer server.prefixes.close()
			server.info.PrefixCache = true
		}
	}
	publish := func(address string) error {
		if ready != nil {
			if err := ready(Registration{Model: model, Bundle: info.Bundle, Rank: info.Rank, Address: address, Drain: server.drain,
				IdleFor: server.idleFor, DrainIdle: server.drainIdle}); err != nil {
				return err
			}
		}
		log.Printf("stage %d of %d serving %s layers [%d, %d) on QUIC %s",
			info.Rank, info.Stages, model, info.Start, info.End, address)
		log.Printf("stage %d of %d admits up to %d concurrent sessions", info.Rank, info.Stages, server.limit)
		return nil
	}
	return credentials.serveStageStreams(ctx, address, publish, server.handle)
}

func (s *stageServer) idleFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained != nil || len(s.active) != 0 {
		return 0
	}
	return time.Since(s.lastActive)
}

func (s *stageServer) drainIdle(minimum time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained != nil || len(s.active) != 0 || time.Since(s.lastActive) < minimum {
		return false
	}
	s.drained = make(chan struct{})
	close(s.drained)
	return true
}

func (s *stageServer) drain() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained == nil {
		s.drained = make(chan struct{})
		if len(s.active) == 0 {
			close(s.drained)
		}
	}
	return s.drained
}

func (s *stageServer) admit(session *stageSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained != nil || len(s.active) >= s.limit {
		return inference.ErrBusy
	}
	if s.active[session.id] != nil {
		return errors.New("duplicate stage reservation")
	}
	s.active[session.id] = session
	if s.onSingleRequest != nil {
		// Close admission while the only reservation is still active.
		s.drained = make(chan struct{})
	}
	return nil
}

func (s *stageServer) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[id] == nil {
		return
	}
	delete(s.active, id)
	s.lastActive = time.Now()
	if len(s.active) == 0 && s.drained != nil {
		close(s.drained)
	}
}

func readWorkerInfo(ctx context.Context, dialWorker func(context.Context) (net.Conn, error)) (stageInfo, int, error) {
	conn, err := dialWorker(ctx)
	if err != nil {
		return stageInfo{}, 0, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(conn, frame{Kind: "info"}, nil); err != nil {
		return stageInfo{}, 0, err
	}
	info, _, err := expectFrame(conn, "info")
	if err != nil {
		return stageInfo{}, 0, err
	}
	if info.Stage == nil || info.Stage.Stages < 2 || info.Stage.Rank < 0 ||
		info.Stage.Rank >= info.Stage.Stages || info.Stage.Hidden <= 0 {
		return stageInfo{}, 0, errors.New("worker did not report a valid stage identity")
	}
	return *info.Stage, info.SessionLimit, nil
}

func (s *stageServer) handle(ctx context.Context, stream stageStream) {
	_ = stream.SetReadDeadline(time.Now().Add(operationTimeout))
	initial, payload, err := readFrameBounds(stream, controlHeader, 0)
	if err == nil && len(payload) != 0 {
		err = errors.New("unexpected initial payload")
	}
	if err == nil {
		switch initial.Kind {
		case "reserve":
			released := frame{Kind: "released"}
			var admitted, used bool
			err = s.observeSession(ctx, stream, initial, &released, &admitted, &used)
			if err == nil && ctx.Err() == nil {
				_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
				err = writeFrame(stream, released, nil)
			}
			if admitted && s.onSingleRequest != nil {
				s.onSingleRequest(used && err == nil && ctx.Err() == nil)
			}
		case attachActivation:
			err = s.attach(ctx, stream, initial.Session)
		case "find_next":
			err = s.findNext(ctx, stream, initial)
		case "status":
			s.mu.Lock()
			active := len(s.active)
			busy := s.drained != nil || active >= s.limit
			s.mu.Unlock()
			_ = stream.SetWriteDeadline(time.Now().Add(2 * time.Second))
			err = writeFrame(stream, frame{Kind: "info", Stage: &s.info, Busy: busy, Peer: &s.identity,
				DynamicContext: s.admission.Reserve != nil,
				ActiveSessions: active, SessionLimit: s.limit}, nil)
		default:
			err = errors.New("unknown peer operation")
		}
	}
	if err != nil {
		_ = stream.SetWriteDeadline(time.Now().Add(2 * time.Second))
		var peer *failedStage
		failure := frame{Kind: "error", Error: "stage operation failed"}
		if errors.As(err, &peer) {
			failure.FailedRank = &peer.rank
		}
		if errors.Is(err, inference.ErrBusy) {
			failure.Kind, failure.Error = "busy", ""
		} else if errors.Is(err, inference.ErrContextCapacity) {
			failure.Kind, failure.Error = "context_capacity", ""
		} else {
			log.Printf("stage %d: %v", s.info.Rank, err)
		}
		_ = writeFrame(stream, failure, nil)
	}
}

func (s *stageServer) observeSession(ctx context.Context, stream stageStream, request frame, released *frame, admitted, used *bool) (err error) {
	ctx, cancel := context.WithCancel(telemetry.Receive(ctx, request.Telemetry))
	defer cancel()
	ctx, finish := telemetry.Start(ctx, "worker.session", telemetry.Int("rank", s.info.Rank),
		telemetry.String("model", s.info.Model))
	// Record session only after validating it. The trace carries the request
	// ID independently of the worker's reservation ID.
	defer func() { finish(err) }()
	return s.control(ctx, stream, request, released, admitted, used)
}

func validSessionID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *stageServer) control(ctx context.Context, stream stageStream, request frame, released *frame, admitted, used *bool) (err error) {
	if !validSessionID(request.Session) || request.Generation == nil ||
		request.Generation.MaxTokens < 1 || request.Generation.MaxTokens > 4096 ||
		request.Generation.Temperature < 0 || request.Generation.Temperature > 2 ||
		request.Generation.TopP <= 0 || request.Generation.TopP > 1 || request.Seed < 0 || request.Seed > 0x7fffffff ||
		(request.Next == "") != (s.info.Rank == s.info.Stages-1) {
		return errors.New("invalid stage reservation")
	}
	stageCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	session := &stageSession{
		id: request.Session, ctx: stageCtx, control: stream, next: request.Next, stats: telemetry.StageStats(ctx, s.info.Model, s.info.Bundle, s.info.Rank),
		dynamicContext: s.admission.Reserve != nil, requester: authenticatedPeer(ctx), scratch: s.admission.Scratch,
	}
	if err := s.admit(session); err != nil {
		return err
	}
	*admitted = true
	if session.next != "" {
		go s.credentials.warm(stageCtx, session.next)
	}
	defer func() {
		session.stats.Report(err)
		*used = session.used.Load()
		if *used && s.onUse != nil {
			s.onUse()
		}
		if err == nil {
			released.PrefillTransfer = session.stats.PrefillTransfer()
		}
		runtimeReleased := session.local == nil
		if s.workerEnd && session.local != nil && (err == nil || session.contextLease != nil) && session.workerIO.TryLock() {
			// Release runtime state before making this reservation available again.
			_ = session.local.SetDeadline(time.Now().Add(time.Second))
			if writeFrame(session.local, frame{Kind: "end"}, nil) == nil {
				_, _, endErr := expectFrame(session.local, "ended")
				runtimeReleased = endErr == nil
			}
			session.workerIO.Unlock()
		}
		cancel()
		session.inputMu.Lock()
		session.removeInputLog()
		session.inputMu.Unlock()
		if session.local != nil {
			_ = session.local.Close()
		}
		if session.contextLease != nil {
			if runtimeReleased {
				_ = session.contextLease.Close()
			} else {
				s.admission.Retain(session.contextLease)
			}
		}
		s.release(session.id)
	}()

	info := s.info
	dynamic := request.DynamicContext && session.dynamicContext
	if session.dynamicContext && !dynamic {
		// Old requesters do not announce their token budget.
		info.ContextLimit = min(info.ContextLimit, placement.ContextTokens)
		if err := s.reserveContext(session, info.ContextLimit); err != nil {
			return err
		}
	}
	local, err := s.dialWorker(stageCtx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	session.local = local
	s.mu.Unlock()
	if s.info.Rank != 0 {
		session.inputMu.Lock()
		dir := s.scratchDir
		if session.scratch != nil {
			dir = session.scratch.Dir
		}
		if !s.admission.ManagedDisk || session.scratch != nil {
			session.inputLog, err = os.CreateTemp(dir, "prefill-inputs-")
		}
		session.checkpointTooLarge = session.inputLog == nil
		session.inputMu.Unlock()
	}
	stop := context.AfterFunc(stageCtx, func() {
		_ = local.Close()
		_ = stream.SetReadDeadline(time.Now())
	})
	defer stop()
	_ = local.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(local, frame{Kind: "begin", Generation: request.Generation, Seed: request.Seed}, nil); err != nil {
		return err
	}
	if _, _, err := expectFrame(local, "ready"); err != nil {
		return err
	}
	var prefix *promptPrefix
	info.PrefixCache = info.PrefixCache && dynamic && session.requester != ""
	if info.PrefixCache {
		prefix = s.prefixes.offer(session.requester)
	}
	if err := writeFrame(stream, frame{Kind: "reserved", Stage: &info, Pipelined: true, DynamicContext: dynamic, Prefix: prefix}, nil); err != nil {
		return err
	}
	if s.info.Rank == 0 {
		return s.drive(session, stream, true)
	}
	// Non-ingress stages read activations on the previous stage's data stream.
	// The control stream stays open for the lifetime of the reservation.
	for {
		_ = stream.SetReadDeadline(time.Time{})
		message, payload, err := readFrame(stream)
		if stageCtx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if message.Kind == "release" && len(payload) == 0 {
			return nil
		}
		if err := s.checkpointCommand(session, stream, message, payload); err != nil {
			return err
		}
	}
}

func (session *stageSession) removeInputLog() {
	if session.inputLog == nil {
		return
	}
	_ = session.inputLog.Close()
	_ = os.Remove(session.inputLog.Name())
	session.inputLog = nil
}

func (session *stageSession) captureInput(count int, raw []byte) error {
	session.inputMu.Lock()
	defer session.inputMu.Unlock()
	if session.checkpointTooLarge {
		return nil
	}
	if session.inputLog == nil {
		return errors.New("stage input log is closed")
	}
	body, packed := packActivation(raw)
	const inputRecordOverhead = 256
	if int64(len(body))+inputRecordOverhead > maxCheckpoint-session.inputBytes {
		session.checkpointTooLarge = true
		session.removeInputLog()
		return nil
	}
	write := func() error {
		return writeFrame(session.inputLog, frame{Kind: "input", Count: count, Packed: packed}, body)
	}
	var err error
	if session.scratch != nil {
		err = session.scratch.Write(int64(len(body))+inputRecordOverhead, write)
	} else {
		err = write()
	}
	if err != nil {
		session.checkpointTooLarge = true
		session.removeInputLog()
		return nil
	}
	session.inputTokens += count
	session.inputBytes += int64(len(body)) + inputRecordOverhead
	return nil
}

func (session *stageSession) sendInputs(stream stageStream, position int) error {
	session.inputMu.Lock()
	defer session.inputMu.Unlock()
	if session.checkpointTooLarge {
		_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
		return writeFrame(stream, frame{Kind: "checkpoint_unavailable"}, nil)
	}
	if session.inputLog == nil || position != session.inputTokens {
		return errors.New("stage input log does not cover the prompt")
	}
	if _, err := session.inputLog.Seek(0, 0); err != nil {
		return err
	}
	buf := make([]byte, checkpointChunk)
	for {
		size, err := session.inputLog.Read(buf)
		if size > 0 {
			_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(stream, frame{Kind: "checkpoint_data"}, buf[:size]); err != nil {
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
	session.removeInputLog()
	_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
	return writeFrame(stream, frame{Kind: "checkpoint_done"}, nil)
}

func (s *stageServer) checkpointCommand(session *stageSession, stream stageStream, message frame, payload []byte) error {
	switch message.Kind {
	case "prefix_save", "prefix_load":
		return s.prefixCommand(session, stream, message, payload)
	case "prepare_context":
		if len(payload) != 0 || !session.dynamicContext {
			return errors.New("unexpected context reservation")
		}
		if err := s.reserveContext(session, message.Count); err != nil {
			return err
		}
		return writeFrame(stream, frame{Kind: "context_ready"}, nil)
	case "bind_upstream":
		s.mu.Lock()
		if s.info.Rank == 0 || session.upstream != "" || session.attached || len(payload) != 0 || !validPeerFingerprint(message.Upstream) {
			s.mu.Unlock()
			return errors.New("invalid upstream binding")
		}
		session.upstream = message.Upstream
		s.mu.Unlock()
		return writeFrame(stream, frame{Kind: "bound"}, nil)
	case "snapshot":
		if len(payload) != 0 || s.info.maxSnapshot(message.Position) == 0 {
			return errors.New("invalid checkpoint request")
		}
		return session.sendInputs(stream, message.Position)
	case "rebuild":
		if message.Count < 1 || message.Count > maxChunk || message.Count > s.info.ContextLimit-session.rebuilt {
			return errors.New("invalid replay input length")
		}
		step := frame{Kind: "forward", Count: message.Count}
		if s.info.Rank == 0 {
			if message.Packed || len(payload) != message.Count*4 {
				return errors.New("invalid prompt token checkpoint")
			}
			step.Tokens = make([]int, message.Count)
			for i := range step.Tokens {
				step.Tokens[i] = int(binary.LittleEndian.Uint32(payload[i*4:]))
			}
			payload = nil
		} else {
			var err error
			payload, err = decodePeerActivation(message, payload, s.info.Hidden)
			if err != nil {
				return err
			}
		}
		kind := "activation"
		if session.next == "" {
			kind = "result"
		}
		if _, _, err := session.forward(step, payload, kind, "rebuild"); err != nil {
			return err
		}
		session.rebuilt += message.Count
		_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
		return writeFrame(stream, frame{Kind: "rebuilt"}, nil)
	case "resume":
		if session.next != "" || len(payload) != 0 || message.Position <= 0 || message.Position != session.rebuilt {
			return errors.New("cannot resume an incomplete egress checkpoint")
		}
		if _, _, err := session.forward(message, nil, "restored", ""); err != nil {
			return err
		}
		_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
		return writeFrame(stream, frame{Kind: "restored"}, nil)
	default:
		return errors.New("unexpected stage control message")
	}
}

func (s *stageServer) reserveContext(session *stageSession, tokens int) error {
	session.workerIO.Lock()
	defer session.workerIO.Unlock()
	if session.contextLease != nil || tokens < 1 || tokens > s.info.ContextLimit {
		return errors.New("invalid or repeated context reservation")
	}
	lease, err := s.admission.Reserve(session.ctx, tokens)
	if errors.Is(err, placement.ErrCapacity) {
		return inference.ErrContextCapacity
	}
	if err != nil {
		return err
	}
	session.contextLimit, session.contextLease = tokens, lease
	return nil
}

func (s *stageServer) attach(ctx context.Context, stream stageStream, id string) error {
	s.mu.Lock()
	session := s.active[id]
	if s.info.Rank == 0 || session == nil || session.local == nil || session.attached ||
		session.upstream == "" || session.upstream != authenticatedPeer(ctx) {
		s.mu.Unlock()
		return errors.New("no matching stage reservation")
	}
	session.attached = true
	s.mu.Unlock()
	stop := context.AfterFunc(session.ctx, func() {
		_ = stream.SetReadDeadline(time.Now())
		_ = stream.SetWriteDeadline(time.Now())
	})
	defer stop()
	if err := writeFrame(stream, frame{Kind: activationAttached, PrefillDeflate: true}, nil); err != nil {
		return err
	}
	return s.drive(session, stream, false)
}

func (s *stageServer) drive(session *stageSession, upstream stageStream, ingress bool) error {
	var downstream *link
	var downstreamPrefillDeflate bool
	defer func() {
		if downstream != nil {
			downstream.close()
		}
	}()
	for {
		// The session context governs idle time between steps, including checkpoint transfers.
		_ = upstream.SetReadDeadline(time.Time{})
		message, payload, err := readFrame(upstream)
		if err != nil {
			if session.ctx.Err() != nil {
				return nil
			}
			return err
		}
		if ingress && message.Kind == "release" && len(payload) == 0 {
			return nil
		}
		if ingress && (message.Kind == "rebuild" || message.Kind == "prepare_context" ||
			message.Kind == "prefix_save" || message.Kind == "prefix_load") {
			if err := s.checkpointCommand(session, upstream, message, payload); err != nil {
				return err
			}
			continue
		}
		if ingress && message.Kind == "tokenize" && len(payload) == 0 {
			_ = session.local.SetDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(session.local, message, nil); err != nil {
				return err
			}
			tokens, _, err := expectFrame(session.local, "tokens")
			if err != nil {
				return err
			}
			_ = upstream.SetWriteDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(upstream, tokens, nil); err != nil {
				return err
			}
			continue
		}
		if (ingress && (message.Kind != "forward" || len(payload) != 0 || len(message.Tokens) != message.Count)) ||
			(!ingress && message.Kind != "activation") || message.Count < 1 || message.Count > maxChunk {
			return errors.New("invalid stage input")
		}
		pipeline := message.Pipelined
		if pipeline && (!message.Prefill || message.Sample || message.ForcedToken != nil) {
			return errors.New("only unsampled prefill can be pipelined")
		}
		message.Pipelined = false // Peer protocol only.
		if !ingress {
			payload, err = decodePeerActivation(message, payload, s.info.Hidden)
			if err != nil {
				return err
			}
			message.Packed = false
			message.PrefillDeflate = false
		}
		if !ingress && message.Prefill {
			if err := session.captureInput(message.Count, payload); err != nil {
				return err
			}
		}

		// One FIFO reader per stage bounds outstanding work to one chunk per
		// stage. Ingress waits for its successor to accept before requesting more.
		early := pipeline && !ingress
		if early {
			_ = upstream.SetWriteDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(upstream, frame{Kind: "ack"}, nil); err != nil {
				return err
			}
		}
		message.Kind = "forward"
		kind := "activation"
		if session.next == "" {
			kind = "result"
		}
		phase := "decode"
		if message.Prefill {
			phase = "prefill"
		}
		observe := s.prefillObserver(pipeline, message.Count)
		var computeStart time.Time
		var compute, handoff time.Duration
		if observe != nil {
			computeStart = time.Now()
		}
		reply, data, err := session.forward(message, payload, kind, phase)
		if observe != nil {
			compute = time.Since(computeStart)
		}
		if err != nil {
			return err
		}
		if session.next != "" {
			if downstream == nil {
				downstream, err = s.credentials.connect(session.ctx, session.next, "activation")
				if err != nil {
					return s.downstreamFailure(session.ctx, downstream, frame{}, err)
				}
				downstream.deadline()
				if err := writeFrame(downstream.stream, frame{Kind: attachActivation, Session: session.id}, nil); err != nil {
					return s.downstreamFailure(session.ctx, downstream, frame{}, err)
				}
				attached, _, err := expectFrame(downstream.stream, activationAttached)
				if err != nil {
					return s.downstreamFailure(session.ctx, downstream, attached, err)
				}
				downstreamPrefillDeflate = attached.PrefillDeflate
			}
			reply.Pipelined = pipeline
			reply.Prefill = message.Prefill
			rawBytes := len(data)
			data, reply.Packed = packActivation(data)
			reply.PrefillDeflate = false
			if downstreamPrefillDeflate && reply.Prefill && reply.Packed {
				data, reply.PrefillDeflate = deflatePrefill(data)
			}
			started := time.Now()
			downstream.deadline()
			if err := writeFrame(downstream.stream, reply, data); err != nil {
				return s.downstreamFailure(session.ctx, downstream, frame{}, err)
			}
			ack, _, err := expectFrame(downstream.stream, "ack")
			handoff = time.Since(started)
			session.stats.Downstream(phase, handoff, len(data), rawBytes)
			if err != nil {
				return s.downstreamFailure(session.ctx, downstream, ack, err)
			}
		}
		if observe != nil {
			observe(s.info.End-s.info.Start, message.Count, compute, handoff)
		}
		if early {
			// Intermediate results have no sampled token. The next synchronous
			// step cannot finish until all preceding forwards have succeeded.
			continue
		}
		_ = upstream.SetWriteDeadline(time.Now().Add(operationTimeout))
		if err := writeFrame(upstream, frame{Kind: "ack"}, nil); err != nil {
			return err
		}
		if session.next == "" {
			// The requester reads the ingress acknowledgement before the result.
			// Its local egress control stream has no write buffer.
			_ = session.control.SetWriteDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(session.control, reply, nil); err != nil {
				return err
			}
		}
	}
}

func (session *stageSession) forward(message frame, payload []byte, replyKind, phase string) (frame, []byte, error) {
	session.workerIO.Lock()
	defer session.workerIO.Unlock()
	if session.dynamicContext && message.Kind == "forward" {
		if message.Count < 1 || message.Count > session.contextLimit-session.contextPosition {
			return frame{}, nil, errors.New("forward exceeds the admitted context")
		}
		session.contextPosition += message.Count
	}
	if phase != "" && session.stats != nil {
		started := time.Now()
		defer func() { session.stats.IPC(phase, time.Since(started)) }()
	}
	_ = session.local.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(session.local, message, payload); err != nil {
		return frame{}, nil, err
	}
	reply, data, err := expectFrame(session.local, replyKind)
	if err == nil {
		if message.Kind == "forward" {
			session.used.Store(true)
		}
		session.stats.Sample(phase, reply.WorkerProfile)
		reply.WorkerProfile = nil
	}
	return reply, data, err
}
