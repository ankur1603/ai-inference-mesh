package wgservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"
)

// PeerHealth contains only facts observed by the owner's local service.
type PeerHealth struct {
	Checked    time.Time
	Handshake  *time.Time
	Recovering bool
}

func (s Setup) PeerHealth(ctx context.Context) (map[string]PeerHealth, error) {
	name, err := s.name()
	if err != nil {
		return nil, err
	}
	return readHealth(ctx, renewalSocketPath(name))
}

func renewalSocketPath(name string) string {
	return "/var/run/org.ai-inference-mesh.wireguard.tunnel." + name + ".renew.sock"
}

func readHealth(ctx context.Context, path string) (map[string]PeerHealth, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := json.NewEncoder(conn).Encode("peer-health-v1"); err != nil {
		return nil, err
	}
	var report map[string]PeerHealth
	if err := json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&report); err != nil {
		return nil, err
	}
	if report == nil {
		return nil, errors.New("missing WireGuard health report")
	}
	return report, nil
}
