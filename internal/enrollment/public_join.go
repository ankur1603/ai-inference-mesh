package enrollment

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/netip"
	"net/url"
	"sort"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func ParsePublicJoinPool(text, ownerIP string) (netip.Prefix, error) {
	pool, err := netip.ParsePrefix(text)
	owner, ownerErr := netip.ParseAddr(ownerIP)
	if err != nil || ownerErr != nil || !owner.Is4() || !owner.IsPrivate() || pool != pool.Masked() ||
		pool.Bits() < 24 || pool.Bits() > 30 || !pool.Contains(owner) {
		return netip.Prefix{}, errors.New("enter a private IPv4 subnet between /24 and /30 that contains the owner’s WireGuard address")
	}
	return pool, nil
}

const DefaultPublicJoinLimit = 8
const MaxPublicJoinLimit = 64

// ErrPublicJoinCapacity leaves an eligible public request queued for another pass.
var ErrPublicJoinCapacity = errors.New("no public membership slot is available")

func (i *Issuer) ApprovePublicJoin(request cluster.PublicJoinRequest, pool string, limit int, minimum cluster.PublicWorkerRequirements) (cluster.PublicJoinReply, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := request.Verify(i.now()); err != nil {
		return cluster.PublicJoinReply{}, err
	}
	if request.ClusterID != i.clusterID || i.invite.Body.Mode != "public" || !i.configured() || i.bootstrap.service == "" {
		return cluster.PublicJoinReply{}, errors.New("directory joining requires a public cluster with managed WireGuard")
	}
	if !request.Matches(minimum) {
		return cluster.PublicJoinReply{}, errors.New("the device does not meet the current minimum resources")
	}
	endpoint, _ := url.Parse(i.invite.Body.Endpoint)
	prefix, err := ParsePublicJoinPool(pool, endpoint.Hostname())
	if err != nil {
		return cluster.PublicJoinReply{}, err
	}
	if limit == 0 {
		limit = DefaultPublicJoinLimit
	}
	if limit < 1 || limit > MaxPublicJoinLimit {
		return cluster.PublicJoinReply{}, errors.New("invalid public join limit")
	}
	now := i.now()
	active := make(map[string]bool)
	for _, member := range i.entries {
		if member.TicketID != "" && member.Status.State != Rejected && !member.pastRetention(now) {
			active[member.TicketID] = true
		}
	}
	count := 0
	for id, record := range i.bootstrap.records {
		if record.PublicJoin == nil {
			continue
		}
		if record.PublicJoin.ID == request.ID {
			if record.Ticket.Body.Expires <= now.Unix() {
				return cluster.PublicJoinReply{}, errors.New("this device invite expired")
			}
			return cluster.PublicJoinReply{Decision: "approved", Sealed: record.SealedInvite}, nil
		}
		if active[id] || max(record.Ticket.Body.Expires, record.GrantExpires) > now.Unix() {
			count++
		}
	}
	if count >= limit {
		return cluster.PublicJoinReply{}, ErrPublicJoinCapacity
	}

	// Skip the network and broadcast addresses and keep allocation serialized
	// with the existing private-invite and membership reservations.
	for ip := prefix.Addr().Next(); prefix.Contains(ip.Next()); ip = ip.Next() {
		if ip.String() == endpoint.Hostname() {
			continue
		}
		sealed, err := i.deviceInvite(request.Name, ip.String(), &request)
		if errors.Is(err, errAddressReserved) || errors.Is(err, errAddressAssigned) {
			continue
		}
		if err != nil {
			return cluster.PublicJoinReply{}, err
		}
		return cluster.PublicJoinReply{Decision: "approved", Sealed: sealed}, nil
	}
	return cluster.PublicJoinReply{}, ErrPublicJoinCapacity
}

// RunPublicJoinGrants completes grants for approved directory join requests
// once the device has presented the individually delivered bootstrap ticket.
func (i *Issuer) RunPublicJoinGrants(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		i.finishPublicJoinGrants(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (i *Issuer) finishPublicJoinGrants(ctx context.Context) {
	i.mu.Lock()
	s := i.bootstrap
	var pending []reservation
	if i.configured() {
		for _, r := range s.records {
			if r.PublicJoin != nil && !r.Published && r.Ticket.Body.Expires > i.now().Unix() &&
				r.Gateway == i.invite.Body.Directory.PrimaryURL {
				pending = append(pending, r)
			}
		}
	}
	i.mu.Unlock()
	sort.Slice(pending, func(a, b int) bool { return pending[a].Ticket.Body.Expires < pending[b].Ticket.Body.Expires })
	for _, r := range pending {
		if ctx.Err() != nil {
			return
		}
		state, err := s.gateway(ctx, r, nil)
		if err != nil || len(state.PeerKey) == 0 {
			continue
		}
		if err := i.DecideTunnel(ctx, r.Ticket.Body.ID, base64.StdEncoding.EncodeToString(state.PeerKey), state.WireGuardKey, true); err != nil && ctx.Err() == nil {
			log.Printf("pending public join gateway grant: %v", err)
		}
	}
}
