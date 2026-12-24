package localworker

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func endpointReady(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return info.Mode().IsRegular()
	}
	return info.Mode()&os.ModeSocket != 0
}

// DialStage opens the private Unix socket or the authenticated Windows loopback endpoint.
func DialStage(ctx context.Context, path string) (net.Conn, error) {
	dialer := net.Dialer{}
	if runtime.GOOS != "windows" {
		return dialer.DialContext(ctx, "unix", path)
	}
	return DialStageLoopback(ctx, path)
}

// DialStageLoopback uses the token-protected local worker transport.
func DialStageLoopback(ctx context.Context, path string) (net.Conn, error) {
	dialer := net.Dialer{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	port, token, ok := strings.Cut(strings.TrimSpace(string(raw)), " ")
	number, err := strconv.ParseUint(port, 10, 16)
	key, keyErr := hex.DecodeString(token)
	if !ok || err != nil || number == 0 || keyErr != nil || len(key) != 32 {
		return nil, errors.New("invalid local stage endpoint")
	}
	conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(key); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return conn, nil
}
