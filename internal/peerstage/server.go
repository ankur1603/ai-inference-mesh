package peerstage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"mlx-inference-mesh/internal/inference"
)

type stageServer struct {
	info        stageInfo
	socket      string
	credentials Credentials
	mu          sync.Mutex
	active      *stageSession
}

type stageSession struct {
	id       string
	ctx      context.Context
	local    net.Conn
	control  *quic.Stream
	next     string
	attached bool
	workerIO sync.Mutex
}

// Serve advertises the verified local stage to static, authenticated peers.
func Serve(ctx context.Context, address, socket, model string, credentials Credentials) error {
	info, err := readWorkerInfo(ctx, socket)
	if err != nil {
		return fmt.Errorf("get local MLX stage: %w", err)
	}
	info.Model = model
	server := &stageServer{info: info, socket: socket, credentials: credentials}
	listener, err := quic.ListenAddr(address, credentials.config, quicConfig())
	if err != nil {
		return err
	}
	defer listener.Close()
	log.Printf("stage %d of %d serving %s layers [%d, %d) on QUIC %s",
		info.Rank, info.Stages, model, info.Start, info.End, listener.Addr())

	for {
		conn, err := listener.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go server.handle(ctx, conn)
	}
}

func readWorkerInfo(ctx context.Context, socket string) (stageInfo, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return stageInfo{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(conn, frame{Kind: "info"}, nil); err != nil {
		return stageInfo{}, err
	}
	info, _, err := expectFrame(conn, "info")
	if err != nil {
		return stageInfo{}, err
	}
	if info.Stage == nil || info.Stage.Stages < 2 || info.Stage.Rank < 0 ||
		info.Stage.Rank >= info.Stage.Stages || info.Stage.Hidden <= 0 || info.Stage.CacheBytesPerToken <= 0 {
		return stageInfo{}, errors.New("worker did not report a valid stage identity")
	}
	return *info.Stage, nil
}

func (s *stageServer) handle(ctx context.Context, conn *quic.Conn) {
	// Keep the connection alive until the caller has consumed the last reply.
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "peer stopping") })
	defer stop()
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		return
	}
	defer stream.Close()
	_ = stream.SetReadDeadline(time.Now().Add(operationTimeout))
	initial, payload, err := readFrame(stream)
	if err == nil && len(payload) != 0 {
		err = errors.New("unexpected initial payload")
	}
	if err == nil {
		switch initial.Kind {
		case "reserve":
			err = s.control(conn.Context(), stream, initial)
			if err == nil && conn.Context().Err() == nil {
				_ = stream.SetWriteDeadline(time.Now().Add(operationTimeout))
				err = writeFrame(stream, frame{Kind: "released"}, nil)
			}
		case "attach":
			err = s.attach(stream, initial.Session)
		case "status":
			err = writeFrame(stream, frame{Kind: "info", Stage: &s.info}, nil)
		default:
			err = errors.New("unknown peer operation")
		}
	}
	if err != nil {
		_ = stream.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if errors.Is(err, inference.ErrBusy) {
			_ = writeFrame(stream, frame{Kind: "busy"}, nil)
		} else {
			_ = writeFrame(stream, frame{Kind: "error", Error: "stage operation failed"}, nil)
			log.Printf("stage %d: %v", s.info.Rank, err)
		}
	}
}

func (s *stageServer) control(ctx context.Context, stream *quic.Stream, request frame) error {
	if len(request.Session) != 32 || request.Generation == nil ||
		request.Generation.MaxTokens < 1 || request.Generation.MaxTokens > 4096 ||
		request.Generation.Temperature < 0 || request.Generation.Temperature > 2 ||
		request.Generation.TopP <= 0 || request.Generation.TopP > 1 ||
		(request.Next == "") != (s.info.Rank == s.info.Stages-1) {
		return errors.New("invalid stage reservation")
	}
	stageCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	session := &stageSession{id: request.Session, ctx: stageCtx, control: stream, next: request.Next}
	s.mu.Lock()
	if s.active != nil {
		s.mu.Unlock()
		return inference.ErrBusy
	}
	s.active = session
	s.mu.Unlock()
	defer func() {
		cancel()
		if session.local != nil {
			_ = session.local.Close()
		}
		s.mu.Lock()
		s.active = nil
		s.mu.Unlock()
	}()

	var dialer net.Dialer
	local, err := dialer.DialContext(stageCtx, "unix", s.socket)
	if err != nil {
		return err
	}
	s.mu.Lock()
	session.local = local
	s.mu.Unlock()
	stop := context.AfterFunc(stageCtx, func() {
		_ = local.Close()
		stream.CancelRead(0)
	})
	defer stop()
	_ = local.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(local, frame{Kind: "begin", Generation: request.Generation}, nil); err != nil {
		return err
	}
	if _, _, err := expectFrame(local, "ready"); err != nil {
		return err
	}
	if err := writeFrame(stream, frame{Kind: "reserved", Stage: &s.info}, nil); err != nil {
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
		if (message.Kind != "snapshot" && message.Kind != "restore") || len(payload) != 0 {
			return errors.New("unexpected stage control message")
		}
		if err := s.exchangeCheckpoint(session, stream, message); err != nil {
			return err
		}
	}
}

