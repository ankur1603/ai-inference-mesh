package peerstage

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

func TestQUICPoolReusesConnectionAfterStreamCancellation(t *testing.T) {
	creds := testQUICCredentials(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	cancelled := make(chan struct{})
	address := startTestQUIC(t, ctx, cancel, creds, func(ctx context.Context, stream *quic.Stream) {
		var request [1]byte
		if _, err := io.ReadFull(stream, request[:]); err != nil {
			return
		}
		if request[0] == 'x' {
			_, _ = stream.Write(request[:])
			<-ctx.Done()
			close(cancelled)
			return
		}
		_, _ = stream.Write(request[:])
	})

	// Concurrent streams can share a connection, and cancellation only affects one.
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	first, err := creds.connect(streamCtx, address, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	if first.stream.(*quic.Stream).StreamID() != 0 {
		t.Fatalf("unexpected first stream ID %d", first.stream.(*quic.Stream).StreamID())
	}
	exchange(t, first, 'x')
	second, err := creds.connect(ctx, address, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if second.stream.(*quic.Stream).StreamID() != 4 {
		t.Fatalf("expected another stream on the first connection, got %d", second.stream.(*quic.Stream).StreamID())
	}
	stopStream()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("worker did not observe stream cancellation")
	}
	exchange(t, second, 'y')
	first.close()
	second.close()

	creds.pool.mu.Lock()
	dead := creds.pool.peers[address].conn
	creds.pool.mu.Unlock()
	_ = dead.CloseWithError(0, "test dropped connection")

	reconnected, err := creds.connect(ctx, address, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.close()
	if reconnected.stream.(*quic.Stream).StreamID() != 0 {
		t.Fatal("expected a fresh connection after the pooled connection closed")
	}
	exchange(t, reconnected, 'z')
}

func TestQUICPoolFallsBackToLegacyPeer(t *testing.T) {
	creds := testQUICCredentials(t)
	legacy := creds
	legacy.config = creds.config.Clone()
	legacy.config.NextProtos = []string{legacyProtocol}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	address := startTestQUIC(t, ctx, cancel, legacy, func(_ context.Context, stream *quic.Stream) {
		_, _ = io.CopyN(stream, stream, 1)
	})
	for range 2 {
		peer, err := creds.connect(ctx, address, "test")
		if err != nil {
			t.Fatal(err)
		}
		if peer.stream.(*quic.Stream).StreamID() != 0 {
			peer.close()
			t.Fatal("legacy peer connection was reused")
		}
		exchange(t, peer, 'l')
		peer.close()
	}
}

func exchange(t *testing.T, peer *link, message byte) {
	t.Helper()
	_ = peer.stream.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := peer.stream.Write([]byte{message}); err != nil {
		t.Fatal(err)
	}
	var reply [1]byte
	if _, err := io.ReadFull(peer.stream, reply[:]); err != nil || reply[0] != message {
		t.Fatalf("reply = %q, error = %v", reply, err)
	}
}

func startTestQUIC(t *testing.T, ctx context.Context, cancel context.CancelFunc, creds Credentials, handle func(context.Context, *quic.Stream)) string {
	t.Helper()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- serveQUIC(ctx, "127.0.0.1:0", creds, func(address string) error {
			ready <- address
			return nil
		}, handle)
	}()
	select {
	case address := <-ready:
		t.Cleanup(func() { cancel(); <-done })
		return address
	case err := <-done:
		cancel()
		if errors.Is(err, os.ErrPermission) {
			t.Skip("loopback UDP prohibited")
		}
		t.Fatal(err)
	case <-ctx.Done():
		cancel()
		t.Fatal(ctx.Err())
	}
	return ""
}

func testQUICCredentials(t *testing.T) Credentials {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "QUIC pool test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	raw, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	creds := Credentials{pool: newConnectionPool(), config: &tls.Config{
		NextProtos: []string{pooledProtocol, legacyProtocol}, MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{raw}, PrivateKey: priv}},
		RootCAs:      roots, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
	}}
	t.Cleanup(creds.Close)
	return creds
}
