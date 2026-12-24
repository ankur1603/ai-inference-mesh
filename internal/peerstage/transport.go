package peerstage

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"ai-inference-mesh/internal/telemetry"
)

const legacyProtocol = "mlx-mesh-stage/2"
const pooledProtocol = "mlx-mesh-stage/3"
const operationTimeout = 45 * time.Second

type Credentials struct {
	config       *tls.Config
	pool         *connectionPool
	wholeStreams PeerStreams
	stageStreams PeerStreams
	stageService func(string) PeerStreams
	localStreams *sync.Map
	clusterID    string
	memberLeaf   func() ([]byte, error)
	streamSlots  chan struct{}
	routeTimings *routeTimings
}

// LoadCredentials uses the same trust roots for requester and stage identities.
func LoadCredentials(ca, cert, key string) (Credentials, error) {
	pem, err := os.ReadFile(ca)
	if err != nil {
		return Credentials{}, fmt.Errorf("load peer CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return Credentials{}, errors.New("peer CA file contains no certificates")
	}
	identity, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return Credentials{}, fmt.Errorf("load peer certificate: %w", err)
	}
	return Credentials{pool: newConnectionPool(), streamSlots: make(chan struct{}, 32), routeTimings: &routeTimings{}, config: &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{pooledProtocol, legacyProtocol},
		Certificates: []tls.Certificate{identity}, RootCAs: roots,
		ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
	}}, nil
}

func (c Credentials) admitStream() (func(), bool) {
	if c.streamSlots == nil {
		return func() {}, true
	}
	select {
	case c.streamSlots <- struct{}{}:
		return func() { <-c.streamSlots }, true
	default:
		return nil, false
	}
}

// CanServe checks the serving purpose of a membership certificate.
// A requester certificate has client authentication usage only.
func (c Credentials) CanServe(raw []byte) bool {
	cert, err := x509.ParseCertificate(raw)
	if err != nil || c.config == nil {
		return false
	}
	_, err = cert.Verify(x509.VerifyOptions{Roots: c.config.RootCAs, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

func (c Credentials) requireServer() error {
	if c.config == nil || len(c.config.Certificates) == 0 || len(c.config.Certificates[0].Certificate) == 0 {
		return errors.New("missing worker certificate")
	}
	leaf, err := c.membershipLeaf()
	if err != nil {
		return err
	}
	if !c.CanServe(leaf) {
		return errors.New("membership does not allow serving as a worker")
	}
	return nil
}

func quicConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       60 * time.Second, KeepAlivePeriod: 15 * time.Second,
		MaxIncomingStreams: 8, MaxIncomingUniStreams: -1,
	}
}

// Close releases the outbound connections owned by these credentials.
func (c Credentials) Close() {
	if c.pool != nil {
		c.pool.close()
	}
}

func serveQUIC(ctx context.Context, address string, credentials Credentials, ready func(string) error,
	handle func(context.Context, *quic.Stream)) error {
	if err := credentials.requireServer(); err != nil {
		return err
	}
	listener, err := quic.ListenAddr(address, credentials.config, quicConfig())
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := ready(listener.Addr().String()); err != nil {
		return err
	}
	for {
		conn, err := listener.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go serveStreams(ctx, conn, func(ctx context.Context, stream *quic.Stream) {
			release, ok := credentials.admitStream()
			if !ok {
				return
			}
			defer release()
			handle(ctx, stream)
		})
	}
}

func serveStreams(ctx context.Context, conn *quic.Conn, handle func(context.Context, *quic.Stream)) {
	stop := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "peer stopping") })
	defer stop()
	defer conn.CloseWithError(0, "peer connection ended")
	run := func(stream *quic.Stream) {
		streamCtx, cancel := context.WithCancel(withAuthenticatedPeer(ctx, conn.ConnectionState().TLS.PeerCertificates))
		defer cancel()
		stop := context.AfterFunc(stream.Context(), cancel)
		defer stop()
		defer stream.CancelRead(0)
		defer stream.Close()
		handle(streamCtx, stream)
	}
	if conn.ConnectionState().TLS.NegotiatedProtocol == legacyProtocol {
		incoming, cancel := context.WithTimeout(ctx, 5*time.Second)
		stream, err := conn.AcceptStream(incoming)
		cancel()
		if err == nil {
			run(stream)
			// Older clients close their connection after consuming the response.
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			select {
			case <-conn.Context().Done():
			case <-ctx.Done():
			case <-timer.C:
			}
		}
		return
	}
	for {
		stream, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		go run(stream)
	}
}

