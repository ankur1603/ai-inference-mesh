package cluster

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"time"

	"golang.org/x/crypto/nacl/box"
)

const PublicJoinLifetime = 30 * time.Minute

type PublicJoinRequest struct {
	ClusterID string                   `json:"cluster_id"`
	ID        string                   `json:"id"`
	DeviceKey [32]byte                 `json:"device_key"`
	Name      string                   `json:"name"`
	Resources PublicWorkerRequirements `json:"resources"`
	ExpiresAt time.Time                `json:"expires_at"`
}

func NewPublicJoinRequest(clusterID, name string, resources PublicWorkerRequirements, now time.Time) (PublicJoinRequest, [32]byte, error) {
	pub, key, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return PublicJoinRequest{}, [32]byte{}, err
	}
	request := PublicJoinRequest{ClusterID: clusterID, ID: fingerprint(pub[:]), DeviceKey: *pub,
		Name: name, Resources: resources, ExpiresAt: now.UTC().Add(PublicJoinLifetime)}
	return request, *key, request.Verify(now)
}

func (r PublicJoinRequest) Verify(now time.Time) error {
	if len(r.ClusterID) != 64 || r.ID != fingerprint(r.DeviceKey[:]) || r.DeviceKey == ([32]byte{}) ||
		!validListingText(r.Name, 80) || !r.ExpiresAt.After(now) || r.ExpiresAt.After(now.Add(PublicJoinLifetime+time.Minute)) {
		return errors.New("invalid or expired public join request")
	}
	// Reject invalid peer keys before passing them to the sealed-box implementation.
	curve := ecdh.X25519()
	public, err := curve.NewPublicKey(r.DeviceKey[:])
	if err != nil {
		return errors.New("invalid public join device key")
	}
	probe, _ := curve.NewPrivateKey(make([]byte, 32))
	if _, err := probe.ECDH(public); err != nil {
		return errors.New("invalid public join device key")
	}
	resources := r.Resources
	if (resources.Runtime != "mlx" && resources.Runtime != "llama.cpp") || resources.WeightsMiB < 1 ||
		resources.WeightsMiB > 1<<20 || resources.DiskMiB < 1 || resources.DiskMiB > 1<<20 || resources.CPUThreads < 1 ||
		resources.CPUThreads > 1<<16 {
		return errors.New("choose a supported runtime and valid worker budgets")
	}
	return nil
}

func (r PublicJoinRequest) Matches(min PublicWorkerRequirements) bool {
	return (min.Runtime == "" || r.Resources.Runtime == min.Runtime) &&
		r.Resources.WeightsMiB >= min.WeightsMiB && r.Resources.DiskMiB >= min.DiskMiB && r.Resources.CPUThreads >= min.CPUThreads
}

// PublicJoinReply carries a device-encrypted invite or an owner denial.
type PublicJoinReply struct {
	Decision string `json:"decision"`
	Sealed   []byte `json:"sealed,omitempty"`
}

func (r PublicJoinRequest) SealInvite(raw []byte) (PublicJoinReply, error) {
	if err := r.Verify(time.Now()); err != nil {
		return PublicJoinReply{}, err
	}
	sealed, err := box.SealAnonymous(nil, raw, &r.DeviceKey, rand.Reader)
	return PublicJoinReply{Decision: "approved", Sealed: sealed}, err
}

func (r PublicJoinRequest) OpenInvite(reply PublicJoinReply, key [32]byte, now time.Time) ([]byte, error) {
	if reply.Decision != "approved" {
		return nil, errors.New("public join request is not approved")
	}
	raw, ok := box.OpenAnonymous(nil, reply.Sealed, &r.DeviceKey, &key)
	if !ok {
		return nil, errors.New("could not open the approved device invite")
	}
	invite, _, err := ParseInvite(raw, r.ClusterID, now)
	if err != nil {
		return nil, err
	}
	if invite.Body.Mode != "public" || !invite.Body.WireGuard || len(invite.Body.Bootstrap) == 0 {
		return nil, errors.New("public join requires a device-bound WireGuard invite")
	}
	return raw, nil
}

type PublicJoinCommandBody struct {
	ClusterID string          `json:"cluster_id"`
	Key       []byte          `json:"catalog_key"`
	Action    string          `json:"action"`
	Accepting bool            `json:"accepting,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	Reply     PublicJoinReply `json:"reply,omitzero"`
	ExpiresAt time.Time       `json:"expires_at"`
}

type PublicJoinCommand struct {
	Body      PublicJoinCommandBody `json:"command"`
	Signature []byte                `json:"signature"`
}

func SignPublicJoinCommand(dir, action, id string, reply PublicJoinReply, accepting bool, now time.Time) (PublicJoinCommand, error) {
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return PublicJoinCommand{}, err
	}
	key, err := loadSigningKey(dir, desc)
	if err != nil {
		return PublicJoinCommand{}, err
	}
	body := PublicJoinCommandBody{ClusterID: desc.Body.ID, Key: desc.Body.Key, Action: action, Accepting: accepting,
		RequestID: id, Reply: reply, ExpiresAt: now.UTC().Add(time.Minute)}
	raw, err := signedBytes("mlx-mesh-public-join-v1", body)
	if err != nil {
		return PublicJoinCommand{}, err
	}
	return PublicJoinCommand{Body: body, Signature: ed25519.Sign(key, raw)}, nil
}

func (c PublicJoinCommand) Verify(now time.Time) error {
	b := c.Body
	if len(b.Key) != ed25519.PublicKeySize || b.ClusterID != fingerprint(b.Key) ||
		!b.ExpiresAt.After(now) || b.ExpiresAt.After(now.Add(2*time.Minute)) {
		return errors.New("invalid or expired owner authorization")
	}
	if b.Action == "list" || b.Action == "policy" {
		if b.RequestID != "" || b.Reply.Decision != "" || len(b.Reply.Sealed) != 0 || (b.Action == "list" && b.Accepting) {
			return errors.New("invalid list authorization")
		}
	} else if b.Action != "decide" || b.Accepting || len(b.RequestID) != 64 ||
		!((b.Reply.Decision == "approved" && len(b.Reply.Sealed) > box.AnonymousOverhead && len(b.Reply.Sealed) <= MaxInviteBytes+box.AnonymousOverhead) ||
			(b.Reply.Decision == "declined" && len(b.Reply.Sealed) == 0)) {
		return errors.New("invalid join decision")
	}
	raw, err := signedBytes("mlx-mesh-public-join-v1", b)
	if err != nil || !ed25519.Verify(b.Key, raw, c.Signature) {
		return errors.New("invalid owner authorization signature")
	}
	return nil
}
