package enrollment

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const requesterTicketLimit = 128

type RequesterInvite struct {
	ID      string    `json:"id"`
	Expires time.Time `json:"expires"`
}

func (i *Issuer) requesterInvitePath() string {
	return filepath.Join(filepath.Dir(i.path), "requester-invites.json")
}

func (i *Issuer) loadRequesterInvites() error {
	raw, err := os.ReadFile(i.requesterInvitePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &i.requesterInvites)
}

func (i *Issuer) saveRequesterInvites(next map[string]time.Time) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := cluster.WritePrivate(i.requesterInvitePath(), raw); err != nil {
		return err
	}
	i.requesterInvites = next
	return nil
}

// CreateRequesterInvite preauthorizes one requester without changing guest or worker enrollment.
func (i *Issuer) CreateRequesterInvite(author string, desc cluster.Descriptor) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.invite.Body.WireGuard || desc.Body.ID != i.clusterID {
		return nil, errors.New("requester invitations require the LAN cluster author")
	}
	now := i.now()
	if err := i.refreshInvite(now); err != nil {
		return nil, err
	}
	valid := make(map[string]time.Time, len(i.requesterInvites)+1)
	for id, expiry := range i.requesterInvites {
		if now.Before(expiry) {
			valid[id] = expiry
		}
	}
	if len(valid) >= requesterTicketLimit {
		return nil, errors.New("too many current requester invitations")
	}
	invite, err := i.invite.AsRequesterInvite(author, desc, now)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(invite)
	if err != nil || len(raw) > cluster.MaxInviteBytes {
		return nil, errors.New("could not encode requester invitation")
	}
	valid[identity(invite.Body.Token)] = invite.Body.Expires
	if err := i.saveRequesterInvites(valid); err != nil {
		return nil, err
	}
	return raw, nil
}

func (i *Issuer) RequesterInvites() []RequesterInvite {
	i.mu.Lock()
	defer i.mu.Unlock()
	var invites []RequesterInvite
	for id, expiry := range i.requesterInvites {
		if i.now().Before(expiry) && !i.requesterInviteUsed(id) {
			invites = append(invites, RequesterInvite{ID: id, Expires: expiry})
		}
	}
	slices.SortFunc(invites, func(a, b RequesterInvite) int { return b.Expires.Compare(a.Expires) })
	return invites
}

func (i *Issuer) RevokeRequesterInvite(id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, ok := i.requesterInvites[id]; !ok || i.requesterInviteUsed(id) {
		return errors.New("requester invitation is unavailable or already redeemed")
	}
	next := make(map[string]time.Time, len(i.requesterInvites)-1)
	for candidate, expiry := range i.requesterInvites {
		if candidate != id && i.now().Before(expiry) {
			next[candidate] = expiry
		}
	}
	return i.saveRequesterInvites(next)
}

func (i *Issuer) requesterInviteUsed(id string) bool {
	for _, entry := range i.entries {
		if entry.RequesterTicket == id {
			return true
		}
	}
	return false
}

func (i *Issuer) requesterToken(header string) (token, id string, valid bool) {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || !strings.HasPrefix(raw, "rq1-") {
		return "", "", false
	}
	id = identity(raw)
	return raw, id, !i.invite.Body.WireGuard && i.now().Before(i.requesterInvites[id])
}

func (i *Issuer) validRequesterInvite(token string, raw []byte) bool {
	invite, _, err := cluster.ParseInvite(raw, i.clusterID, i.now())
	return err == nil && invite.Body.RequesterOnly && invite.Body.Token == token &&
		invite.Body.Endpoint == i.invite.Body.Endpoint && bytes.Equal(invite.Body.CA, i.invite.Body.CA)
}
