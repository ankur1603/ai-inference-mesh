package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/wgservice"
)

var ErrTunnelNotReady = errors.New("waiting for the WireGuard tunnel address")
var ErrEnrollmentPeerUnavailable = errors.New("waiting for the cluster enrollment peer")

const PeerCA = "enrolled-ca.pem"
const PeerCert = "enrolled-peer.pem"
const PeerKey = "enrolled-peer.key"
const localState = "enrollment.json"

// Job is local enrollment state. The generated key never leaves the machine.
type Job struct {
	Invite             cluster.Invite   `json:"invite"`
	ClusterID          string           `json:"cluster_id"`
	Name               string           `json:"cluster_name"`
	Request            Request          `json:"request"`
	Claim              string           `json:"claim"`
	Status             Status           `json:"status"`
	Submitted          bool             `json:"submitted"`
	Worker             *WorkerResources `json:"worker_resources,omitempty"`
	PublicJoin         bool             `json:"public_join,omitempty"`
	TunnelRunRequested *bool            `json:"tunnel_run_requested,omitempty"`
	RecoveryTicket     json.RawMessage  `json:"wireguard_recovery_ticket,omitempty"`
}

func ReadJob(dir string) (*Job, error) {
	raw, err := os.ReadFile(filepath.Join(dir, localState))
	if err != nil {
		return nil, err
	}
	var job Job
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func NewJob(dir string, raw []byte, id string, request Request) (*Job, error) {
	return NewJobWithRuntime(dir, raw, id, request, "")
}

// NewJobWithRuntime keeps the adapter preference in local state only.
func NewJobWithRuntime(dir string, raw []byte, id string, request Request, preference string) (*Job, error) {
	return newJobWithRuntime(dir, raw, id, request, preference, false)
}

func NewPublicJoinJob(dir string, raw []byte, request cluster.PublicJoinRequest, platform string) (*Job, error) {
	r := request.Resources
	return newJobWithRuntime(dir, raw, request.ClusterID, Request{
		Name: request.Name, Platform: platform, Runtime: r.Runtime, DiskMiB: r.DiskMiB,
		WeightsMiB: r.WeightsMiB, CPUThreads: int(r.CPUThreads),
	}, r.Runtime, true)
}

func newJobWithRuntime(dir string, raw []byte, id string, request Request, preference string, publicJoin bool) (*Job, error) {
	resources := request.resources()
	resources.Runtime = preference
	if preference != "" && !resources.valid() {
		return nil, errors.New("invalid local worker settings")
	}
	invite, desc, err := cluster.ParseInvite(raw, strings.TrimSpace(id), time.Now())
	if err != nil {
		return nil, err
	}
	if publicJoin && (invite.Body.Mode != "public" || !invite.Body.WireGuard || len(invite.Body.Bootstrap) == 0) {
		return nil, errors.New("public joining requires an approved WireGuard device invite")
	}
	if invite.Body.RequesterOnly {
		request.WeightsMiB, request.CPUThreads = 0, 0
		preference = ""
	} else if request.WeightsMiB == 0 {
		return nil, errors.New("choose a model-weight budget to join as a worker")
	}
	if prior, err := cluster.ReadDescriptor(dir); err == nil {
		if prior.Body.ID != desc.Body.ID {
			return nil, errors.New("this node state already belongs to another cluster")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	request.Name = strings.TrimSpace(request.Name)
	if request.Name == "" {
		request.Name = cluster.LoginName()
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	request.CSR, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: request.Name}}, key)
	if err != nil {
		return nil, err
	}
	if _, err := request.validate(); err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := cluster.WritePrivate(filepath.Join(dir, PeerKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})); err != nil {
		return nil, err
	}
	job := &Job{Invite: invite, ClusterID: desc.Body.ID, Name: desc.Body.Name, Request: request, Claim: rand.Text(), PublicJoin: publicJoin}
	if preference != "" {
		job.Worker = &resources
	}
	if err := job.save(dir); err != nil {
		return nil, err
	}
	return job, nil
}

func (j *Job) save(dir string) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return cluster.WritePrivate(filepath.Join(dir, localState), raw)
}

// TunnelAddress returns the signed address before membership approval too.
func (j *Job) TunnelAddress() string {
	if !j.Invite.Body.WireGuard {
		return ""
	}
	if cluster.ValidWireGuardIP(j.Status.IP) {
		return j.Status.IP
	}
	var original ticket
	if json.Unmarshal(j.Invite.Body.Bootstrap, &original) == nil && cluster.ValidWireGuardIP(original.Body.Address) {
		return original.Body.Address
	}
	return ""
}

