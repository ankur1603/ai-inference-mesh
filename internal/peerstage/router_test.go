package peerstage

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/placement"
	"ai-inference-mesh/internal/telemetry"
	"github.com/quic-go/quic-go"
)

func TestStageRejectsAnUnassignedUpstream(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	session := &stageSession{id: "fixture", local: a, upstream: "assigned-key-fingerprint"}
	stage := &stageServer{info: stageInfo{Rank: 1}, active: map[string]*stageSession{session.id: session}}
	ctx := context.WithValue(context.Background(), peerIdentityKey{}, "other-key-fingerprint")
	if err := stage.attach(ctx, nil, "fixture"); err == nil || session.attached {
		t.Fatal("stage attachment accepted an unassigned peer")
	}
}

func TestStageSessionLimitAndDrain(t *testing.T) {
	stage := &stageServer{active: make(map[string]*stageSession), limit: 2}
	for _, id := range []string{"one", "two"} {
		if err := stage.admit(&stageSession{id: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.admit(&stageSession{id: "three"}); err != inference.ErrBusy {
		t.Fatalf("third session: %v", err)
	}
	stage.release("one")
	if err := stage.admit(&stageSession{id: "three"}); err != nil {
		t.Fatal(err)
	}
	drained := stage.drain()
	stage.release("two")
	if err := stage.admit(&stageSession{id: "four"}); err != inference.ErrBusy {
		t.Fatalf("reservation during drain: %v", err)
	}
	select {
	case <-drained:
		t.Fatal("reported drained while a session was still active")
	default:
	}
	stage.release("three")
	select {
	case <-drained:
	default:
		t.Fatal("drain remained open after releasing all sessions")
	}
}

func TestBusyStageUsesAlternateFoundByPreviousStage(t *testing.T) {
	creds := testQUICCredentials(t)
	defer creds.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	info := stageInfo{Model: "qwen", Bundle: "bundle", Config: "config", Stages: 2, Layers: 8, Hidden: 16, ContextLimit: 128}
	ingress, egress := info, info
	ingress.End = 4
	egress.Rank, egress.Start, egress.End = 1, 4, 8
	var alternateBusy atomic.Bool
	var lookups atomic.Int32
	nextHop := make(chan string, 2)
	serve := func(info stageInfo, busy func() bool, find *stageServer) string {
		t.Helper()
		peerCtx, stop := context.WithCancel(ctx)
		return startTestQUIC(t, peerCtx, stop, creds, func(ctx context.Context, stream *quic.Stream) {
			request, _, err := readFrame(stream)
			if err != nil {
				return
			}
			switch request.Kind {
			case "find_next":
				if find != nil {
					_ = find.findNext(ctx, stream, request)
				}
			case "status":
				_ = writeFrame(stream, frame{Kind: "info", Stage: &info, Busy: busy()}, nil)
			case "reserve":
				if busy() {
					_ = writeFrame(stream, frame{Kind: "busy"}, nil)
					return
				}
				if info.Rank == 0 {
					nextHop <- request.Next
				}
				_ = writeFrame(stream, frame{Kind: "reserved", Stage: &info}, nil)
				for {
					control, _, err := readFrame(stream)
					if err != nil {
						return
					}
					if control.Kind == "bind_upstream" && validPeerFingerprint(control.Upstream) {
						_ = writeFrame(stream, frame{Kind: "bound"}, nil)
					} else if control.Kind == "release" {
						_ = writeFrame(stream, frame{Kind: "released"}, nil)
						return
					}
				}
			}
		})
	}
	primary := serve(egress, func() bool { return true }, nil)
	alternate := serve(egress, alternateBusy.Load, nil)
	incompatible := egress
	incompatible.Config = "wrong"
	wrong := serve(incompatible, func() bool { return false }, nil)
	previous := &stageServer{info: ingress, lifetime: ctx, credentials: creds, lookup: func(_ context.Context, model, bundle string, rank int) ([]string, error) {
		lookups.Add(1)
		if model != info.Model || bundle != info.Bundle || rank != 1 {
			return nil, errors.New("unexpected lookup")
		}
		return []string{primary, wrong, alternate}, nil
	}}
	first := serve(ingress, func() bool { return false }, previous)
	router := &Router{model: info.Model, bundle: info.Bundle, credentials: creds,
		candidates: func(context.Context) ([][]string, error) { return [][]string{{first}, {primary}}, nil }}
	request := inference.Request{MaxTokens: 1}
	path, err := router.reserve(ctx, request, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer path.close()
	if path.addresses[1] != alternate || <-nextHop != alternate || lookups.Load() != 1 {
		t.Fatal("the requester did not bind the alternate selected by the previous stage")
	}
	releaseRoute(path.links)
	alternateBusy.Store(true)
	if path, err := router.reserve(ctx, request, nil, 0); !errors.Is(err, inference.ErrBusy) {
		if path != nil {
			path.close()
		}
		t.Fatalf("expected busy with no available compatible alternate, got %v", err)
	}
	alternateBusy.Store(false)
	timing := &routeTimings{}
	timing.record(stageHop{first, primary}, &telemetry.PrefillTransfer{Bytes: 1 << 20, WaitMS: 10}, time.Now())
	timing.record(stageHop{first, alternate}, &telemetry.PrefillTransfer{Bytes: 1 << 20, WaitMS: 100}, time.Now())
	router.credentials.routeTimings = timing
	router.candidates = func(context.Context) ([][]string, error) { return [][]string{{first}, {alternate, primary}}, nil }
	before := lookups.Load()
	path, err = router.reserve(ctx, request, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer path.close()
	if path.addresses[1] != alternate || <-nextHop != alternate || lookups.Load() != before+1 {
		t.Fatal("busy preferred replica did not fall back to the available route")
	}
}

func TestReserveUsesCompatibleReplicaAfterMixedLayout(t *testing.T) {
	creds := testQUICCredentials(t)
	defer creds.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listen := func(rank int, config string) string {
		t.Helper()
		info := stageInfo{Model: "qwen", Bundle: "bundle", Config: config, Rank: rank, Stages: 2,
			Start: rank * 4, End: (rank + 1) * 4, Layers: 8, Hidden: 16, ContextLimit: 128}
		session, stop := context.WithCancel(ctx)
		return startTestQUIC(t, session, stop, creds, func(ctx context.Context, stream *quic.Stream) {
			request, _, err := readFrame(stream)
			if err != nil {
				return
			}
			switch request.Kind {
			case "status":
				_ = writeFrame(stream, frame{Kind: "info", Stage: &info}, nil)
			case "reserve":
				_ = writeFrame(stream, frame{Kind: "reserved", Stage: &info}, nil)
				binding, _, err := readFrame(stream)
				if err == nil && binding.Kind == "bind_upstream" && validPeerFingerprint(binding.Upstream) {
					_ = writeFrame(stream, frame{Kind: "bound"}, nil)
					_, _, _ = readFrame(stream)
				}
			}
		})
	}
	ingress, incompatible, replica := listen(0, "a"), listen(1, "b"), listen(1, "a")
	router, err := NewRouter("qwen", []string{ingress, incompatible + "|" + replica}, creds, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	route, err := router.reserve(ctx, inference.Request{MaxTokens: 1}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer route.close()
	if route.addresses[1] != replica {
		t.Fatalf("egress = %s, want %s", route.addresses[1], replica)
	}
}

func TestRouteRejectsMismatchedBundleOrMissingLayer(t *testing.T) {
	stage := stageInfo{Bundle: "bundle", Config: "config", Model: "qwen3", Stages: 2,
		Layers: 28, Hidden: 1024, ContextLimit: 40960}
	first, second := stage, stage
	first.End = 14
	second.Rank, second.Start, second.End = 1, 14, 28
	if err := validateRoute("qwen3", []stageInfo{first, second}); err != nil {
		t.Fatal(err)
	}
	wrongBundle, gap := second, second
	wrongBundle.Bundle = "other"
	gap.Start = 15
	for _, invalid := range []stageInfo{wrongBundle, gap} {
		if validateRoute("qwen3", []stageInfo{first, invalid}) == nil {
			t.Fatalf("accepted incompatible stage: %+v", invalid)
		}
	}
}

func TestPrefillRejectsPromptAndOutputOverSmallestStageLimit(t *testing.T) {
	requester, worker := net.Pipe()
	defer requester.Close()
	defer worker.Close()
	_ = worker.SetDeadline(time.Now().Add(time.Second))
	done := make(chan error, 1)
	go func() {
		if _, _, err := expectFrame(worker, "tokenize"); err != nil {
			done <- err
			return
		}
		done <- writeFrame(worker, frame{Kind: "tokens", Tokens: make([]int, 4090)}, nil)
	}()
	selected := route{
		links:  []*link{{stream: requester}, {dynamicContext: true}},
		stages: []stageInfo{{ContextLimit: 8192}, {ContextLimit: 4096}},
	}
	prompt, _, err := selected.prefill(inference.Request{MaxTokens: 64})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var overflow *inference.ContextLengthError
	if !errors.As(err, &overflow) || overflow.PromptTokens != 4090 || overflow.CompletionTokens != 64 || overflow.Limit != 4096 {
		t.Fatalf("wrong overflow details: %v", err)
	}
	if len(prompt) != overflow.PromptTokens {
		t.Fatalf("recorded %d prompt tokens after rejection, want %d", len(prompt), overflow.PromptTokens)
	}
}

func TestGenerateRetriesContextAdmissionOnReplica(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	creds := testQUICCredentials(t)
	defer creds.Close()
	var rejected, admitted atomic.Int32
	start := func(rank int, deny bool) string {
		t.Helper()
		worker, stop := context.WithCancel(ctx)
		return startTestQUIC(t, worker, stop, creds, func(_ context.Context, stream *quic.Stream) {
			initial, _, err := readFrame(stream)
			if err != nil || initial.Kind != "reserve" || !initial.DynamicContext {
				return
			}
			info := stageInfo{Bundle: "bundle", Config: "config", Model: "qwen", Rank: rank, Stages: 2,
				Start: rank, End: rank + 1, Layers: 2, Hidden: 2, ContextLimit: 32768}
			if writeFrame(stream, frame{Kind: "reserved", Stage: &info, Pipelined: true, DynamicContext: true}, nil) != nil {
				return
			}
			for {
				command, _, err := readFrame(stream)
				if err != nil {
					return
				}
				switch command.Kind {
				case "bind_upstream":
					err = writeFrame(stream, frame{Kind: "bound"}, nil)
				case "tokenize":
					err = writeFrame(stream, frame{Kind: "tokens", Tokens: make([]int, 4500)}, nil)
				case "prepare_context":
					if command.Count != 4501 {
						return
					}
					if deny {
						rejected.Add(1)
						_ = writeFrame(stream, frame{Kind: "context_capacity"}, nil)
						return
					}
					if rank == 1 {
						admitted.Add(1)
					}
					err = writeFrame(stream, frame{Kind: "context_ready"}, nil)
					if err == nil && rank == 1 {
						err = writeFrame(stream, frame{Kind: "result", Event: &inference.Event{
							Text: "ok", FinishReason: "stop", CompletionTokens: 1,
						}}, nil)
					}
				case "forward":
					err = writeFrame(stream, frame{Kind: "ack"}, nil)
				case "release":
					_ = writeFrame(stream, frame{Kind: "released"}, nil)
					return
				default:
					return
				}
				if err != nil {
					return
				}
			}
		})
	}
	head, primary, replica := start(0, false), start(1, true), start(1, false)
	router := &Router{model: "qwen", bundle: "bundle", credentials: creds, candidates: func(context.Context) ([][]string, error) {
		return [][]string{{head}, {primary, replica}}, nil
	}}
	var output inference.Event
	err := router.Generate(ctx, inference.Request{MaxTokens: 1, TopP: 1}, func(event inference.Event) error {
		output = event
		return nil
	})
	if err != nil || output.Text != "ok" || output.PromptTokens != 4500 || rejected.Load() != 1 || admitted.Load() != 1 {
		t.Fatalf("did not retry on replica: %v, output=%+v, admissions=%d/%d", err, output, rejected.Load(), admitted.Load())
	}
}

func TestDynamicStageRefusesUnreservedWorkAndRepeatedLease(t *testing.T) {
	stage := &stageServer{info: stageInfo{ContextLimit: 32768}, admission: ContextAdmission{
		Reserve: func(_ context.Context, tokens int) (io.Closer, error) {
			if tokens > 8192 {
				return nil, placement.ErrCapacity
			}
			return io.NopCloser(strings.NewReader("")), nil
		},
	}}
	session := &stageSession{ctx: t.Context(), dynamicContext: true}
	if _, _, err := session.forward(frame{Kind: "forward", Count: 1}, nil, "activation", "prefill"); err == nil {
		t.Fatal("stage accepted computing before context admission")
	}
	if err := stage.reserveContext(session, 32768); !errors.Is(err, inference.ErrContextCapacity) {
		t.Fatalf("wrong memory rejection: %v", err)
	}
	if err := stage.reserveContext(session, 8192); err != nil {
		t.Fatal(err)
	}
	defer session.contextLease.Close()
	if err := stage.reserveContext(session, 8192); err == nil {
		t.Fatal("stage accepted a repeated memory lease")
	}
	if _, _, err := session.forward(frame{Kind: "forward", Count: 8193}, nil, "activation", "prefill"); err == nil {
		t.Fatal("stage accepted more tokens than it reserved")
	}
}
