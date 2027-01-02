package wgservice

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
)

type Companion struct{ binary string }

// Open resolves a locally installed companion. The browser never supplies the
// executable path or any command arguments passed to the privilege prompt.
func Open(override string) (*Companion, error) {
	if override != "" {
		if !filepath.IsAbs(override) {
			return nil, errors.New("use an absolute path for the WireGuard companion")
		}
		if _, err := exec.LookPath(override); err != nil {
			return nil, err
		}
		return &Companion{binary: override}, nil
	}
	var paths []string
	if binary, err := os.Executable(); err == nil {
		name := "mesh-vpn"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		paths = append(paths, filepath.Join(filepath.Dir(binary), name))
	}
	switch runtime.GOOS {
	case "darwin", "linux":
		paths = append(paths, "/usr/local/bin/mesh-vpn", "/usr/bin/mesh-vpn")
	case "windows":
		paths = append(paths, filepath.Join(programFiles(), "AI Inference Mesh", "mesh-vpn.exe"))
	}
	for _, path := range paths {
		if _, err := exec.LookPath(path); err == nil {
			return &Companion{binary: path}, nil
		}
	}
	return nil, nil
}

type Setup struct {
	Directory     cluster.WireGuardDirectory
	PeerIP        string
	PeerProbePort int
	PeerProbeCA   []byte
	ClusterID     string
	StateDir      string
}

func (s Setup) name() (string, error) {
	if len(s.ClusterID) != 64 || strings.Trim(s.ClusterID, "0123456789abcdef") != "" {
		return "", errors.New("invalid WireGuard cluster ID")
	}
	return "m" + s.ClusterID[:10], nil
}
func (s Setup) directory() string { return filepath.Join(s.StateDir, "wireguard", s.ClusterID) }
func (s Setup) device() string    { return filepath.Join(s.directory(), "device.json") }

func (s Setup) PublicKey() string {
	if _, err := s.name(); err != nil {
		return ""
	}
	raw, err := os.ReadFile(s.device())
	if err != nil {
		return ""
	}
	var identity struct{ SigningKey []byte }
	if json.Unmarshal(raw, &identity) != nil || len(identity.SigningKey) != ed25519.PrivateKeySize {
		return ""
	}
	return base64.StdEncoding.EncodeToString(identity.SigningKey[ed25519.SeedSize:])
}

func (c *Companion) Prepare(ctx context.Context, setup Setup) error {
	if _, err := setup.name(); err != nil {
		return err
	}
	if setup.PublicKey() != "" {
		return nil
	}
	if err := os.MkdirAll(setup.directory(), 0700); err != nil {
		return err
	}
	_, err := run(ctx, c.binary, "device", "-out", setup.device())
	return err
}

func (c *Companion) Status(ctx context.Context, setup Setup) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	name, err := setup.name()
	if err != nil {
		return "unavailable"
	}
	output, err := run(ctx, c.binary, "service", "status", "-name", name)
	if err != nil {
		return "unavailable"
	}
	var state struct{ State string }
	if json.Unmarshal(output, &state) != nil || state.State == "" {
		return "unavailable"
	}
	return state.State
}

// ProbePeer checks the authenticated enrollment listener from the local tunnel
// address. The caller supplies only addresses and certificates from a verified invite.
func (s Setup) ProbePeer(ctx context.Context, localIP string) bool {
	return s.CheckPeer(ctx, localIP) == nil
}

