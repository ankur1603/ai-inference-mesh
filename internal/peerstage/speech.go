package peerstage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/telemetry"
)

const speechTimeout = 90 * time.Second

func RequestSpeech(ctx context.Context, address string, credentials Credentials, model, bundle string, request inference.SpeechRequest) (_ inference.SpeechResult, err error) {
	ctx, finish := telemetry.Start(ctx, "speech.peer", telemetry.String("peer", address), telemetry.String("model", model))
	defer func() { finish(err) }()
	ctx, cancel := context.WithTimeout(ctx, speechTimeout)
	defer cancel()
	link, err := credentials.connect(ctx, address, "speech")
	if err != nil {
		return inference.SpeechResult{}, err
	}
	defer link.close()
	deadline, _ := ctx.Deadline()
	_ = link.stream.SetDeadline(deadline)
	reserve := frame{Telemetry: telemetry.Peer(ctx), Kind: "speech_reserve", Model: model, Bundle: bundle, Expert: &inference.SpeechRequest{Capability: request.Capability}}
	if err := writeFrame(link.stream, reserve, nil); err != nil {
		return inference.SpeechResult{}, err
	}
	reply, _, err := readFrameLimit(link.stream, 0)
	if err != nil {
		return inference.SpeechResult{}, err
	}
	if reply.Kind == "busy" {
		return inference.SpeechResult{}, inference.ErrBusy
	}
	if reply.Kind != "speech_ready" {
		return inference.SpeechResult{}, errors.New("speech reservation rejected")
	}
	if err := writeFrame(link.stream, frame{Kind: "speech", Model: model, Bundle: bundle, Expert: &request}, request.Audio); err != nil {
		return inference.SpeechResult{}, err
	}
	return readSpeechResult(link.stream, request.Capability)
}

func ServeSpeech(ctx context.Context, address string, credentials Credentials, model, bundle string,
	capability inference.Capability, identity PeerIdentity, run inference.SpeechRunner, ready func(string) error) error {
	slots := make(chan struct{}, 1)
	return credentials.serveStageStreams(ctx, address, func(address string) error {
		if err := ready(address); err != nil {
			return err
		}
		log.Printf("serving %s model %s on QUIC %s", capability, model, address)
		return nil
	}, func(ctx context.Context, stream stageStream) {
		ctx, cancel := context.WithTimeout(ctx, speechTimeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
		reserve, _, err := readFrameLimit(stream, 0)
		if err != nil || reserve.Model != model || reserve.Bundle != bundle ||
			reserve.Expert == nil || reserve.Expert.Capability != capability {
			return
		}
		if reserve.Kind == "speech_status" {
			_ = stream.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_ = writeFrame(stream, frame{
				Kind: "speech_info", Expert: &inference.SpeechRequest{Capability: capability},
				Model: model, Bundle: bundle, Busy: len(slots) != 0, Peer: &identity,
			}, nil)
			return
		}
		if reserve.Kind != "speech_reserve" {
			return
		}
		ctx, finish := telemetry.Start(telemetry.Receive(ctx, reserve.Telemetry), "worker.speech",
			telemetry.String("model", model), telemetry.String("capability", string(capability)))
		var operationErr error
		defer func() { finish(operationErr) }()
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			operationErr = inference.ErrBusy
			_ = writeFrame(stream, frame{Kind: "busy"}, nil)
			return
		}
		_ = stream.SetDeadline(deadline)
		if operationErr = writeFrame(stream, frame{Kind: "speech_ready"}, nil); operationErr != nil {
			return
		}
		header, payload, operationErr := readFrameLimit(stream, inference.MaxAudio)
		if operationErr != nil {
			return
		}
		reply, data, operationErr := handleSpeech(ctx, model, bundle, capability, header, payload, run)
		telemetry.Payload(ctx, "speech.input", len(payload))
		telemetry.Payload(ctx, "speech.output", len(data))
		if err := writeFrame(stream, reply, data); err != nil {
			operationErr = errors.Join(operationErr, err)
		}
	})
}

func handleSpeech(ctx context.Context, model, bundle string, capability inference.Capability, header frame, audio []byte, run inference.SpeechRunner) (frame, []byte, error) {
	if header.Kind != "speech" || header.Expert == nil || header.Model != model ||
		header.Bundle != bundle || header.Expert.Capability != capability {
		return frame{Kind: "error", Error: "speech model or capability mismatch"}, nil, errors.New("speech request identity mismatch")
	}
	request := *header.Expert
	request.Audio = audio
	if err := request.Validate(); err != nil {
		return frame{Kind: "invalid_audio"}, nil, err
	}
	result, err := run(ctx, request)
	if errors.Is(err, inference.ErrInvalidAudio) {
		return frame{Kind: "invalid_audio"}, nil, err
	}
	if err != nil {
		return frame{Kind: "error", Error: "speech worker failed"}, nil, err
	}
	return frame{Kind: "speech_result", Text: result.Text}, result.Audio, nil
}

func readSpeechResult(reader io.Reader, capability inference.Capability) (inference.SpeechResult, error) {
	header, audio, err := readFrameLimit(reader, inference.MaxAudio)
	if err != nil {
		return inference.SpeechResult{}, err
	}
	switch header.Kind {
	case "busy":
		return inference.SpeechResult{}, inference.ErrBusy
	case "invalid_audio":
		return inference.SpeechResult{}, inference.ErrInvalidAudio
	case "speech_result":
		if (capability == inference.Synthesis && !inference.IsWAV(audio)) ||
			(capability == inference.Transcription && len(audio) != 0) {
			return inference.SpeechResult{}, errors.New("invalid speech result")
		}
		return inference.SpeechResult{Text: header.Text, Audio: audio}, nil
	default:
		return inference.SpeechResult{}, fmt.Errorf("speech worker returned %s", header.Kind)
	}
}

func LocalSpeech(socket string) inference.SpeechRunner {
	return func(ctx context.Context, input inference.SpeechRequest) (inference.SpeechResult, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
		if err != nil {
			return inference.SpeechResult{}, err
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		if err := writeFrame(conn, frame{Kind: "speech", Expert: &input}, input.Audio); err != nil {
			return inference.SpeechResult{}, err
		}
		return readSpeechResult(conn, input.Capability)
	}
}
