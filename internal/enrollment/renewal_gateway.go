package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"ai-inference-mesh/internal/wgservice"
)

const renewalPath = "/v1/renewal"
const renewalOwnerPath = "/v1/renewal/owner"

// GatewayRenewalInterval leaves time in the recovery budget for the worker
// to retrieve and install a grant after the owner signs it.
const GatewayRenewalInterval = 4 * time.Minute

const (
	renewalBatchSize       = 8
	renewalBacklogInterval = 20 * time.Second
)

var ErrGrantRecoveryPending = errors.New("waiting for the cluster owner to renew the WireGuard grant through the gateway")
var ErrGrantRecoveryDeclined = errors.New("the owner declined WireGuard recovery for this device")

// These records are also used by the independently deployed WireGuard gateway.
type renewalRequest struct {
	Ticket     ticket
	PeerKey    []byte
	Nonce      string
	Issued     int64
	Membership *signedRecord[membershipProof] `json:",omitempty"`
}

type renewalDecision struct {
	Request     signedRecord[renewalRequest]
	Grant       *grant `json:",omitempty"`
	Certificate []byte `json:",omitempty"`
}

type renewalOwnerRequest struct {
	Cluster   string
	Nonce     string
	Issued    int64
	Decisions []renewalDecision `json:",omitempty"`
}

type renewalResult struct {
	Grant       *grant `json:",omitempty"`
	Declined    bool   `json:",omitempty"`
	Certificate []byte `json:",omitempty"`
}

func renewalNonce() (string, error) {
	var nonce [16]byte
	_, err := rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:]), err
}

func renewalGatewayRequest(ctx context.Context, client *http.Client, endpoint string, value any, reply any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("WireGuard renewal gateway unreachable: %w", err)
	}
	defer res.Body.Close()
	if reply == nil && res.StatusCode == http.StatusNoContent {
		return nil
	}
	if reply == nil || res.StatusCode != http.StatusOK {
		return fmt.Errorf("WireGuard renewal gateway returned HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 32<<10)).Decode(reply)
}

// RecoverTunnel requires an existing enrollment. No invite token, device
// private key, or Mesh claim is sent to the gateway.
func (j *Job) RecoverTunnel(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer) (int64, error) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	return j.recoverTunnel(ctx, setup, companion, client)
}

func (j *Job) recoverTunnel(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer, client *http.Client) (int64, error) {
	result, err := j.requestGatewayRenewal(ctx, setup, nil, client)
	if err != nil {
		return 0, err
	}
	return j.applyTunnelGrant(ctx, setup, companion, *result.Grant)
}

func (j *Job) RecoverMembership(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer) ([]byte, int64, error) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	return j.recoverMembership(ctx, setup, companion, client)
}

func (j *Job) recoverMembership(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer, client *http.Client) ([]byte, int64, error) {
	proof, err := j.membershipProof(setup.StateDir, true)
	if err != nil {
		return nil, 0, err
	}
	result, err := j.requestGatewayRenewal(ctx, setup, &proof, client)
	if err != nil {
		return nil, 0, err
	}
	expiry, err := j.applyTunnelGrant(ctx, setup, companion, *result.Grant)
	return result.Certificate, expiry, err
}

func (j *Job) requestGatewayRenewal(ctx context.Context, setup wgservice.Setup, proof *signedRecord[membershipProof], client *http.Client) (renewalResult, error) {
	var result renewalResult
	var original ticket
	if j.Status.State != Approved || json.Unmarshal(j.wireGuardRecoveryTicket(), &original) != nil ||
		original.Body.Address != j.Status.IP || original.Body.ID == "" {
		return result, errors.New("this enrollment does not support WireGuard grant recovery")
	}
	directory, err := setup.Directory.Normalize()
	if err != nil || !directory.Configured() {
		return result, errors.New("WireGuard recovery requires the enrolled directory")
	}
	peer, err := base64.StdEncoding.Strict().DecodeString(setup.PublicKey())
	if err != nil || len(peer) != ed25519.PublicKeySize {
		return result, errors.New("no enrolled WireGuard signing key")
	}
	nonce, err := renewalNonce()
	if err != nil {
		return result, err
	}
	body := renewalRequest{Ticket: original, PeerKey: peer, Nonce: nonce, Issued: time.Now().UnixMilli(), Membership: proof}
	data, _ := json.Marshal(body)
	sig, err := setup.SignEnrollment(append([]byte("mesh-vpn/v1/renewal-worker\x00"), data...))
	if err != nil {
		return result, err
	}
	if err := renewalGatewayRequest(ctx, client, directory.PrimaryURL+renewalPath, signedRecord[renewalRequest]{Body: body, Signature: sig}, &result); err != nil {
		return result, err
	}
	if result.Declined {
		return result, ErrGrantRecoveryDeclined
	}
	if result.Grant == nil || proof != nil && len(result.Certificate) == 0 {
		return result, ErrGrantRecoveryPending
	}
	return result, nil
}

