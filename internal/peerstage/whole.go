package peerstage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/quic-go/quic-go"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

const wholeTimeout = 5 * time.Minute
const artifactTimeout = 30 * time.Minute

// WholeService serves an approved artifact and optionally executes complete requests.
type WholeService struct {
	Model, Digest, File string
	Bytes               int64
	Identity            PeerIdentity
	Run                 inference.TextRunner
	Warm                func() bool
	PinArtifact         func() (release func(), ok bool)
}

func (s WholeService) Serve(ctx context.Context, address string, creds Credentials, ready func(string) error) error {
	return ServeWholeHost(ctx, address, creds, ready, func(model, digest string) (WholeService, bool) {
		return s, model == s.Model && digest == s.Digest
	})
}

// ServeWholeHost shares one listener and its resource limits across cached models.
func ServeWholeHost(ctx context.Context, address string, creds Credentials, ready func(string) error,
	lookup func(model, digest string) (WholeService, bool)) error {
	slots := make(chan struct{}, 1)
	transfers := make(chan struct{}, 2)
	handle := func(ctx context.Context, stream peerStream) {
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
		msg, _, err := readFrameLimit(stream, 0)
		if err != nil {
			return
		}
		s, available := lookup(msg.Model, msg.Bundle)
		if !available {
			return
		}
		switch msg.Kind {
		case "cache_status":
			_ = writeFrame(stream, frame{Kind: "cache_info", Model: s.Model, Bundle: s.Digest, Peer: &s.Identity, ArtifactBytes: s.Bytes}, nil)
		case "whole_status":
			if s.Run == nil {
				return
			}
			_ = writeFrame(stream, frame{Kind: "whole_info", Model: s.Model, Bundle: s.Digest, Busy: len(slots) > 0, Peer: &s.Identity}, nil)
		case "whole_warm":
			if s.Warm != nil && s.Warm() {
				_ = writeFrame(stream, frame{Kind: "warming", Model: s.Model, Bundle: s.Digest}, nil)
			} else {
				_ = writeFrame(stream, frame{Kind: "busy"}, nil)
			}
		case "artifact_get":
			select {
			case transfers <- struct{}{}:
				s.sendArtifact(stream)
				<-transfers
			default:
				_ = writeFrame(stream, frame{Kind: "busy"}, nil)
			}
		case "whole_generate":
			if s.Run == nil || msg.Generation == nil || len(msg.Generation.Messages) == 0 ||
				msg.Generation.MaxTokens < 1 || msg.Generation.MaxTokens > 4096 || msg.Generation.Temperature < 0 ||
				msg.Generation.Temperature > 2 || msg.Generation.TopP <= 0 || msg.Generation.TopP > 1 {
				return
			}
			select {
			case slots <- struct{}{}:
				s.generate(ctx, stream, msg)
				<-slots
			default:
				_ = writeFrame(stream, frame{Kind: "busy"}, nil)
			}
		default:
			return
		}
	}
	if creds.wholeStreams != nil {
		return creds.servePeerStreams(ctx, creds.wholeStreams, ready, address, handle)
	}
	return serveQUIC(ctx, address, creds, ready, func(ctx context.Context, stream *quic.Stream) {
		handle(ctx, stream)
	})
}

