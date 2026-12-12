package peerstage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/quic-go/quic-go"
)

const protocol = "mlx-mesh-stage/1"
const operationTimeout = 45 * time.Second

type Credentials struct {
	config *tls.Config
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
	return Credentials{config: &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{protocol},
		Certificates: []tls.Certificate{identity}, RootCAs: roots,
		ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
	}}, nil
}

func quicConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       60 * time.Second, KeepAlivePeriod: 15 * time.Second,
		MaxIncomingStreams: 1, MaxIncomingUniStreams: -1,
	}
}

type link struct {
	conn   *quic.Conn
	stream *quic.Stream
	cancel func() bool
}

func (c Credentials) connect(ctx context.Context, address string) (*link, error) {
	conn, err := quic.DialAddr(ctx, address, c.config.Clone(), quicConfig())
	if err != nil {
		return nil, fmt.Errorf("dial stage %s: %w", address, err)
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "stream setup failed")
		return nil, err
	}
	return &link{conn: conn, stream: stream, cancel: context.AfterFunc(ctx, func() {
		_ = conn.CloseWithError(0, "session ended")
	})}, nil
}

func (l *link) close() {
	l.cancel()
	_ = l.conn.CloseWithError(0, "session ended")
}

func (l *link) deadline() {
	_ = l.stream.SetDeadline(time.Now().Add(operationTimeout))
}
