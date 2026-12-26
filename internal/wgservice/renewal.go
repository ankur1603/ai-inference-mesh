package wgservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// Only absence of the live socket permits legacy renewal. A rejection from
// the service must reach the caller without a second attempt as administrator.
func renewRunningService(ctx context.Context, path string, grant json.RawMessage) (bool, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("connect to WireGuard renewal service: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(conn).Encode(grant); err != nil {
		return true, fmt.Errorf("submit WireGuard grant renewal: %w", err)
	}
	var result string
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&result); err != nil {
		return true, fmt.Errorf("read WireGuard grant renewal response: %w", err)
	}
	if result != "" {
		return true, fmt.Errorf("WireGuard renewal rejected: %s", result)
	}
	return true, nil
}