// Resources returns the worker's current local limits, including older enrollments.
func (j Job) Resources() WorkerResources {
	if j.Worker != nil {
		return *j.Worker
	}
	return j.Request.resources()
}

// UpdateWorkerResources preserves the approved membership and its peer key.
func (j *Job) UpdateWorkerResources(dir string, resources WorkerResources) error {
	if j.Status.State != Approved {
		return errors.New("only an approved member can change worker resources")
	}
	if !resources.valid() || resources.WeightsMiB == 0 {
		return errors.New("choose valid worker limits with a positive model-weight budget")
	}
	next := *j
	next.Worker = &resources
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

// A signed refresh may extend an expired self-signed root with the same
// subject and public key. Never accept extra roots in a renewal.
func renewedAuthority(previous, next []byte, now time.Time) bool {
	parse := func(raw []byte) *x509.Certificate {
		raw = bytes.TrimSpace(raw)
		if !bytes.HasPrefix(raw, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil
		}
		block, rest := pem.Decode(raw)
		if block == nil || len(bytes.TrimSpace(rest)) != 0 || !bytes.Equal(raw, bytes.TrimSpace(pem.EncodeToMemory(block))) {
			return nil
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA || cert.CheckSignatureFrom(cert) != nil {
			return nil
		}
		return cert
	}
	old, current := parse(previous), parse(next)
	return old != nil && current != nil && !now.Before(old.NotAfter) && !now.Before(current.NotBefore) && now.Before(current.NotAfter) &&
		bytes.Equal(old.RawSubject, current.RawSubject) && bytes.Equal(old.RawSubjectPublicKeyInfo, current.RawSubjectPublicKeyInfo)
}

// WireGuardRecoveryAvailable reports whether the approved enrollment has a
// device ticket that can be presented to its current renewal gateway.
func (j Job) WireGuardRecoveryAvailable() bool {
	return j.Status.State == Approved && j.Invite.Body.WireGuard && len(j.wireGuardRecoveryTicket()) != 0
}

func (j Job) wireGuardRecoveryTicket() json.RawMessage {
	if len(j.RecoveryTicket) != 0 {
		return j.RecoveryTicket
	}
	return j.Invite.Body.Bootstrap
}

func sameRecoveryGateway(a, b cluster.Invite) bool {
	previous, next := a.Body.Directory, b.Body.Directory
	return a.Body.WireGuard && b.Body.WireGuard && previous.Configured() &&
		previous.PrimaryURL == next.PrimaryURL && previous.AuthorityKey == next.AuthorityKey
}

// RestoreWireGuardRecovery keeps the current invite and enrollment intact.
// The gateway still verifies device possession and the owner's saved binding.
func (j *Job) RestoreWireGuardRecovery(dir string, raw []byte) error {
	if j.Status.State != Approved || j.Status.GrantExpires == 0 || j.WireGuardRecoveryAvailable() {
		return errors.New("this enrollment does not need a saved recovery ticket")
	}
	original, err := cluster.ParseRecoveryInvite(raw, j.ClusterID)
	if err != nil {
		return err
	}
	var binding ticket
	if !sameRecoveryGateway(j.Invite, original) || json.Unmarshal(original.Body.Bootstrap, &binding) != nil ||
		binding.Body.Address != j.Status.IP {
		return errors.New("the invite does not match this device’s WireGuard enrollment")
	}
	next := *j
	next.RecoveryTicket = original.Body.Bootstrap
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

// RefreshInvite updates endpoints for an enrolled peer without changing its
// identity. An expired certificate goes through approval again with the same key.
func (j *Job) RefreshInvite(dir string, raw []byte, now time.Time) error {
	if j.Status.State != Approved {
		return errors.New("the node has no approved membership to update")
	}
	invite, _, err := cluster.ParseInvite(raw, j.ClusterID, now)
	if err != nil {
		return err
	}
	if invite.Body.RequesterOnly != j.Invite.Body.RequesterOnly {
		return errors.New("the updated invitation changes the membership role")
	}
	if !bytes.Equal(invite.Body.CA, j.Invite.Body.CA) && !renewedAuthority(j.Invite.Body.CA, invite.Body.CA, now) {
		return errors.New("invitation changes the enrolled cluster CA")
	}
	block, _ := pem.Decode(j.Status.Certificate)
	if block == nil {
		return errors.New("invalid enrolled peer certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	next := *j
	next.Invite = invite
	next.RecoveryTicket = nil
	if sameRecoveryGateway(j.Invite, invite) {
		next.RecoveryTicket = j.wireGuardRecoveryTicket()
	}
	if !bytes.Equal(invite.Body.CA, j.Invite.Body.CA) || (!now.Before(cert.NotAfter) && len(next.RecoveryTicket) == 0) ||
		invite.Body.WireGuard != j.Invite.Body.WireGuard {
		if j.Resources().WeightsMiB == 0 {
			return errors.New("set worker resources before renewing this membership")
		}
		next.Claim, next.Submitted, next.Status = rand.Text(), false, Status{}
		next.RecoveryTicket = nil
	}
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

func (j *Job) verifyMembership(dir string) error {
	if j.Status.State != Approved || net.ParseIP(j.Status.IP) == nil {
		return errors.New("no approved peer certificate")
	}
	if j.Invite.Body.WireGuard && !cluster.ValidWireGuardIP(j.Status.IP) {
		return errors.New("the approved peer certificate has no private WireGuard address")
	}
	key, err := os.ReadFile(filepath.Join(dir, PeerKey))
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(j.Status.Certificate, key)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(j.Invite.Body.CA) {
		return errors.New("invalid cluster CA")
	}
	usages := []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	if j.Invite.Body.RequesterOnly {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
			return errors.New("requester approval unexpectedly allows serving")
		}
	} else {
		usages = append(usages, x509.ExtKeyUsageServerAuth)
	}
	for _, usage := range usages {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: j.Status.IP, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
			return err
		}
	}
	return nil
}

func (j *Job) Install(dir string) error {
	if err := j.verifyMembership(dir); err != nil {
		return err
	}
	if _, err := cluster.JoinRecord(dir, j.Invite.Body.Descriptor, j.ClusterID, j.Request.Name); err != nil {
		return err
	}
	if err := cluster.WritePrivate(filepath.Join(dir, PeerCA), j.Invite.Body.CA); err != nil {
		return err
	}
	return cluster.WritePrivate(filepath.Join(dir, PeerCert), j.Status.Certificate)
}

// Advance submits or polls the same claim so a lost response is safe to retry.
func (j *Job) Advance(ctx context.Context, dir string) error {
	if j.Status.State == Approved || j.Status.State == Rejected {
		return nil
	}
	client, err := j.enrollmentClient()
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	method, bearer := http.MethodGet, j.Claim
	var body []byte
	if !j.Submitted {
		method, bearer = http.MethodPost, j.Invite.Body.Token
		var err error
		request := j.Request
		resources := j.Resources()
		request.DiskMiB, request.WeightsMiB, request.CPUThreads = resources.DiskMiB, resources.WeightsMiB, resources.CPUThreads
		input := map[string]any{"request": request, "claim": j.Claim}
		if j.Invite.Body.RequesterOnly {
			input["requester_invite"] = j.Invite
		}
		if len(j.Invite.Body.Bootstrap) > 0 && strings.HasPrefix(bearer, "wg1-") {
			setup := wgservice.Setup{StateDir: dir, ClusterID: j.ClusterID}
			proof, err := setup.SignEnrollment(enrollmentProof(bearer, j.Claim, request.CSR))
			if err != nil {
				return err
			}
			input["wireguard_proof"] = proof
		}
		body, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}
	endpoint := strings.TrimRight(j.Invite.Body.Endpoint, "/") + Endpoint
	send := func(method, bearer string, body []byte) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		return client.Do(req)
	}
	res, err := send(method, bearer, body)
	if err != nil {
		return enrollmentContactError(err)
	}
	defer res.Body.Close()
	if j.Invite.Body.RequesterOnly && method == http.MethodPost && res.StatusCode == http.StatusForbidden {
		// The owner may have committed the claim before the first reply was lost.
		// A claim lookup collects that existing approval even after link expiry.
		prior, err := send(http.MethodGet, j.Claim, nil)
		if err != nil {
			return enrollmentContactError(err)
		}
		defer prior.Body.Close()
		if prior.StatusCode == http.StatusOK {
			res = prior
		}
	}
	if res.StatusCode == http.StatusNotFound && j.Submitted {
		j.Submitted = false
		return j.save(dir)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("enrollment peer returned HTTP %d", res.StatusCode)
	}
	var status Status
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<10)).Decode(&status); err != nil {
		return err
	}
	if status.State != Pending && status.State != Approved && status.State != Rejected {
		return errors.New("invalid enrollment status")
	}
	if j.Submitted && j.Status.State == status.State {
		return nil
	}
	next := *j
	next.Submitted, next.Status = true, status
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

func enrollmentContactError(err error) error {
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return fmt.Errorf("could not verify the owner’s enrollment certificate: %w", err)
	}
	var networkErr *net.OpError
	if errors.As(err, &networkErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
		return ErrEnrollmentPeerUnavailable
	}
	return fmt.Errorf("could not contact the cluster enrollment peer: %w", err)
}

func (j *Job) enrollmentClient() (*http.Client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(j.Invite.Body.CA) {
		return nil, errors.New("invalid invitation CA")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}}

	client := &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client, nil
}

