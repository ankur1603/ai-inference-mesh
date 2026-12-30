package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/ownerkey"
	"ai-inference-mesh/internal/wgservice"
)

type ownerTunnel interface {
	Prepare(context.Context, wgservice.Setup) error
	Status(context.Context, wgservice.Setup) string
	InstallOwner(context.Context, wgservice.Setup, json.RawMessage) error
	Renew(context.Context, wgservice.Setup, json.RawMessage) error
	Control(context.Context, wgservice.Setup, bool) error
}
type ownerProvisioner struct {
	grantDays int
	tunnel    ownerTunnel
	key       func(string, string, ed25519.PrivateKey) (ed25519.PrivateKey, error)
	verify    func(context.Context, wgservice.Setup, json.RawMessage) error
	register  func(context.Context, string, string) error
	bound     func(net.IP) bool
}
type ownerLease struct {
	IP, Authority         string
	PrimaryURL, BackupURL string
	Expires               int64
}

func readOwnerLease(dir string) (ownerLease, error) {
	var l ownerLease
	b, e := os.ReadFile(filepath.Join(dir, "lease.json"))
	if e != nil {
		return l, e
	}
	if json.Unmarshal(b, &l) != nil || !cluster.ValidWireGuardIP(l.IP) || l.Authority == "" {
		return l, errors.New("invalid managed owner lease")
	}
	return l, nil
}
func saveOwnerLease(dir string, l ownerLease) error {
	b, e := json.Marshal(l)
	if e != nil {
		return e
	}
	return cluster.WritePrivate(filepath.Join(dir, "lease.json"), b)
}

func ownerService(binary string) (ownerProvisioner, error) {
	c, e := wgservice.Open(binary)
	if e != nil {
		return ownerProvisioner{}, e
	}
	return ownerProvisioner{tunnel: c, key: ownerkey.Prepare, bound: ipCanBind, register: registerAuthority,
		verify: func(ctx context.Context, s wgservice.Setup, g json.RawMessage) error {
			return enrollment.CheckOwnerDirectory(ctx, http.DefaultClient, s, g)
		}}, nil
}

