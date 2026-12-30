package enrollment

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"ai-inference-mesh/internal/cluster"
)

const Endpoint = "/v1/enrollment"
const MaxModelWeightsMiB = 1 << 20
const Pending = "pending"
const Approved = "approved"
const Rejected = "rejected"

type Request struct {
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	DiskMiB    int64  `json:"disk_mib"`
	WeightsMiB int64  `json:"weights_mib"`
	CPUThreads int    `json:"cpu_threads,omitempty"`
	Runtime    string `json:"runtime,omitempty"`
	CSR        []byte `json:"csr"`
}

// WorkerResources are the local limits offered to the cluster.
type WorkerResources struct {
	Runtime    string `json:"runtime,omitempty"`
	DiskMiB    int64  `json:"disk_mib"`
	WeightsMiB int64  `json:"weights_mib"`
	CPUThreads int    `json:"cpu_threads"`
}

func (r WorkerResources) valid() bool {
	return (r.Runtime == "" || r.Runtime == "mlx" || r.Runtime == "llama.cpp") && r.DiskMiB >= 1 && r.DiskMiB <= 1<<20 && r.WeightsMiB >= 0 && r.WeightsMiB <= MaxModelWeightsMiB &&
		r.CPUThreads >= 0 && r.CPUThreads <= 1<<16
}

func (r Request) resources() WorkerResources {
	return WorkerResources{Runtime: r.Runtime, DiskMiB: r.DiskMiB, WeightsMiB: r.WeightsMiB, CPUThreads: r.CPUThreads}
}

type Status struct {
	GrantExpires int64  `json:"grant_expires,omitempty"`
	State        string `json:"state"`
	IP           string `json:"ip"`
	Certificate  []byte `json:"certificate,omitempty"`
}

type Entry struct {
	TicketID        string    `json:"ticket_id,omitempty"`
	RequesterTicket string    `json:"requester_ticket,omitempty"`
	ID              string    `json:"id"`
	Request         Request   `json:"request"`
	Status          Status    `json:"status"`
	Created         time.Time `json:"created"`
}

func (e Entry) certificate() *x509.Certificate {
	block, _ := pem.Decode(e.Status.Certificate)
	if block == nil {
		return nil
	}
	cert, _ := x509.ParseCertificate(block.Bytes)
	return cert
}

// PeerID identifies the device that owns the approved enrollment certificate.
func (e Entry) PeerID() string {
	cert := e.certificate()
	if cert == nil {
		return ""
	}
	id, err := cluster.MembershipPeerID(cert.PublicKey)
	if err != nil {
		return ""
	}
	return id.String()
}

func (e Entry) pastRetention(now time.Time) bool {
	if !e.RequestExpired(now) {
		return false
	}
	if e.Status.State == Approved {
		if cert := e.certificate(); cert != nil && now.Before(cert.NotAfter) {
			return false
		}
	}
	return true
}

// RequestExpired reports whether the approval window has closed.
func (e Entry) RequestExpired(now time.Time) bool {
	return now.After(e.ApprovalDeadline())
}

// ApprovalDeadline is the last time the owner can decide this request.
func (e Entry) ApprovalDeadline() time.Time {
	return e.Created.Add(24 * time.Hour)
}

type Issuer struct {
	GrantDays        func() int // Optional live owner policy, configured before serving.
	bootstrap        *bootstrapStore
	invite           cluster.Invite
	inviteRaw        []byte
	renew            func(time.Time) (cluster.Invite, []byte, error)
	now              func() time.Time
	authority        Authority
	clusterID        string
	path             string
	mu               sync.Mutex
	entries          map[string]Entry
	requesterInvites map[string]time.Time
}

func OpenIssuer(invite cluster.Invite, ca Authority, dir string) (*Issuer, error) {
	return OpenOwnerIssuer(invite, ca, dir, "")
}

func OpenOwnerIssuer(invite cluster.Invite, ca Authority, dir, managed string) (*Issuer, error) {
	var descriptor cluster.Descriptor
	if err := json.Unmarshal(invite.Body.Descriptor, &descriptor); err != nil {
		return nil, err
	}
	i := &Issuer{invite: invite, authority: ca, clusterID: descriptor.Body.ID, path: filepath.Join(dir, "requests.json"), entries: make(map[string]Entry), now: time.Now}
	if err := i.loadRequesterInvites(); err != nil {
		return nil, fmt.Errorf("read requester invitations: %w", err)
	}
	i.loadBootstrap(dir, managed)
	if managed != "" && !i.configured() {
		return nil, errors.New("could not load the managed WireGuard authority or invitation records. Check Keychain access and restart the cluster")
	}
	raw, err := os.ReadFile(i.path)
	if errors.Is(err, os.ErrNotExist) {
		return i, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &i.entries); err != nil {
		return nil, err
	}
	if i.entries == nil {
		return nil, errors.New("invalid enrollment queue")
	}
	return i, nil
}