// CheckPeer reports the failed step without exposing keys or invitation data.
func (s Setup) CheckPeer(ctx context.Context, localIP string) error {
	if !cluster.ValidWireGuardIP(localIP) || !cluster.ValidWireGuardIP(s.PeerIP) || s.PeerProbePort < 1 || s.PeerProbePort > 65535 {
		return errors.New("invalid tunnel address or owner port")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(s.PeerProbeCA) {
		return errors.New("invalid owner certificate authority")
	}
	dialer := tls.Dialer{
		NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(localIP)}},
		Config:    &tls.Config{RootCAs: roots, ServerName: s.PeerIP, MinVersion: tls.VersionTLS13},
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(s.PeerIP, strconv.Itoa(s.PeerProbePort)))
	if err != nil {
		return fmt.Errorf("owner TLS probe failed: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Now())
	_ = conn.Close()
	return nil
}

func (c *Companion) Install(ctx context.Context, setup Setup, grant json.RawMessage) error {
	if setup.PublicKey() == "" {
		return errors.New("prepare the local WireGuard identity before importing its grant")
	}
	device, err := os.ReadFile(setup.device())
	if err != nil {
		return err
	}
	spec, err := json.Marshal(struct {
		Directory     cluster.WireGuardDirectory `json:"directory"`
		Device        json.RawMessage            `json:"device"`
		Grant         json.RawMessage            `json:"grant"`
		PeerIP        string                     `json:"peer_ip"`
		PeerProbePort int                        `json:"peer_probe_port,omitempty"`
		PeerProbeCA   []byte                     `json:"peer_probe_ca,omitempty"`
		Interface     string                     `json:"advertise_interface"`
	}{setup.Directory, device, grant, setup.PeerIP, setup.PeerProbePort, setup.PeerProbeCA, "auto"})
	if err != nil {
		return fmt.Errorf("encode WireGuard service input: %w", err)
	}
	return c.apply(ctx, setup, "install", "-input", spec)
}

func (c *Companion) Renew(ctx context.Context, setup Setup, grant json.RawMessage) error {
	if runtime.GOOS == "darwin" {
		name, err := setup.name()
		if err != nil {
			return err
		}
		path := renewalSocketPath(name)
		if supported, err := renewRunningService(ctx, path, grant); supported || err != nil {
			return err
		}
	}
	if runtime.GOOS == "darwin" && ctx.Value(unattendedKey{}) == true && os.Geteuid() != 0 {
		return errors.New("WireGuard renewal service unavailable. Check local approval for automatic recovery")
	}
	return c.apply(ctx, setup, "renew", "-grant", grant)
}

func (c *Companion) Control(ctx context.Context, setup Setup, start bool) error {
	action := "stop"
	if start {
		action = "start"
	}
	name, err := setup.name()
	if err != nil {
		return err
	}
	return elevate(ctx, c.binary, "service", action, "-name", name)
}

func (c *Companion) apply(ctx context.Context, setup Setup, action, option string, data []byte) error {
	name, err := setup.name()
	if err != nil {
		return err
	}
	inputDir := setup.directory()
	if runtime.GOOS == "darwin" {
		// The privileged installer cannot read input under TCC-protected
		// locations such as Downloads, even if the portal can.
		inputDir, err = os.MkdirTemp("/private/tmp", "mesh-wireguard-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(inputDir)
	}
	file, err := os.CreateTemp(inputDir, ".service-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, written := file.Write(data)
	if err := errors.Join(written, file.Close()); err != nil {
		return err
	}
	return elevate(ctx, c.binary, "service", action, "-name", name, option, file.Name())
}

func run(ctx context.Context, binary string, args ...string) ([]byte, error) {
	// The companion reserves stdout for JSON. Diagnostics belong on stderr.
	output, err := exec.CommandContext(ctx, binary, args...).Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, fmt.Errorf("WireGuard companion: %w", err)
		}
		message := strings.TrimSpace(string(exit.Stderr))
		if len(message) > 2048 {
			message = message[:2048]
		}
		return nil, fmt.Errorf("WireGuard companion: %w %s", err, message)
	}
	return output, nil
}

// BootstrapGrant prepares the device and polls its ticket through the seed.
// A nil grant with no error means the owner has not approved the device yet.
func (c *Companion) BootstrapGrant(ctx context.Context, setup Setup, ticket json.RawMessage) (json.RawMessage, error) {
	if err := c.Prepare(ctx, setup); err != nil {
		return nil, err
	}
	if len(ticket) == 0 || len(ticket) > 4096 || !json.Valid(ticket) {
		return nil, errors.New("invalid WireGuard bootstrap ticket")
	}
	dir, err := os.MkdirTemp(setup.directory(), ".bootstrap-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ticketPath := filepath.Join(dir, "ticket.json")
	grantPath := filepath.Join(dir, "grant.json")
	if err := os.WriteFile(ticketPath, ticket, 0600); err != nil {
		return nil, err
	}
	output, err := run(ctx, c.binary, "bootstrap", "request", "-ticket", ticketPath,
		"-device", setup.device(), "-directory", setup.Directory.PrimaryURL,
		"-authority", setup.Directory.AuthorityKey, "-out", grantPath)
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(string(output)) {
	case "pending":
		return nil, nil
	case "approved":
		return os.ReadFile(grantPath)
	default:
		return nil, errors.New("unexpected WireGuard bootstrap response")
	}
}

// SignEnrollment proves possession of the local device identity without
// transferring the private key to the owner or to the gateway.
func (s Setup) SignEnrollment(payload []byte) ([]byte, error) {
	if _, err := s.name(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.device())
	if err != nil {
		return nil, errors.New("prepare this WireGuard device before enrolling")
	}
	var device struct{ SigningKey []byte }
	if json.Unmarshal(data, &device) != nil || len(device.SigningKey) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid WireGuard device identity")
	}
	return ed25519.Sign(device.SigningKey, payload), nil
}

// BindOwner sends only signed public peer information to the privileged service.
func BindOwner(ctx context.Context, name string, data []byte) error {
	return bindOwner(ctx, name, data, false)
}

// BindSavedOwner persists a signed peer on a stopped owner service.
func BindSavedOwner(ctx context.Context, name string, data []byte) error {
	if runtime.GOOS != "darwin" {
		return errors.New("saved owner WireGuard bindings require macOS")
	}
	return bindOwner(ctx, name, data, true)
}

func bindOwner(ctx context.Context, name string, data []byte, savedOnly bool) error {
	if name == "" || len(name) > 11 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return errors.New("invalid owner service name")
	}
	c, err := Open("")
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("Mesh VPN companion missing")
	}
	args := []string{"service", "bind-peer", "-name", name, "-binding", base64.StdEncoding.EncodeToString(data)}
	if savedOnly {
		args = append(args, "-saved-only")
	}
	return elevate(ctx, c.binary, args...)
}

// InstallOwner starts a managed interface before the first worker is enrolled.
func (c *Companion) InstallOwner(ctx context.Context, s Setup, grant json.RawMessage) error {
	if s.PublicKey() == "" {
		return errors.New("missing owner device identity")
	}
	device, err := os.ReadFile(s.device())
	if err != nil {
		return err
	}
	spec, err := json.Marshal(struct {
		Owner     bool                       `json:"owner"`
		Directory cluster.WireGuardDirectory `json:"directory"`
		Device    json.RawMessage            `json:"device"`
		Grant     json.RawMessage            `json:"grant"`
		Interface string                     `json:"advertise_interface"`
		LAN       bool                       `json:"advertise_lan"`
	}{true, s.Directory, device, grant, "auto", true})
	if err != nil {
		return err
	}
	return c.apply(ctx, s, "install", "-input", spec)
}