// Registration is a deployment privilege. Only an operator-configured local
// executable can perform it. No endpoint, executable or credential comes from an invite.
func registerAuthority(ctx context.Context, origin, pub string) error {
	path := os.Getenv("MESH_WIREGUARD_REGISTER")
	if !filepath.IsAbs(path) {
		return enrollment.ErrUnregistered
	}
	if err := exec.CommandContext(ctx, path, origin, pub).Run(); err != nil {
		return errors.New("directory registration failed. Check the owner’s registration credentials and retry")
	}
	return nil
}
func (p ownerProvisioner) apply(ctx context.Context, dir string, d cluster.WireGuardDirectory, source ed25519.PrivateKey) (ownerLease, cluster.WireGuardDirectory, error) {
	var l ownerLease
	fail := func(e error) (ownerLease, cluster.WireGuardDirectory, error) {
		return ownerLease{}, cluster.WireGuardDirectory{}, e
	}
	d, err := d.NormalizeOrigins()
	if err != nil {
		return fail(err)
	}
	k, err := p.key(dir, d.AuthorityKey, source)
	if err != nil {
		return fail(err)
	}
	d.AuthorityKey = base64.StdEncoding.EncodeToString(k[32:])
	d, err = d.Normalize()
	if err != nil {
		return fail(err)
	}
	l, err = readOwnerLease(dir)
	if errors.Is(err, os.ErrNotExist) {
		l.Authority = d.AuthorityKey
		for last := 10; last <= 254; last++ {
			ip := fmt.Sprintf("10.77.0.%d", last)
			if !p.bound(net.ParseIP(ip)) {
				l.IP = ip
				break
			}
		}
		if l.IP == "" {
			return fail(errors.New("no available owner tunnel address"))
		}
		if err = saveOwnerLease(dir, l); err != nil {
			return fail(err)
		}
	} else if err != nil {
		return fail(err)
	} else if l.Authority != d.AuthorityKey {
		return fail(errors.New("saved owner grant belongs to another authority"))
	}
	if l.PrimaryURL != "" && (l.PrimaryURL != d.PrimaryURL || l.BackupURL != d.BackupURL) {
		return fail(errors.New("use the original directory for this managed tunnel"))
	}
	s := enrollment.OwnerSetup(dir, d)
	if err = p.tunnel.Prepare(ctx, s); err != nil {
		return fail(err)
	}
	g, expires, err := enrollment.OwnerGrant(k, s, l.IP, time.Now(), p.grantDays)
	if err != nil {
		return fail(err)
	}
	err = p.verify(ctx, s, g)
	if errors.Is(err, enrollment.ErrUnregistered) && l.Expires == 0 {
		if err = p.register(ctx, d.PrimaryURL, d.AuthorityKey); err != nil {
			return fail(err)
		}
		err = p.verify(ctx, s, g)
	}
	if err != nil {
		return fail(err)
	}
	// Bind a verified directory before an administrator prompt can interrupt setup.
	if l.PrimaryURL == "" {
		l.PrimaryURL, l.BackupURL = d.PrimaryURL, d.BackupURL
		if err = saveOwnerLease(dir, l); err != nil {
			return fail(err)
		}
	}
	state := p.tunnel.Status(ctx, s)
	switch state {
	case "not installed":
		if p.bound(net.ParseIP(l.IP)) {
			return fail(errors.New("owner address is already in use"))
		}
		if err = p.tunnel.InstallOwner(ctx, s, g); err != nil {
			return fail(err)
		}
		l.Expires = expires
	case "running", "waiting", "stopped":
		if l.Expires == 0 || l.Expires <= time.Now().Add(4*time.Hour).Unix() {
			if err = p.tunnel.Renew(ctx, s, g); err != nil {
				return fail(err)
			}
			l.Expires = expires
		} else if state == "stopped" {
			if err = p.tunnel.Control(ctx, s, true); err != nil {
				return fail(err)
			}
		}
	default:
		return fail(errors.New("cannot check the owner tunnel service. Verify the installed companion"))
	}
	if err = saveOwnerLease(dir, l); err != nil {
		return fail(err)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for !p.bound(net.ParseIP(l.IP)) {
		select {
		case <-wait.Done():
			return fail(errors.New("the owner tunnel has not acquired its address yet. Retry managed setup"))
		case <-time.After(250 * time.Millisecond):
		}
	}
	return l, d, nil
}
func (d *devicePortal) managedDir() string { return filepath.Join(d.dir, "managed-wireguard") }

func (d *devicePortal) configureTunnel(ctx context.Context, settings *ownerSettings) error {
	if !ownerkey.Available {
		return errors.New("managed WireGuard requires the macOS Keychain build")
	}
	p, e := ownerService(d.ownerCompanion)
	if e != nil {
		return e
	}
	p.grantDays = settings.WireGuardGrantDays
	var source ed25519.PrivateKey
	if _, e = os.Stat(filepath.Join(d.managedDir(), "account")); errors.Is(e, os.ErrNotExist) {
		path := os.Getenv("MESH_WIREGUARD_AUTHORITY_KEY")
		if path == "" {
			path = filepath.Join(d.author(), "enrollment", "wireguard-authority.key")
		}
		if _, e = os.Lstat(path); e == nil {
			source, e = ownerkey.ReadFile(path)
			if e != nil {
				return e
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	l, conf, e := p.apply(ctx, d.managedDir(), settings.Directory, source)
	if e != nil {
		return e
	}
	settings.WireGuard, settings.ManagedTunnel, settings.IP, settings.Directory = true, true, l.IP, conf
	return nil
}

func (d *devicePortal) renewOwner() {
	tick := time.NewTicker(15 * time.Minute)
	defer tick.Stop()
	for {
		d.mu.Lock()
		if d.owner != nil && d.owner.ManagedTunnel && !d.owner.Stopped && !d.stopping && !d.provisioning {
			l, e := readOwnerLease(d.managedDir())
			if e == nil && l.IP == d.owner.IP && l.Authority == d.owner.Directory.AuthorityKey && l.Expires <= time.Now().Add(4*time.Hour).Unix() {
				settings := *d.owner
				e = d.provision(wgservice.Unattended(d.ctx), &settings)
				if e != nil {
					d.tunnelError = "Owner grant renewal failed. " + e.Error()
				} else {
					d.tunnelError = ""
				}
			}
		}
		d.mu.Unlock()
		select {
		case <-d.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Called with d.mu held. Keep the portal available while macOS requests approval.
func (d *devicePortal) provision(ctx context.Context, settings *ownerSettings) error {
	previous := d.owner
	d.provisioning = true
	d.mu.Unlock()
	err := d.configureTunnel(ctx, settings)
	d.mu.Lock()
	d.provisioning = false
	if previous != d.owner || d.stopping {
		return errors.New("cluster settings changed. Retry managed setup")
	}
	return err
}
