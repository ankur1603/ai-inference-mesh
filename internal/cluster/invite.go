package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

const MaxInviteBytes = 128 << 10
const RequesterInviteLifetime = 10 * time.Minute
const inviteDomain = "mlx-mesh-enrollment-v1"

// Invite binds an enrollment endpoint and policy to a trusted cluster ID.
type Invite struct {
	Body struct {
		Version       int                `json:"version"`
		Descriptor    []byte             `json:"descriptor"`
		Endpoint      string             `json:"endpoint"`
		CA            []byte             `json:"ca"`
		Seeds         []string           `json:"seeds"`
		Mode          string             `json:"mode"`
		Token         string             `json:"token"`
		Expires       time.Time          `json:"expires"`
		WireGuard     bool               `json:"wireguard,omitempty"`
		Directory     WireGuardDirectory `json:"wireguard_directory,omitzero"`
		Bootstrap     json.RawMessage    `json:"wireguard_bootstrap,omitempty"`
		RequesterOnly bool               `json:"requester_only,omitempty"`
	} `json:"invite"`
	Signature       []byte           `json:"signature"`
	PublicDirectory *inviteDirectory `json:"public_directory,omitempty"`
}

// Keep directory settings separately signed so older versions can still
// verify the unchanged enrollment body and import the invite.
type inviteDirectory struct {
	URL       string `json:"url"`
	Signature []byte `json:"signature"`
}

func (i Invite) directoryMessage() ([]byte, error) {
	raw := i.PublicDirectory.URL
	u, err := url.Parse(raw)
	if len(raw) > 2048 || strings.TrimSpace(raw) != raw || err != nil || u.Scheme != "https" ||
		u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid invitation public directory URL")
	}
	return signedBytes("mesh-invite-public-directory-v1", struct {
		URL    string `json:"url"`
		Invite []byte `json:"invite_signature"`
	}{raw, i.Signature})
}

// DiscoveryURL returns a verified directory from a saved invitation. The
// directory remains usable after the invite's enrollment deadline.
func (i Invite) DiscoveryURL(expectedID string) (string, error) {
	if i.PublicDirectory == nil {
		return "", nil
	}
	desc, err := VerifyDescriptor(i.Body.Descriptor, expectedID)
	if err != nil {
		return "", err
	}
	if err := i.verifyDirectory(desc); err != nil {
		return "", err
	}
	return i.PublicDirectory.URL, nil
}

func (i Invite) verifyDirectory(desc Descriptor) error {
	message, err := i.directoryMessage()
	if err != nil {
		return err
	}
	if !ed25519.Verify(desc.Body.Key, message, i.PublicDirectory.Signature) {
		return errors.New("invalid invitation public directory signature")
	}
	return nil
}

// AsRequesterInvite creates a short-lived private LAN invitation for one requester.
func (i Invite) AsRequesterInvite(author string, desc Descriptor, now time.Time) (Invite, error) {
	i.Body.RequesterOnly = true
	i.Body.Mode = "private"
	i.Body.Token = "rq1-" + rand.Text()
	i.Body.Expires = now.Add(RequesterInviteLifetime).UTC()
	return i.sign(author, desc, now)
}

func NewInvite(dir, endpoint, mode string, ca []byte, seeds []string, expires time.Time) (Invite, error) {
	return NewNetworkInvite(dir, endpoint, mode, ca, seeds, expires, InviteNetwork{})
}

type InviteNetwork struct {
	WireGuard          bool
	Directory          WireGuardDirectory
	PublicDirectoryURL string
}

// NewNetworkInvite signs the address policy alongside the enrollment credentials.
func NewNetworkInvite(dir, endpoint, mode string, ca []byte, seeds []string, expires time.Time, network InviteNetwork) (Invite, error) {
	var invite Invite
	invite.Body.Version, invite.Body.Endpoint, invite.Body.Mode = 1, endpoint, mode
	invite.Body.CA, invite.Body.Seeds, invite.Body.Expires = ca, seeds, expires.UTC()
	invite.Body.WireGuard, invite.Body.Directory = network.WireGuard, network.Directory
	if network.PublicDirectoryURL != "" {
		invite.PublicDirectory = &inviteDirectory{URL: network.PublicDirectoryURL}
	}
	invite.Body.Token = rand.Text()
	var err error
	invite.Body.Descriptor, err = readRecord(filepath.Join(dir, DescriptorFile))
	if err != nil {
		return invite, err
	}
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return invite, err
	}
	if len(invite.Body.Seeds) == 0 {
		invite.Body.Seeds = desc.Body.Seeds
	}
	return invite.sign(dir, desc, time.Now())
}

