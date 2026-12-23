package cluster

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// WireGuardDirectory is the portable discovery configuration for the companion.
// These public settings are separate from libp2p seeds and device grants.
type WireGuardDirectory struct {
	PrimaryURL   string `json:"primary_url"`
	BackupURL    string `json:"backup_url,omitempty"`
	AuthorityKey string `json:"authority_public_key"`
}

func (d WireGuardDirectory) Configured() bool {
	return d != (WireGuardDirectory{})
}

func (d WireGuardDirectory) Normalize() (WireGuardDirectory, error) {
	d.PrimaryURL = strings.TrimSpace(d.PrimaryURL)
	d.BackupURL = strings.TrimSpace(d.BackupURL)
	d.AuthorityKey = strings.TrimSpace(d.AuthorityKey)
	if !d.Configured() {
		return d, nil
	}
	d, err := d.NormalizeOrigins()
	if err != nil {
		return WireGuardDirectory{}, err
	}
	key, err := base64.StdEncoding.Strict().DecodeString(d.AuthorityKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return WireGuardDirectory{}, errors.New("enter the WireGuard directory authority's base64 Ed25519 public key")
	}
	d.AuthorityKey = base64.StdEncoding.EncodeToString(key)
	return d, nil
}

// NormalizeOrigins validates the operator-selected endpoints before generating a key.
func (d WireGuardDirectory) NormalizeOrigins() (WireGuardDirectory, error) {
	d.PrimaryURL = strings.TrimSpace(d.PrimaryURL)
	d.BackupURL = strings.TrimSpace(d.BackupURL)
	var err error
	d.PrimaryURL, err = directoryOrigin(d.PrimaryURL)
	if err != nil {
		return WireGuardDirectory{}, errors.New("enter an HTTPS origin for the primary WireGuard directory")
	}
	if d.BackupURL != "" {
		d.BackupURL, err = directoryOrigin(d.BackupURL)
		if err != nil {
			return WireGuardDirectory{}, errors.New("enter an HTTPS origin for the backup WireGuard directory")
		}
		if d.BackupURL == d.PrimaryURL {
			return WireGuardDirectory{}, errors.New("choose a different backup WireGuard directory")
		}
	}
	return d, nil
}

func directoryOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery ||
		strings.ContainsAny(value, "#\\") || strings.Contains(u.Hostname(), "%") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("expected an HTTPS origin")
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); p != "" {
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 {
			return "", errors.New("invalid HTTPS port")
		}
		host = strings.TrimSuffix(host, ":"+p)
		if port != 443 {
			host += ":" + strconv.FormatUint(port, 10)
		}
	}
	return "https://" + host, nil
}