type TunnelRenewer interface {
	Renew(context.Context, wgservice.Setup, json.RawMessage) error
}

func (j *Job) RenewTunnel(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer) (int64, error) {
	return j.requestTunnelGrant(ctx, setup, companion, false)
}

// RefreshTunnel requests a new grant immediately. A zero expiry means the
// owner returned a grant no newer than the one already applied.
func (j *Job) RefreshTunnel(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer) (int64, error) {
	return j.requestTunnelGrant(ctx, setup, companion, true)
}

func (j *Job) requestTunnelGrant(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer, refresh bool) (int64, error) {
	client, err := j.enrollmentClient()
	if err != nil {
		return 0, err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(j.Invite.Body.Endpoint, "/")+grantEndpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+j.Claim)
	if refresh {
		req.Header.Set(refreshGrantHeader, "1")
	}
	res, err := client.Do(req)
	if err != nil {
		return j.RecoverTunnel(ctx, setup, companion)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0, fmt.Errorf("WireGuard renewal returned HTTP %d", res.StatusCode)
	}
	var g grant
	if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&g) != nil {
		return 0, errors.New("unexpected WireGuard renewal")
	}
	return j.applyTunnelGrant(ctx, setup, companion, g)
}

func (j *Job) applyTunnelGrant(ctx context.Context, setup wgservice.Setup, companion TunnelRenewer, g grant) (int64, error) {
	if g.Body.Cluster != OwnerSetup("", setup.Directory).ClusterID || g.Body.Address != j.Status.IP ||
		g.Body.Expires <= time.Now().Unix() ||
		base64.StdEncoding.EncodeToString(g.Body.PeerKey) != setup.PublicKey() {
		return 0, errors.New("unexpected WireGuard renewal")
	}
	pub, err := base64.StdEncoding.DecodeString(setup.Directory.AuthorityKey)
	body, _ := json.Marshal(g.Body)
	if err != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, append([]byte("mesh-vpn/v1/grant\x00"), body...), g.Signature) {
		return 0, errors.New("WireGuard renewal signature rejected")
	}
	if g.Body.Expires <= j.Status.GrantExpires {
		return 0, nil
	}
	raw, _ := json.Marshal(g)
	if err := companion.Renew(ctx, setup, raw); err != nil {
		return 0, err
	}
	return g.Body.Expires, nil
}

