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

// UpdateProbe updates the installed macOS service from a verified Mesh invite.
func (c *Companion) UpdateProbe(ctx context.Context, setup Setup) error {
	if runtime.GOOS != "darwin" || setup.PeerProbePort < 1 || setup.PeerProbePort > 65535 || len(setup.PeerProbeCA) == 0 {
		return errors.New("the new WireGuard health probe requires a signed macOS enrollment endpoint")
	}
	name, err := setup.name()
	if err != nil {
		return err
	}
	ca, err := os.CreateTemp("", "mesh-probe-*.pem")
	if err != nil {
		return err
	}
	defer os.Remove(ca.Name())
	_, written := ca.Write(setup.PeerProbeCA)
	if err := errors.Join(written, ca.Close()); err != nil {
		return err
	}
	return elevate(ctx, c.binary, "service", "upgrade", "-name", name,
		"-peer-probe-port", strconv.Itoa(setup.PeerProbePort), "-peer-probe-ca", ca.Name())
}
