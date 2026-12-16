package peerstage

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"ai-inference-mesh/internal/telemetry"
)

const maxPooledPeers = 32
const poolIdleTimeout = 30 * time.Second

var errPoolClosed = errors.New("peer connection pool closed")

type connectionPool struct {
	mu     sync.Mutex
	peers  map[string]*pooledConnection
	ctx    context.Context
	cancel context.CancelFunc
}

type pooledConnection struct {
	ready     chan struct{}
	conn      *quic.Conn
	err       error
	inUse     int
	idleSince time.Time
	idleTimer *time.Timer
}

func newConnectionPool() *connectionPool {
	ctx, cancel := context.WithCancel(context.Background())
	return &connectionPool{peers: make(map[string]*pooledConnection), ctx: ctx, cancel: cancel}
}

func (c Credentials) acquire(ctx context.Context, address, purpose string) (*quic.Conn, func(), error) {
	if c.pool == nil {
		return c.dedicated(ctx, address, purpose)
	}
	p := c.pool
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		p.mu.Lock()
		if p.ctx.Err() != nil {
			p.mu.Unlock()
			return nil, nil, errPoolClosed
		}
		if entry := p.peers[address]; entry != nil {
			if entry.conn == nil {
				p.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-p.ctx.Done():
					return nil, nil, errPoolClosed
				case <-entry.ready:
					if entry.err != nil && !errors.Is(entry.err, context.Canceled) && !errors.Is(entry.err, context.DeadlineExceeded) {
						return nil, nil, entry.err
					}
				}
				continue
			}
			if entry.conn.Context().Err() == nil {
				if entry.idleTimer != nil {
					entry.idleTimer.Stop()
					entry.idleTimer = nil
				}
				entry.inUse++
				p.mu.Unlock()
				telemetry.QUICPoolReuse(ctx, purpose)
				return entry.conn, func() { p.release(address, entry) }, nil
			}
			p.remove(address, entry)
		}
		if len(p.peers) >= maxPooledPeers && !p.evictIdle() {
			p.mu.Unlock()
			return c.dedicated(ctx, address, purpose)
		}
		entry := &pooledConnection{ready: make(chan struct{})}
		p.peers[address] = entry
		p.mu.Unlock()
		return c.fill(ctx, address, purpose, entry)
	}
}

func (c Credentials) fill(ctx context.Context, address, purpose string, entry *pooledConnection) (*quic.Conn, func(), error) {
	p := c.pool
	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	conn, err := c.dialObserved(dialCtx, address, purpose)
	stop()
	cancel()

	p.mu.Lock()
	defer p.mu.Unlock()
	defer close(entry.ready)
	if p.ctx.Err() != nil {
		if conn != nil {
			_ = conn.CloseWithError(0, "pool closed")
		}
		entry.err = errPoolClosed
		return nil, nil, entry.err
	}
	if err != nil {
		entry.err = err
		delete(p.peers, address)
		return nil, nil, err
	}
	if conn.ConnectionState().TLS.NegotiatedProtocol != pooledProtocol {
		delete(p.peers, address)
		return conn, closeDedicated(conn), nil
	}
	entry.conn, entry.inUse = conn, 1
	return conn, func() { p.release(address, entry) }, nil
}

func (c Credentials) dedicated(ctx context.Context, address, purpose string) (*quic.Conn, func(), error) {
	conn, err := c.dialObserved(ctx, address, purpose)
	if err != nil {
		return nil, nil, err
	}
	return conn, closeDedicated(conn), nil
}

func (c Credentials) dialObserved(ctx context.Context, address, purpose string) (*quic.Conn, error) {
	conn, err := c.dial(ctx, address, purpose)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(conn.Context(), func() {
		stats := conn.ConnectionStats()
		telemetry.QUICStats(ctx, purpose, stats.SmoothedRTT, stats.PacketsSent, stats.PacketsLost)
	})
	return conn, nil
}

func closeDedicated(conn *quic.Conn) func() {
	return func() { _ = conn.CloseWithError(0, "request ended") }
}

func (p *connectionPool) release(address string, entry *pooledConnection) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.peers[address] != entry {
		return
	}
	entry.inUse--
	if entry.inUse != 0 {
		return
	}
	entry.idleSince = time.Now()
	entry.idleTimer = time.AfterFunc(poolIdleTimeout, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.peers[address] == entry && entry.inUse == 0 && time.Since(entry.idleSince) >= poolIdleTimeout {
			p.remove(address, entry)
		}
	})
}

func (p *connectionPool) evictIdle() bool {
	var oldest *pooledConnection
	var address string
	for peer, entry := range p.peers {
		if entry.conn != nil && entry.inUse == 0 && (oldest == nil || entry.idleSince.Before(oldest.idleSince)) {
			address, oldest = peer, entry
		}
	}
	if oldest == nil {
		return false
	}
	p.remove(address, oldest)
	return true
}

// remove requires the pool mutex and is only called with the current entry.
func (p *connectionPool) remove(address string, entry *pooledConnection) {
	delete(p.peers, address)
	if entry.idleTimer != nil {
		entry.idleTimer.Stop()
	}
	if entry.conn != nil {
		_ = entry.conn.CloseWithError(0, "connection retired")
	}
}

func (p *connectionPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancel()
	for address, entry := range p.peers {
		p.remove(address, entry)
	}
}