func (j *Job) SaveGrantExpiry(dir string, expiry int64) error {
	next := *j
	next.Status.GrantExpires = expiry
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

func (j *Job) SaveTunnelRunRequest(dir string, running bool) error {
	next := *j
	next.TunnelRunRequested = &running
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}

// ReplaceUnsubmittedInvite preserves the local worker identity and resource
// limits. An already submitted claim must finish through its original flow.
func (j *Job) ReplaceUnsubmittedInvite(dir string, raw []byte) error {
	if j.Submitted || j.Status.State != "" || !j.Invite.Body.WireGuard {
		return errors.New("only an unsubmitted WireGuard request can be replaced")
	}
	invite, _, err := cluster.ParseInvite(raw, j.ClusterID, time.Now())
	if err != nil {
		return err
	}
	if len(invite.Body.Bootstrap) == 0 || !strings.HasPrefix(invite.Body.Token, "wg1-") || !bytes.Equal(j.Invite.Body.CA, invite.Body.CA) || j.Invite.Body.Directory != invite.Body.Directory {
		return errors.New("choose a single-device invite from the same cluster and WireGuard directory")
	}
	next := *j
	next.Invite = invite
	next.Claim = rand.Text()
	if err := next.save(dir); err != nil {
		return err
	}
	*j = next
	return nil
}