func (s WholeService) sendArtifact(stream peerStream) {
	_ = stream.SetDeadline(time.Now().Add(artifactTimeout))
	if s.PinArtifact != nil {
		release, ok := s.PinArtifact()
		if !ok {
			return
		}
		defer release()
	}
	file, err := os.Open(s.File)
	if err != nil {
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != s.Bytes {
		return
	}
	if writeFrame(stream, frame{Kind: "artifact", Model: s.Model, Bundle: s.Digest, ArtifactBytes: s.Bytes}, nil) == nil {
		_, _ = io.CopyN(stream, file, s.Bytes)
	}
}

func (s WholeService) generate(ctx context.Context, stream peerStream, request frame) {
	ctx, cancel := context.WithTimeout(telemetry.Receive(ctx, request.Telemetry), wholeTimeout)
	defer cancel()
	if wan, ok := stream.(network.Stream); ok {
		// Whole-model requests send no more frames. A reset or EOF ends the session.
		go func() {
			var unexpected [1]byte
			_, _ = wan.Read(unexpected[:])
			cancel()
		}()
	}
	ctx, finish := telemetry.Start(ctx, "worker.whole", telemetry.String("model", s.Model))
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	err := s.Run(ctx, *request.Generation, func(event inference.Event) error {
		return writeFrame(stream, frame{Kind: "whole_event", Event: &event}, nil)
	})
	finish(err)
	if errors.Is(err, inference.ErrBusy) {
		_ = writeFrame(stream, frame{Kind: "busy"}, nil)
		return
	}
	if err != nil {
		_ = writeFrame(stream, frame{Kind: "error", Error: "whole-model inference failed"}, nil)
		return
	}
	_ = writeFrame(stream, frame{Kind: "whole_done"}, nil)
}

func fetchWhole(ctx context.Context, creds Credentials, address, model, digest string, request inference.Request,
	emit func(inference.Event) error) error {
	ctx, cancel := context.WithTimeout(ctx, wholeTimeout)
	defer cancel()
	peer, err := creds.connect(ctx, address, "whole_text")
	if err != nil {
		return err
	}
	defer peer.close()
	deadline, _ := ctx.Deadline()
	_ = peer.stream.SetDeadline(deadline)
	if err := writeFrame(peer.stream, frame{Kind: "whole_generate", Model: model, Bundle: digest,
		Generation: &request, Telemetry: telemetry.Peer(ctx)}, nil); err != nil {
		return err
	}
	for {
		msg, _, err := readFrameLimit(peer.stream, 0)
		if err != nil {
			return err
		}
		switch msg.Kind {
		case "whole_event":
			if msg.Event == nil {
				return errors.New("invalid whole-model event")
			}
			if err := emit(*msg.Event); err != nil {
				return err
			}
		case "whole_done":
			return nil
		case "busy":
			return inference.ErrBusy
		default:
			return fmt.Errorf("worker returned %s: %s", msg.Kind, msg.Error)
		}
	}
}

func WholeRouter(alias, digest string, lookup StageLookup, creds Credentials) inference.TextRunner {
	return func(ctx context.Context, request inference.Request, emit func(inference.Event) error) error {
		lookupCtx, lookupDone := telemetry.Start(ctx, "route.lookup")
		addresses, err := lookup(lookupCtx, inference.WholeText.ProviderAlias(alias), digest, 0)
		lookupDone(err)
		if err != nil {
			return err
		}
		failure := inference.ErrUnavailable
		for _, addr := range addresses {
			emitted := false
			err := fetchWhole(ctx, creds, addr, alias, digest, request, func(event inference.Event) error {
				emitted = true
				return emit(event)
			})
			if emitted || err == nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, inference.ErrBusy) {
				failure = inference.ErrBusy
			}
		}
		if requestWarm(ctx, lookup, creds, alias, digest) {
			return inference.ErrWarming
		}
		return failure
	}
}

func ArtifactProviderAlias(model string) string { return "cached_gguf/" + model }

func WarmProviderAlias(model string) string { return "warm_gguf/" + model }

// ReadyWhole counts reachable workers with a free slot for this model.
func ReadyWhole(ctx context.Context, lookup StageLookup, creds Credentials, model, digest string) (bool, error) {
	addresses, err := lookup(ctx, inference.WholeText.ProviderAlias(model), digest, 0)
	if err != nil {
		return false, err
	}
	query := StatusQuery{Model: model, Bundle: digest, Capability: inference.WholeText, Stages: 1}
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if probePeer(ctx, creds, query, 0, address, false).State == readyState {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func requestWarm(ctx context.Context, lookup StageLookup, creds Credentials, model, digest string) bool {
	addresses, err := lookup(ctx, WarmProviderAlias(model), digest, 0)
	if err != nil {
		return false
	}
	for _, address := range addresses {
		if ctx.Err() != nil {
			break
		}
		if askWarm(ctx, creds, address, model, digest) {
			return true
		}
	}
	return false
}

func askWarm(ctx context.Context, creds Credentials, address, model, digest string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	peer, err := creds.connect(ctx, address, "whole_warm")
	if err != nil {
		return false
	}
	defer peer.close()
	deadline, _ := ctx.Deadline()
	_ = peer.stream.SetDeadline(deadline)
	if err := writeFrame(peer.stream, frame{Kind: "whole_warm", Model: model, Bundle: digest}, nil); err != nil {
		return false
	}
	msg, _, err := readFrameLimit(peer.stream, 0)
	return err == nil && msg.Kind == "warming" && msg.Model == model && msg.Bundle == digest
}

type artifactStream struct {
	peerStream
	link   *link
	cancel context.CancelFunc
}

func (s artifactStream) Close() error { s.link.close(); s.cancel(); return nil }

func FetchGGUF(ctx context.Context, creds Credentials, address, model, digest string, bytes int64) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, artifactTimeout)
	peer, err := creds.connect(ctx, address, "artifact")
	if err != nil {
		cancel()
		return nil, err
	}
	stream := artifactStream{peer.stream, peer, cancel}
	_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeFrame(stream, frame{Kind: "artifact_get", Model: model, Bundle: digest}, nil); err != nil {
		stream.Close()
		return nil, err
	}
	msg, _, err := readFrameLimit(stream, 0)
	if err != nil || msg.Kind != "artifact" || msg.Model != model || msg.Bundle != digest || msg.ArtifactBytes != bytes {
		stream.Close()
		return nil, errors.New("cache peer did not provide the approved GGUF")
	}
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	return stream, nil
}