// WithWireGuardDirectory refreshes a live invite without changing its token or lifetime.
func (i Invite) WithWireGuardDirectory(dir string, desc Descriptor, directory WireGuardDirectory, now time.Time) (Invite, error) {
	i.Body.Directory = directory
	return i.sign(dir, desc, now)
}

// WithPublicDirectory updates a live invite without changing enrollment.
func (i Invite) WithPublicDirectory(dir string, desc Descriptor, directory string, now time.Time) (Invite, error) {
	i.PublicDirectory = nil
	if directory != "" {
		i.PublicDirectory = &inviteDirectory{URL: directory}
	}
	return i.sign(dir, desc, now)
}

// WithWireGuardBootstrap attaches an authority-issued ticket to a single-device invite.
func (i Invite) WithWireGuardBootstrap(dir string, desc Descriptor, ticket json.RawMessage, now time.Time) (Invite, error) {
	i.Body.Bootstrap = ticket
	expires, err := i.checkBootstrap(now)
	if err != nil {
		return i, err
	}
	if expires.Before(i.Body.Expires) {
		i.Body.Expires = expires
	}
	return i.sign(dir, desc, now)
}

// Keep the field names and signed bytes aligned with the companion's
// WireGuard bootstrap ticket format.
func (i Invite) checkBootstrap(now time.Time) (time.Time, error) {
	var ticket struct {
		Body struct {
			Cluster string
			ID      string
			Address string
			Expires int64
		} `json:"body"`
		Signature []byte `json:"signature"`
	}
	invalid := errors.New("invalid or expired WireGuard bootstrap ticket")
	raw := i.Body.Bootstrap
	if !i.Body.WireGuard || !i.Body.Directory.Configured() || len(raw) > 4096 || json.Unmarshal(raw, &ticket) != nil {
		return time.Time{}, invalid
	}
	key, err := base64.StdEncoding.Strict().DecodeString(i.Body.Directory.AuthorityKey)
	if err != nil || len(key) != ed25519.PublicKeySize || fingerprint(key) != ticket.Body.Cluster {
		return time.Time{}, invalid
	}
	id, err := hex.DecodeString(ticket.Body.ID)
	if err != nil || len(id) != 32 || hex.EncodeToString(id) != ticket.Body.ID || !ValidWireGuardIP(ticket.Body.Address) {
		return time.Time{}, invalid
	}
	endpoint, err := url.Parse(i.Body.Endpoint)
	if err != nil || endpoint.Hostname() == ticket.Body.Address {
		return time.Time{}, invalid
	}
	payload, err := json.Marshal(ticket.Body)
	expires := time.Unix(ticket.Body.Expires, 0).UTC()
	if err != nil || !now.Before(expires) || !ed25519.Verify(key, append([]byte("mesh-vpn/v1/bootstrap-ticket\x00"), payload...), ticket.Signature) {
		return time.Time{}, invalid
	}
	return expires, nil
}

func (i Invite) sign(dir string, desc Descriptor, now time.Time) (Invite, error) {
	if err := i.validate(now); err != nil {
		return i, err
	}
	key, err := loadSigningKey(dir, desc)
	if err != nil {
		return i, err
	}
	message, err := signedBytes(inviteDomain, i.Body)
	if err != nil {
		return i, err
	}
	i.Signature = ed25519.Sign(key, message)
	if i.PublicDirectory != nil {
		message, err := i.directoryMessage()
		if err != nil {
			return i, err
		}
		i.PublicDirectory = &inviteDirectory{URL: i.PublicDirectory.URL, Signature: ed25519.Sign(key, message)}
	}
	return i, nil
}

func ParseInvite(raw []byte, expectedID string, now time.Time) (Invite, Descriptor, error) {
	invite, desc, err := verifySignedInvite(raw, expectedID)
	if err != nil {
		return invite, desc, err
	}
	return invite, desc, invite.validate(now)
}