type peerStream interface {
	io.ReadWriter
	SetDeadline(time.Time) error
}

type stageStream interface {
	peerStream
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func (c Credentials) serveStageStreams(ctx context.Context, address string, ready func(string) error, handle func(context.Context, stageStream)) error {
	if target, ok := strings.CutPrefix(address, "stage-p2p:"); ok {
		_, streams := c.stageTransport(target)
		if streams == nil {
			return errors.New("stage membership transport is unavailable")
		}
		return c.servePeerStreams(ctx, streams, ready, address, func(ctx context.Context, stream peerStream) {
			handle(ctx, stream.(stageStream))
		})
	}
	return serveQUIC(ctx, address, c, ready, func(ctx context.Context, stream *quic.Stream) {
		handle(ctx, stream)
	})
}

func (c Credentials) WithStageServices(resolve func(string) PeerStreams) Credentials {
	c.stageService = resolve
	return c
}

func (c Credentials) stageTransport(target string) (string, PeerStreams) {
	id, service, scoped := strings.Cut(target, "/")
	if !scoped {
		return id, c.stageStreams
	}
	if c.stageService == nil || service == "" || strings.Contains(service, "/") {
		return id, nil
	}
	return id, c.stageService(service)
}

type link struct {
	prefix         *promptPrefix
	pipelined      bool
	dynamicContext bool
	conn           *quic.Conn
	stream         peerStream
	identity       string
	cancel         func() bool
	done           sync.Once
	finish         func()
}

func (c Credentials) dial(ctx context.Context, address, purpose string) (_ *quic.Conn, err error) {
	ctx, finish := telemetry.Start(ctx, "quic.handshake", telemetry.String("purpose", purpose))
	defer func() {
		finish(err)
		telemetry.QUICConnection(ctx, purpose, err)
	}()
	conn, err := quic.DialAddr(ctx, address, c.config.Clone(), quicConfig())
	if err != nil {
		return nil, fmt.Errorf("dial peer %s: %w", address, err)
	}
	return conn, nil
}

func (c Credentials) connect(ctx context.Context, address, purpose string) (*link, error) {
	if c.localStreams != nil {
		if value, ok := c.localStreams.Load(address); ok {
			return value.(*localPeerListener).open(ctx)
		}
	}
	if target, ok := strings.CutPrefix(address, "stage-p2p:"); ok {
		id, streams := c.stageTransport(target)
		return c.connectPeerStream(ctx, streams, id, purpose)
	}
	if id, ok := strings.CutPrefix(address, "p2p:"); ok {
		return c.connectPeerStream(ctx, c.wholeStreams, id, purpose)
	}
	var streamErr error
	for attempt := 0; attempt < 2; attempt++ {
		conn, release, err := c.acquire(ctx, address, purpose)
		if err != nil {
			return nil, err
		}
		stream, err := conn.OpenStreamSync(ctx)
		if err != nil {
			release()
			if ctx.Err() != nil || conn.Context().Err() == nil {
				return nil, err
			}
			streamErr = err
			continue
		}
		abort := func() {
			stream.CancelRead(0)
			stream.CancelWrite(0)
		}
		return &link{conn: conn, stream: stream, identity: fingerprint(conn.ConnectionState().TLS.PeerCertificates), cancel: context.AfterFunc(ctx, abort), finish: func() {
			abort()
			release()
		}}, nil
	}
	return nil, streamErr
}

type peerIdentityKey struct{}

func fingerprint(certs []*x509.Certificate) string {
	if len(certs) == 0 {
		return ""
	}
	hash := sha256.Sum256(certs[0].RawSubjectPublicKeyInfo)
	return hex.EncodeToString(hash[:])
}

func validPeerFingerprint(value string) bool {
	bytes, err := hex.DecodeString(value)
	return err == nil && len(bytes) == sha256.Size
}

func authenticatedPeer(ctx context.Context) string {
	value, _ := ctx.Value(peerIdentityKey{}).(string)
	return value
}

func withAuthenticatedPeer(ctx context.Context, certs []*x509.Certificate) context.Context {
	return context.WithValue(ctx, peerIdentityKey{}, fingerprint(certs))
}

func (c Credentials) warm(ctx context.Context, address string) {
	if c.pool == nil || strings.HasPrefix(address, "stage-p2p:") {
		return
	}
	_, release, err := c.acquire(ctx, address, "activation")
	if err == nil {
		release()
	}
}

func (l *link) close() {
	l.done.Do(func() {
		l.cancel()
		l.finish()
	})
}

func (l *link) deadline() {
	_ = l.stream.SetDeadline(time.Now().Add(operationTimeout))
}