func (s *stageServer) exchangeCheckpoint(session *stageSession, stream *quic.Stream, message frame) error {
	limit := s.info.maxSnapshot(message.Position)
	if limit == 0 {
		return errors.New("checkpoint has an invalid position")
	}
	session.workerIO.Lock()
	defer session.workerIO.Unlock()
	refresh := func() {
		deadline := time.Now().Add(operationTimeout)
		_ = stream.SetDeadline(deadline)
		_ = session.local.SetDeadline(deadline)
	}
	refresh()
	if err := writeFrame(session.local, message, nil); err != nil {
		return err
	}
	if message.Kind == "snapshot" {
		return readSnapshot(session.local, limit, refresh, func(header frame, data []byte) error {
			return writeFrame(stream, header, data)
		})
	}
	if err := readSnapshot(stream, limit, refresh, func(header frame, data []byte) error {
		return writeFrame(session.local, header, data)
	}); err != nil {
		return err
	}
	refresh()
	if _, _, err := expectFrame(session.local, "restored"); err != nil {
		return err
	}
	return writeFrame(stream, frame{Kind: "restored"}, nil)
}

func (s *stageServer) attach(stream *quic.Stream, id string) error {
	s.mu.Lock()
	session := s.active
	if s.info.Rank == 0 || session == nil || session.id != id || session.local == nil || session.attached {
		s.mu.Unlock()
		return errors.New("no matching stage reservation")
	}
	session.attached = true
	s.mu.Unlock()
	stop := context.AfterFunc(session.ctx, func() {
		stream.CancelRead(0)
		stream.CancelWrite(0)
	})
	defer stop()
	if err := writeFrame(stream, frame{Kind: "attached"}, nil); err != nil {
		return err
	}
	return s.drive(session, stream, false)
}

func (s *stageServer) drive(session *stageSession, upstream *quic.Stream, ingress bool) error {
	var downstream *link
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
		if ingress && (message.Kind == "snapshot" || message.Kind == "restore") && len(payload) == 0 {
			if err := s.exchangeCheckpoint(session, upstream, message); err != nil {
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
		if !ingress && len(payload) != message.Count*s.info.Hidden*4 {
			return errors.New("invalid activation payload")
		}

		message.Kind = "forward"
		kind := "activation"
		if session.next == "" {
			kind = "result"
		}
		reply, data, err := session.forward(message, payload, kind)
		if err != nil {
			return err
		}
		if session.next == "" {
			_ = session.control.SetWriteDeadline(time.Now().Add(operationTimeout))
			if err := writeFrame(session.control, reply, nil); err != nil {
				return err
			}
		} else {
			if downstream == nil {
				downstream, err = s.credentials.connect(session.ctx, session.next)
				if err != nil {
					return err
				}
				downstream.deadline()
				if err := writeFrame(downstream.stream, frame{Kind: "attach", Session: session.id}, nil); err != nil {
					return err
				}
				if _, _, err := expectFrame(downstream.stream, "attached"); err != nil {
					return err
				}
			}
			downstream.deadline()
			if err := writeFrame(downstream.stream, reply, data); err != nil {
				return err
			}
			if _, _, err := expectFrame(downstream.stream, "ack"); err != nil {
				return err
			}
		}
		_ = upstream.SetWriteDeadline(time.Now().Add(operationTimeout))
		if err := writeFrame(upstream, frame{Kind: "ack"}, nil); err != nil {
			return err
		}
	}
}

func (session *stageSession) forward(message frame, payload []byte, replyKind string) (frame, []byte, error) {
	session.workerIO.Lock()
	defer session.workerIO.Unlock()
	_ = session.local.SetDeadline(time.Now().Add(operationTimeout))
	if err := writeFrame(session.local, message, payload); err != nil {
		return frame{}, nil, err
	}
	return expectFrame(session.local, replyKind)
}
