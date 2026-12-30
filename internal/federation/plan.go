package federation

import (
	"bytes"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// These are preflight requirements, not assertions about any supported OS.
type Capabilities struct {
	ServiceFilter, BlockForwarding, BlockIPv6, Rollback, VerifiedRoutes bool
}
type Candidate struct {
	Raw   []byte
	Trust Trust
}
type Authorization struct {
	Mesh          string
	Epoch, Serial uint64
	Source        string
	Port          uint16
	Deadline      int64
}
type Peer struct {
	Host        netip.Prefix
	Tunnel      [32]byte
	UDP         string
	Permissions []Authorization
}

var ErrConflict = errors.New("shared routing unavailable")

// Plan validates a complete replacement set. The caller must omit withdrawn
// memberships and provide all unrelated LAN and VPN prefixes, excluding
// ordinary internet defaults. No host configuration is read or changed.
func Plan(caps Capabilities, blocked []netip.Prefix, in []Candidate, now time.Time) ([]Peer, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if !caps.ServiceFilter || !caps.BlockForwarding || !caps.BlockIPv6 || !caps.Rollback || !caps.VerifiedRoutes {
		return nil, ErrConflict
	}
	peers := map[[32]byte]*Peer{}
	routes := map[netip.Addr][32]byte{}
	type generation struct {
		mesh          string
		epoch, serial uint64
	}
	type issuer struct {
		authority, origin string
		epoch             uint64
	}
	issuers := map[string]issuer{}
	seen := map[generation][]byte{}
	var local [32]byte
	for i, c := range in {
		p, err := Permit(c.Raw, c.Trust, now)
		if err != nil {
			return nil, err
		}
		q, e := p.Pair.Body, p.Endpoint.Body
		pin := issuer{q.Authority, p.Binding.Body.Origin, q.Epoch}
		if prior, ok := issuers[q.Mesh]; ok && prior != pin {
			return nil, ErrConflict
		}
		issuers[q.Mesh] = pin
		id := generation{q.Mesh, q.Epoch, q.Serial}
		if prior, ok := seen[id]; ok && !bytes.Equal(prior, c.Raw) {
			return nil, ErrConflict
		}
		seen[id] = c.Raw
		from, to := [32]byte(q.From.Tunnel), [32]byte(q.To.Tunnel)
		if i > 0 && from != local {
			return nil, ErrConflict
		}
		local = from
		src, _ := netip.ParseAddr(q.From.Address)
		dst, _ := netip.ParseAddr(q.To.Address)
		for _, prefix := range blocked {
			if !prefix.IsValid() || prefix.Addr().Is4In6() || prefix.Contains(src) || prefix.Contains(dst) {
				return nil, ErrConflict
			}
		}
		for ip, key := range map[netip.Addr][32]byte{src: from, dst: to} {
			if prev, ok := routes[ip]; ok && prev != key {
				return nil, ErrConflict
			}
			routes[ip] = key
		}
		host := netip.PrefixFrom(dst, 32)
		peer := peers[to]
		if peer == nil {
			peer = &Peer{Host: host, Tunnel: to, UDP: e.UDP}
			peers[to] = peer
		} else if peer.Host != host || peer.UDP != e.UDP {
			return nil, ErrConflict
		}
		deadline := min(q.Expires, c.Trust.Until, e.Issued+int64(EndpointLease/time.Second)) - int64(2*ClockBound/time.Second)
		a := Authorization{q.Mesh, q.Epoch, q.Serial, q.From.Address, q.Port, deadline}
		for _, old := range peer.Permissions {
			if old.Mesh == a.Mesh && old != a {
				return nil, ErrConflict
			}
		}
		if !slices.Contains(peer.Permissions, a) {
			peer.Permissions = append(peer.Permissions, a)
		}
	}
	var result []Peer
	for _, p := range peers {
		slices.SortFunc(p.Permissions, func(a, b Authorization) int { return strings.Compare(a.Mesh, b.Mesh) })
		result = append(result, *p)
	}
	slices.SortFunc(result, func(a, b Peer) int { return bytes.Compare(a.Tunnel[:], b.Tunnel[:]) })
	return result, nil
}