// ParseRecoveryInvite verifies a historical invitation solely as evidence of
// a device binding. It cannot authorize a new enrollment or change its endpoint.
func ParseRecoveryInvite(raw []byte, expectedID string) (Invite, error) {
	invite, _, err := verifySignedInvite(raw, expectedID)
	if err != nil {
		return invite, err
	}
	if len(invite.Body.Bootstrap) == 0 {
		return invite, errors.New("use the original device-specific WireGuard invite")
	}
	return invite, invite.validate(invite.Body.Expires.Add(-time.Nanosecond))
}

func verifySignedInvite(raw []byte, expectedID string) (Invite, Descriptor, error) {
	var invite Invite
	if len(raw) > MaxInviteBytes || json.Unmarshal(raw, &invite) != nil {
		return invite, Descriptor{}, errors.New("invalid Mesh invitation")
	}
	desc, err := VerifyDescriptor(invite.Body.Descriptor, expectedID)
	if err != nil {
		return invite, desc, err
	}
	message, err := signedBytes(inviteDomain, invite.Body)
	if err != nil || !ed25519.Verify(desc.Body.Key, message, invite.Signature) {
		return invite, desc, errors.New("invalid invitation signature")
	}
	if invite.PublicDirectory != nil {
		if err := invite.verifyDirectory(desc); err != nil {
			return invite, desc, err
		}
	}
	return invite, desc, nil
}

func (i Invite) validate(now time.Time) error {
	if i.Body.Version != 1 || len(i.Body.Token) < 24 || (i.Body.Mode != "private" && i.Body.Mode != "public") {
		return errors.New("invalid invitation policy")
	}
	if !now.Before(i.Body.Expires) {
		return errors.New("invitation has expired")
	}
	if i.Body.RequesterOnly && (i.Body.Mode != "private" || i.Body.WireGuard ||
		len(i.Body.Bootstrap) != 0 || i.Body.Expires.After(now.Add(RequesterInviteLifetime))) {
		return errors.New("requester invitations require a short-lived private LAN grant")
	}
	endpoint, err := url.Parse(i.Body.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return errors.New("enrollment endpoint must be an HTTPS origin")
	}
	if !x509.NewCertPool().AppendCertsFromPEM(i.Body.CA) {
		return errors.New("invalid invitation CA")
	}
	if i.Body.WireGuard && !ValidWireGuardIP(endpoint.Hostname()) {
		return errors.New("WireGuard enrollment requires a private tunnel IPv4 address")
	}
	if i.Body.Directory.Configured() {
		if !i.Body.WireGuard {
			return errors.New("WireGuard directory settings require WireGuard networking")
		}
		if normalized, err := i.Body.Directory.Normalize(); err != nil || normalized != i.Body.Directory {
			return errors.New("invalid WireGuard directory settings")
		}
	}
	if len(i.Body.Bootstrap) != 0 {
		expires, err := i.checkBootstrap(now)
		if err != nil {
			return err
		}
		if i.Body.Expires.After(expires) {
			return errors.New("invitation outlives its WireGuard bootstrap ticket")
		}
	}
	if len(i.Body.Seeds) == 0 || len(i.Body.Seeds) > 16 {
		return errors.New("provide one to sixteen discovery seeds")
	}
	for _, seed := range i.Body.Seeds {
		address, err := multiaddr.NewMultiaddr(seed)
		if err != nil {
			return err
		}
		info, err := peer.AddrInfoFromP2pAddr(address)
		if err != nil || len(info.Addrs) == 0 {
			return errors.New("discovery seed requires a network address and peer ID")
		}
		if i.Body.WireGuard {
			ip, err := info.Addrs[0].ValueForProtocol(multiaddr.P_IP4)
			if err != nil || !ValidWireGuardIP(ip) {
				return errors.New("WireGuard discovery seeds require private tunnel IPv4 addresses")
			}
		}
	}
	return nil
}

// ValidWireGuardIP matches the private IPv4 addresses assigned by mesh-vpn.
func ValidWireGuardIP(value string) bool {
	ip, err := netip.ParseAddr(value)
	return err == nil && ip.Is4() && ip.IsPrivate()
}

// WritePrivate saves a local credential or enrollment record atomically.
func WritePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return writeFile(path, data)
}
