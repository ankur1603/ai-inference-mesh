package federation

import (
	"bytes"
	"context"
	"sync"
	"time"
)

// MobileSession owns one foreground permission. A platform adapter must
// re-read membership and revocation state on wake, then call Select again.
// No selection, session or permission survives a process restart.
type MobileSession struct {
	mu     sync.Mutex
	mesh   string
	cancel context.CancelFunc
}

func (m *MobileSession) Suspend() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clear()
}
func (m *MobileSession) clear() {
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel = nil
	m.mesh = ""
}
func (m *MobileSession) Withdraw(mesh string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mesh == mesh {
		m.clear()
	}
}

// Select verifies one directed permission before replacing an active
// session. Caller supplies the authenticated local membership public key.
// Inbound service requires a worker role verified by the enrollment adapter.
func (m *MobileSession) Select(parent context.Context, mesh string, local []byte, worker bool, c Candidate, now time.Time) (context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	p, err := Permit(c.Raw, c.Trust, now)
	if err != nil || mesh != p.Pair.Body.Mesh {
		return nil, ErrDenied
	}
	pair := p.Pair.Body
	if !bytes.Equal(local, pair.From.Signing) && !(worker && bytes.Equal(local, pair.To.Signing)) {
		return nil, ErrDenied
	}
	cutoff := min(pair.Expires, c.Trust.Until, p.Endpoint.Body.Issued+int64(EndpointLease/time.Second)) - int64(2*ClockBound/time.Second)
	remaining := time.Unix(cutoff, 0).Sub(now)
	if remaining <= 0 {
		return nil, ErrDenied
	}
	m.clear()
	active, cancel := context.WithTimeout(parent, remaining)
	m.mesh, m.cancel = mesh, cancel
	return active, nil
}