// ManageInvites configures a source for downloads and expired invite rotation.
// The source may reuse a current invite when its settings have not changed.
func (i *Issuer) ManageInvites(raw []byte, renew func(time.Time) (cluster.Invite, []byte, error)) {
	i.inviteRaw, i.renew = raw, renew
}

func (i *Issuer) rotateInvite() error {
	now := i.now()
	if now.Before(i.invite.Body.Expires) {
		return nil
	}
	return i.refreshInvite(now)
}

func (i *Issuer) refreshInvite(now time.Time) error {
	if i.renew == nil {
		return nil
	}
	invite, raw, err := i.renew(now)
	if err != nil {
		return err
	}
	i.invite, i.inviteRaw = invite, raw
	return nil
}

func (i *Issuer) DownloadInvite() ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.refreshInvite(i.now()); err != nil {
		return nil, err
	}
	return slices.Clone(i.inviteRaw), nil
}

func (i *Issuer) Entries() []Entry {
	i.mu.Lock()
	defer i.mu.Unlock()
	result := make([]Entry, 0, len(i.entries))
	for _, entry := range i.entries {
		// The enrollment snapshot predates later renewals. Read the latest
		// owner-issued expiry only for the original ticket and address.
		if i.bootstrap != nil && entry.TicketID != "" {
			if record, ok := i.bootstrap.records[entry.TicketID]; ok && record.Ticket.Body.Address == entry.Status.IP {
				entry.Status.GrantExpires = record.GrantExpires
			}
		}
		result = append(result, entry)
	}
	slices.SortFunc(result, func(a, b Entry) int { return b.Created.Compare(a.Created) })
	return result
}

func (i *Issuer) save(entry Entry) error {
	previous, exists := i.entries[entry.ID]
	i.entries[entry.ID] = entry
	raw, err := json.Marshal(i.entries)
	if err == nil {
		err = cluster.WritePrivate(i.path, raw)
	}
	if err != nil {
		if exists {
			i.entries[entry.ID] = previous
		} else {
			delete(i.entries, entry.ID)
		}
	}
	return err
}

func (r Request) validate() (*x509.CertificateRequest, error) {
	if len(r.Name) < 1 || len(r.Name) > 80 || strings.IndexFunc(r.Name, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0 ||
		len(r.Platform) > 40 || !r.resources().valid() || len(r.CSR) > 4096 {
		return nil, errors.New("invalid enrollment request fields")
	}
	csr, err := x509.ParseCertificateRequest(r.CSR)
	if err != nil || csr.CheckSignature() != nil || csr.PublicKeyAlgorithm != x509.Ed25519 {
		return nil, errors.New("invalid certificate request signature or key")
	}
	return csr, nil
}

func (i *Issuer) approve(entry *Entry, csr *x509.CertificateRequest) error {
	key, ok := csr.PublicKey.(ed25519.PublicKey)
	if !ok || net.ParseIP(entry.Status.IP) == nil {
		return errors.New("invalid peer key or address")
	}
	usage := []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	if entry.RequesterTicket == "" {
		usage = append(usage, x509.ExtKeyUsageServerAuth)
	}
	cert, err := i.authority.issue(entry.Request.Name, entry.Status.IP, key, usage, i.clusterID)
	if err != nil {
		return err
	}
	entry.Status.State = Approved
	entry.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
	return nil
}

func (i *Issuer) Decide(id string, approve bool) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	entry, ok := i.entries[id]
	if !ok || entry.Status.State != Pending {
		return errors.New("request is no longer pending")
	}
	if entry.RequestExpired(i.now()) {
		return errors.New("join request has expired")
	}
	if approve {
		csr, err := entry.Request.validate()
		if err != nil {
			return err
		}
		if err := i.approve(&entry, csr); err != nil {
			return err
		}
	} else {
		entry.Status.State = Rejected
	}
	return i.save(entry)
}

func identity(claim string) string {
	hash := sha256.Sum256([]byte(claim))
	return hex.EncodeToString(hash[:])
}

func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+Endpoint, i.submit)
	mux.HandleFunc("POST "+membershipRenewalEndpoint, i.renewMembership)
	mux.HandleFunc("POST "+grantEndpoint, i.renewGrant)
	mux.HandleFunc("GET "+Endpoint, i.status)
	return mux
}

