package wgservice

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strconv"
)

type unattendedKey struct{}

// Unattended prevents a scheduled macOS check from opening an authorization
// dialog. A signed renewal can still use the installed service's local socket.
func Unattended(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedKey{}, true)
}

func (c *Companion) EnableRecovery(ctx context.Context, setup Setup) error {
	if runtime.GOOS != "darwin" || os.Getuid() <= 0 {
		return errors.New("automatic recovery setup requires a signed-in macOS user")
	}
	name, err := setup.name()
	if err != nil {
		return err
	}
	return elevate(ctx, c.binary, "service", "upgrade", "-name", name, "-renewal-uid", strconv.Itoa(os.Getuid()))
}