// RunGatewayRenewals polls over ordinary HTTPS even when workers cannot reach
// the owner's tunnel. The owner remains the only grant signer.
func (i *Issuer) RunGatewayRenewals(ctx context.Context) {
	var previousErr string
	for ctx.Err() == nil {
		fullBatch, err := i.pollGatewayRenewals(ctx)
		interval := GatewayRenewalInterval
		if err != nil {
			if ctx.Err() == nil && previousErr != err.Error() {
				log.Printf("WireGuard grant recovery: %v", err)
				previousErr = err.Error()
			}
		} else {
			previousErr = ""
			if fullBatch {
				interval = renewalBacklogInterval
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// PollGatewayRenewals processes one bounded batch for a saved owner whose
// inference portal and tunnel may be inactive.
func (i *Issuer) PollGatewayRenewals(ctx context.Context) error {
	_, err := i.pollGatewayRenewals(ctx)
	return err
}

func (i *Issuer) pollGatewayRenewals(ctx context.Context) (fullBatch bool, err error) {
	i.mu.Lock()
	if !i.configured() || len(i.bootstrap.records) == 0 {
		i.mu.Unlock()
		return false, nil
	}
	s := i.bootstrap
	origin := i.invite.Body.Directory.PrimaryURL
	id := OwnerSetup("", i.invite.Body.Directory).ClusterID
	i.mu.Unlock()
	send := func(decisions []renewalDecision, reply any) error {
		nonce, err := renewalNonce()
		if err != nil {
			return err
		}
		body := renewalOwnerRequest{Cluster: id, Nonce: nonce, Issued: i.now().UnixMilli(), Decisions: decisions}
		return renewalGatewayRequest(ctx, s.client, origin+renewalOwnerPath, signRecord(s.key, "renewal-owner", body), reply)
	}
	var pending []signedRecord[renewalRequest]
	if err := send(nil, &pending); err != nil {
		return false, err
	}
	if len(pending) > renewalBatchSize {
		return false, errors.New("invalid WireGuard renewal batch")
	}
	decisions := make([]renewalDecision, 0, len(pending))
	for _, request := range pending {
		g, cert, err := i.decideGatewayRenewal(s, origin, request)
		if err != nil {
			return false, err
		}
		decisions = append(decisions, renewalDecision{Request: request, Grant: g, Certificate: cert})
	}
	if len(decisions) > 0 {
		return len(pending) == renewalBatchSize, send(decisions, nil)
	}
	return false, nil
}

func (i *Issuer) decideGatewayRenewal(store *bootstrapStore, origin string, request signedRecord[renewalRequest]) (*grant, []byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	b := request.Body
	now := i.now()
	if !i.configured() || store != i.bootstrap || origin != i.invite.Body.Directory.PrimaryURL {
		return nil, nil, errors.New("WireGuard owner settings changed during recovery")
	}
	if len(b.PeerKey) != ed25519.PublicKeySize {
		return nil, nil, nil
	}
	raw, _ := json.Marshal(b)
	issued := time.UnixMilli(b.Issued)
	if issued.After(now.Add(time.Minute)) || !now.Before(issued.Add(11*time.Minute)) ||
		!ed25519.Verify(b.PeerKey, append([]byte("mesh-vpn/v1/renewal-worker\x00"), raw...), request.Signature) {
		return nil, nil, nil
	}
	id := b.Ticket.Body.ID
	binding, found := store.records[id]
	if !found || !binding.Published || binding.Gateway != origin || binding.Ticket.Body != b.Ticket.Body ||
		!bytes.Equal(binding.Ticket.Signature, b.Ticket.Signature) || !bytes.Equal(binding.Peer, b.PeerKey) {
		return nil, nil, nil
	}
	if b.Membership != nil {
		cert, err := i.renewMembershipLocked(*b.Membership, true, id, binding.Ticket.Body.Address)
		if err != nil || cert == nil {
			return nil, nil, err
		}
		g, err := i.renewBoundGrant(binding, now, true)
		return &g, cert, err
	}
	for _, e := range i.entries {
		if e.TicketID == id && e.Status.State == Approved && e.Status.IP == binding.Ticket.Body.Address {
			cert := e.certificate()
			if cert != nil && !now.Before(cert.NotBefore) && now.Before(cert.NotAfter) {
				g, err := i.renewBoundGrant(binding, now, true)
				return &g, nil, err
			}
		}
	}
	return nil, nil, nil
}