func (i *Issuer) submit(w http.ResponseWriter, r *http.Request) {
	header := r.Header.Get("Authorization")
	i.mu.Lock()
	token := strings.TrimPrefix(header, "Bearer ")
	_, managed := i.reservationFor(token)
	_, _, requester := i.requesterToken(header)
	authorized := subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+i.invite.Body.Token)) == 1 &&
		i.now().Before(i.invite.Body.Expires)
	i.mu.Unlock()
	if !requester && !authorized && (!managed || !strings.HasPrefix(header, "Bearer ")) {
		http.Error(w, "invitation is invalid or expired", http.StatusForbidden)
		return
	}
	var input struct {
		Request Request         `json:"request"`
		Proof   []byte          `json:"wireguard_proof"`
		Claim   string          `json:"claim"`
		Invite  json.RawMessage `json:"requester_invite,omitempty"`
	}
	limit := int64(16 << 10)
	if requester {
		limit += cluster.MaxInviteBytes
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&input); err != nil || len(input.Claim) < 24 || len(input.Claim) > 128 {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	input.Request.Name = strings.TrimSpace(input.Request.Name)
	csr, err := input.Request.validate()
	ip, _, ipErr := net.SplitHostPort(r.RemoteAddr)
	if err != nil || ipErr != nil || net.ParseIP(ip) == nil {
		http.Error(w, "invalid certificate request", http.StatusBadRequest)
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	var requesterID string
	if requester {
		bearer, id, valid := i.requesterToken(header)
		if !valid || !i.validRequesterInvite(bearer, input.Invite) {
			http.Error(w, "requester invitation is invalid or expired", http.StatusForbidden)
			return
		}
		requesterID = id
	}
	if i.invite.Body.WireGuard && !cluster.ValidWireGuardIP(ip) {
		http.Error(w, "connect to the cluster's WireGuard tunnel before enrolling", http.StatusBadRequest)
		return
	}
	binding, bound := i.reservationFor(token)
	if managed && (!bound || binding.Ticket.Body.Address != ip || !ed25519.Verify(binding.Peer, enrollmentProof(token, input.Claim, input.Request.CSR), input.Proof)) {
		http.Error(w, "WireGuard enrollment proof rejected", http.StatusForbidden)
		return
	}
	if managed && binding.PublicJoin != nil {
		expected := binding.PublicJoin.Resources
		if input.Request.Name != binding.PublicJoin.Name || input.Request.Runtime != expected.Runtime ||
			input.Request.WeightsMiB != expected.WeightsMiB || input.Request.DiskMiB != expected.DiskMiB ||
			int64(input.Request.CPUThreads) != expected.CPUThreads {
			http.Error(w, "device resources differ from the approved public join request", http.StatusForbidden)
			return
		}
	}
	id := identity(input.Claim)
	if existing, ok := i.entries[id]; ok {
		if existing.RequesterTicket != requesterID || !slices.Equal(existing.Request.CSR, input.Request.CSR) {
			http.Error(w, "enrollment claim already used", http.StatusConflict)
			return
		}
		writeStatus(w, existing.Status)
		return
	}
	if requester && i.requesterInviteUsed(requesterID) {
		http.Error(w, "requester invitation already used", http.StatusConflict)
		return
	}
	if !requester && input.Request.WeightsMiB == 0 {
		http.Error(w, "choose a model-weight budget to join as a worker", http.StatusBadRequest)
		return
	}
	now := time.Now()
	count := 0
	for key, entry := range i.entries {
		if entry.pastRetention(now) {
			delete(i.entries, key)
			continue
		}
		if managed && entry.TicketID == binding.Ticket.Body.ID {
			http.Error(w, "WireGuard invitation already used", http.StatusConflict)
			return
		}
		if entry.Status.IP == ip && now.Sub(entry.Created) < time.Hour {
			count++
		}
	}
	if len(i.entries) >= 512 || count >= 20 {
		http.Error(w, "enrollment capacity reached", http.StatusTooManyRequests)
		return
	}
	if requester {
		input.Request.WeightsMiB, input.Request.CPUThreads = 0, 0
	}
	entry := Entry{ID: id, Request: input.Request, Status: Status{State: Pending, IP: ip}, Created: now, RequesterTicket: requesterID}
	if managed {
		entry.TicketID = binding.Ticket.Body.ID
		entry.Status.GrantExpires = binding.GrantExpires
	}
	if managed || requester || i.invite.Body.Mode == "public" {
		if err := i.approve(&entry, csr); err != nil {
			http.Error(w, "certificate issuance failed", http.StatusInternalServerError)
			return
		}
	}
	if err := i.save(entry); err != nil {
		http.Error(w, "could not save join request", http.StatusInternalServerError)
		return
	}
	writeStatus(w, entry.Status)
}

func (i *Issuer) status(w http.ResponseWriter, r *http.Request) {
	claim, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(claim) < 24 || len(claim) > 128 {
		http.NotFound(w, r)
		return
	}
	i.mu.Lock()
	entry, ok := i.entries[identity(claim)]
	i.mu.Unlock()
	if !ok || time.Since(entry.Created) > 24*time.Hour {
		http.NotFound(w, r)
		return
	}
	writeStatus(w, entry.Status)
}

func writeStatus(w http.ResponseWriter, status Status) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(status)
}
