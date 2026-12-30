// Package federation evaluates proposed v1 connectivity permissions offline.
// It has no host privileges, storage, network or runtime integration.
package federation

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	MaxLease      = 24 * time.Hour
	RefreshAfter  = 12 * time.Hour
	ClockBound    = time.Minute
	EndpointLease = 30 * time.Minute
	maxBytes      = 16 << 10
)

var ErrDenied = errors.New("federated permission denied")

// Field order is part of the wire encoding. Times are Unix seconds.
type Binding struct {
	Version         int
	Mesh            string
	Authority       []byte
	Origin          string
	Epoch           uint64
	Issued, Expires int64
}
type Device struct {
	Signing, Tunnel []byte
	Address         string
}
type Pair struct {
	Version         int
	Mesh, Authority string
	Epoch, Serial   uint64
	From, To        Device
	Service         string
	Port            uint16
	Issued, Expires int64
}
type Endpoint struct {
	Version       int
	Mesh          string
	Epoch, Serial uint64
	UDP           string
	Issued        int64
}
type Signed[T any] struct {
	Body      T
	Signature []byte
}
type Proof struct {
	Binding  Signed[Binding]
	Pair     Signed[Pair]
	Endpoint Signed[Endpoint]
}

// Trust must be constructed locally from authenticated state. Never deserialize
// it from the directory. Until is the minimum membership and VPN grant expiry
// for both devices. Epoch and Serial are exact current approved generations.
type Trust struct {
	Owner, Authority []byte
	AllowedUDP       string // independently screened egress destination
	Origin           string
	Epoch, Serial    uint64
	From, To         Device
	Service          string
	Port             uint16
	Until            int64
	LastEndpoint     Endpoint
	Revoked          bool
}

func fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}
func message(kind string, body any) []byte {
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	} // only fixed wire structs
	return append([]byte("mesh-connect/v1/"+kind+"\x00"), raw...)
}
func validKey(key []byte) bool {
	return len(key) == 32 && [32]byte(key) != [32]byte{}
}
func verify[T any](kind string, s Signed[T], key []byte) bool {
	return validKey(key) && ed25519.Verify(key, message(kind, s.Body), s.Signature)
}
func sameDevice(a, b Device) bool {
	ip, err := netip.ParseAddr(a.Address)
	return err == nil && ip.Is4() && ip.IsPrivate() && a.Address == b.Address &&
		validKey(a.Signing) && validKey(a.Tunnel) && bytes.Equal(a.Signing, b.Signing) && bytes.Equal(a.Tunnel, b.Tunnel)
}
func originOK(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && origin == "https://"+u.Host &&
		strings.ToLower(origin) == origin && !strings.ContainsAny(origin, "%\\")
}

// Permit returns the verified statement only on complete success. Callers
// persist its endpoint watermark before applying any corresponding route.
func Permit(raw []byte, t Trust, now time.Time) (Proof, error) {
	var p Proof
	if len(raw) > maxBytes || json.Unmarshal(raw, &p) != nil {
		return Proof{}, ErrDenied
	}
	canonical, err := json.Marshal(p)
	if err != nil || !bytes.Equal(raw, canonical) || !permitted(p, t, now) {
		return Proof{}, ErrDenied
	}
	return p, nil
}

func permitted(p Proof, t Trust, now time.Time) bool {
	b, q, e := p.Binding.Body, p.Pair.Body, p.Endpoint.Body
	if now.Unix() <= 0 || t.Revoked || t.Epoch == 0 || t.Serial == 0 || b.Version != 1 || q.Version != 1 || e.Version != 1 ||
		!verify("binding", p.Binding, t.Owner) || !verify("pair", p.Pair, t.Owner) || !verify("endpoint", p.Endpoint, t.To.Signing) {
		return false
	}
	if b.Mesh != fingerprint(t.Owner) || q.Mesh != b.Mesh || e.Mesh != b.Mesh || b.Epoch != t.Epoch || q.Epoch != t.Epoch || e.Epoch != t.Epoch ||
		q.Serial != t.Serial || e.Serial != q.Serial || !validKey(b.Authority) || !bytes.Equal(b.Authority, t.Authority) ||
		q.Authority != fingerprint(b.Authority) || b.Origin != t.Origin || !originOK(b.Origin) {
		return false
	}
	if !sameDevice(q.From, t.From) || !sameDevice(q.To, t.To) || q.From.Address == q.To.Address ||
		bytes.Equal(q.From.Signing, q.To.Signing) || bytes.Equal(q.From.Tunnel, q.To.Tunnel) ||
		q.Service != t.Service || q.Service != "inference-tcp" || q.Port == 0 || q.Port != t.Port {
		return false
	}
	// A clock can lag by ClockBound. Expire conservatively and never extend
	// a deadline with a skew grace period.
	latest := now.Add(ClockBound).Unix()
	deadline := now.Add(2 * ClockBound).Unix()
	if b.Issued <= 0 || b.Issued > q.Issued || q.Issued > e.Issued || e.Issued > latest ||
		q.Expires > b.Expires || q.Expires-q.Issued > int64(MaxLease/time.Second) ||
		q.Expires <= q.Issued || deadline >= q.Expires || deadline >= t.Until || e.Issued <= deadline-int64(EndpointLease/time.Second) {
		return false
	}
	if t.LastEndpoint.Issued > e.Issued || t.LastEndpoint.Issued == e.Issued && t.LastEndpoint != e {
		return false
	}
	addr, err := netip.ParseAddrPort(e.UDP)
	return e.UDP == t.AllowedUDP && err == nil && addr.String() == e.UDP && addr.Port() != 0 && addr.Addr().Is4() && addr.Addr().IsGlobalUnicast() && !addr.Addr().IsPrivate()
}
