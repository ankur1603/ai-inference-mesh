package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/ownerkey"
	"ai-inference-mesh/internal/wgservice"
)

// Wire format shared with the installed mesh-vpn companion and seed gateway.
type ticketBody struct {
	Cluster string
	ID      string
	Address string
	Expires int64
}
type grantBody struct {
	Cluster string
	PeerKey []byte
	Address string
	Expires int64
}
type signedRecord[T any] struct {
	Body      T      `json:"body"`
	Signature []byte `json:"signature"`
}
type ticket = signedRecord[ticketBody]
type grant = signedRecord[grantBody]

const MaxWireGuardGrantDays = 30

// WireGuardGrantDays supplies the one-day policy for existing owner configurations.
func WireGuardGrantDays(days int) int {
	if days < 1 || days > MaxWireGuardGrantDays {
		return 1
	}
	return days
}

func (i *Issuer) wireGuardGrantLifetime() time.Duration {
	days := 1
	if i.GrantDays != nil {
		days = WireGuardGrantDays(i.GrantDays())
	}
	return time.Duration(days) * 24 * time.Hour
}

type ownerBinding struct {
	Owner, Address, Key string
	Expires             int64
}
type gatewayState struct {
	PeerKey      []byte
	WireGuardKey string
}

func signRecord[T ticketBody | grantBody | ownerBinding | renewalOwnerRequest](key ed25519.PrivateKey, domain string, body T) signedRecord[T] {
	raw, _ := json.Marshal(body)
	return signedRecord[T]{body, ed25519.Sign(key, append([]byte("mesh-vpn/v1/"+domain+"\x00"), raw...))}
}

// Each reservation is bound to a fresh invitation secret and one gateway identity.
// The UI receives only a public summary, never the ticket or the signing key.
type reservation struct {
	Ticket                    ticket
	Label, Gateway, TokenHash string
	Peer                      []byte
	WireKey                   string
	GrantExpires              int64
	Published                 bool
	PublicJoin                *cluster.PublicJoinRequest `json:",omitempty"`
	SealedInvite              []byte                     `json:",omitempty"`
}
type TunnelRow struct {
	ID, Label, Address, Key, WireKey, State string
	Pending, Cancelable, Retry              bool
	Expires                                 time.Time
}
type TunnelView struct {
	WireGuard           bool
	Gateway             string
	Enabled, Configured bool
	Rows                []TunnelRow
}
type bootstrapStore struct {
	service                   string
	key                       ed25519.PrivateKey
	records                   map[string]reservation
	path                      string
	client                    *http.Client
	bindOwner, bindSavedOwner func(context.Context, string, []byte) error
}

func (i *Issuer) loadBootstrap(dir, managed string) {
	if !i.invite.Body.WireGuard || !i.invite.Body.Directory.Configured() {
		return
	}
	service := os.Getenv("MESH_WIREGUARD_OWNER_SERVICE")

	var raw []byte
	if managed != "" {
		k, e := ownerkey.Load(managed)
		if e != nil {
			return
		}
		raw = k
		service = "m" + OwnerSetup(managed, i.invite.Body.Directory).ClusterID[:10]
	} else {
		path := os.Getenv("MESH_WIREGUARD_AUTHORITY_KEY")
		if path == "" {
			path = filepath.Join(dir, "wireguard-authority.key")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != ed25519.PrivateKeySize || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			return
		}
		raw, err = os.ReadFile(path)
		if err != nil || len(raw) != ed25519.PrivateKeySize || !bytes.Equal(ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize]), raw) {
			return
		}
	}
	s := &bootstrapStore{service: service, key: raw, path: filepath.Join(dir, "wireguard-invites.json"), records: map[string]reservation{}, client: &http.Client{
		Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, bindOwner: wgservice.BindOwner, bindSavedOwner: wgservice.BindSavedOwner}
	if data, err := os.ReadFile(s.path); err == nil {
		if json.Unmarshal(data, &s.records) != nil || s.records == nil {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	i.bootstrap = s
}

func (i *Issuer) configured() bool {
	return i.bootstrap != nil && i.invite.Body.WireGuard && i.invite.Body.Directory.AuthorityKey == base64.StdEncoding.EncodeToString(i.bootstrap.key[ed25519.SeedSize:])
}

func (s *bootstrapStore) save(id string, record reservation) error {
	old, found := s.records[id]
	if record.Ticket.Body.ID == "" {
		delete(s.records, id)
	} else {
		s.records[id] = record
	}
	data, err := json.Marshal(s.records)
	if err == nil {
		err = cluster.WritePrivate(s.path, data)
	}
	if err != nil {
		if found {
			s.records[id] = old
		} else {
			delete(s.records, id)
		}
	}
	return err
}

func (i *Issuer) DeviceInvite(label, address string) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.deviceInvite(label, address, nil)
}

var errAddressReserved = errors.New("a WireGuard invitation or grant already reserves this address")
var errAddressAssigned = errors.New("this address is already assigned to a member")

// deviceInvite requires the issuer lock.
func (i *Issuer) deviceInvite(label, address string, join *cluster.PublicJoinRequest) ([]byte, error) {
	now := i.now()
	if err := i.refreshInvite(now); err != nil {
		return nil, err
	}
	if !i.configured() {
		return nil, errors.New("configure the matching WireGuard authority first")
	}
	label = strings.TrimSpace(label)
	endpoint, _ := url.Parse(i.invite.Body.Endpoint)
	if label == "" || len(label) > 80 || !cluster.ValidWireGuardIP(address) || address == endpoint.Hostname() {
		return nil, errors.New("enter a device label and an unused private tunnel IPv4 address")
	}
	for _, e := range i.entries {
		if e.Status.State != Rejected && e.Status.IP == address && !e.pastRetention(now) {
			return nil, errAddressAssigned
		}
	}
	s := i.bootstrap
	for id, r := range s.records {
		if now.Unix() >= max(r.Ticket.Body.Expires, r.GrantExpires) {
			active := false
			for _, e := range i.entries {
				if e.TicketID == id && !e.pastRetention(now) {
					active = true
					break
				}
			}
			if !active {
				delete(s.records, id)
				continue
			}
		}
		if r.Ticket.Body.Address == address {
			return nil, errAddressReserved
		}
	}
	if len(s.records) >= 64 {
		return nil, errors.New("too many active WireGuard invitations")
	}
	pub := s.key[ed25519.SeedSize:]
	hash := sha256.Sum256(pub)
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(random)
	body := ticketBody{hex.EncodeToString(hash[:]), id, address, now.Add(time.Hour).Unix()}
	invite := i.invite
	invite.Body.Token = "wg1-" + rand.Text()
	invite.Body.Expires = time.Unix(body.Expires, 0).UTC()
	r := reservation{Ticket: signRecord(s.key, "bootstrap-ticket", body), Label: label, Gateway: invite.Body.Directory.PrimaryURL, TokenHash: identity(invite.Body.Token)}
	data, _ := json.Marshal(r.Ticket)
	author := filepath.Dir(filepath.Dir(i.path))
	desc, err := cluster.ReadDescriptor(author)
	if err != nil || desc.Body.ID != i.clusterID {
		return nil, errors.New("cannot load the owner descriptor")
	}
	invite, err = invite.WithWireGuardBootstrap(author, desc, data, now)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(invite, "", "  ")
	if err != nil {
		return nil, err
	}
	if join != nil {
		reply, err := join.SealInvite(raw)
		if err != nil {
			return nil, err
		}
		r.PublicJoin, r.SealedInvite = join, reply.Sealed
		raw = r.SealedInvite
	}
	return raw, s.save(id, r)
}

func (s *bootstrapStore) gateway(ctx context.Context, r reservation, g *grant) (gatewayState, error) {
	data, _ := json.Marshal(struct {
		Ticket ticket
		Grant  *grant `json:",omitempty"`
	}{r.Ticket, g})
	req, err := http.NewRequestWithContext(ctx, "POST", r.Gateway+"/v1/bootstrap", bytes.NewReader(data))
	if err != nil {
		return gatewayState{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return gatewayState{}, errors.New("cannot reach the WireGuard gateway")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return gatewayState{}, fmt.Errorf("WireGuard gateway returned HTTP %d", res.StatusCode)
	}
	if g != nil {
		return gatewayState{}, nil
	}
	var state gatewayState
	if json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&state) != nil || len(state.PeerKey) != 0 && len(state.PeerKey) != ed25519.PublicKeySize {
		return gatewayState{}, errors.New("unexpected gateway response")
	}
	if len(state.PeerKey) > 0 {
		raw, err := base64.StdEncoding.DecodeString(state.WireGuardKey)
		if err != nil || len(raw) != 32 || base64.StdEncoding.EncodeToString(raw) != state.WireGuardKey {
			return gatewayState{}, errors.New("invalid tunnel public key")
		}
	}
	return state, nil
}

func (i *Issuer) Tunnels(ctx context.Context, probe bool) TunnelView {
	i.mu.Lock()
	view := TunnelView{WireGuard: i.invite.Body.WireGuard, Gateway: i.invite.Body.Directory.PrimaryURL, Enabled: i.invite.Body.WireGuard && i.invite.Body.Directory.Configured(), Configured: i.configured()}
	s := i.bootstrap
	var records []reservation
	if view.Configured {
		for _, r := range s.records {
			if r.Gateway == i.invite.Body.Directory.PrimaryURL && r.Ticket.Body.Expires > i.now().Unix() {
				records = append(records, r)
			}
		}
	}
	i.mu.Unlock()
	sort.Slice(records, func(a, b int) bool { return records[a].Ticket.Body.Expires > records[b].Ticket.Body.Expires })
	for _, r := range records {
		row := TunnelRow{ID: r.Ticket.Body.ID, Label: r.Label, Address: r.Ticket.Body.Address, State: "Waiting for device", Cancelable: true, Expires: time.Unix(r.Ticket.Body.Expires, 0)}
		if r.PublicJoin != nil && !r.Published {
			row.State = "Approved public join · Waiting for WireGuard setup"
			row.Cancelable = len(r.Peer) == 0
			view.Rows = append(view.Rows, row)
			continue
		}
		if len(r.Peer) > 0 {
			row.State = "Approved"
			row.Cancelable = false
			if !r.Published {
				row.Key = base64.StdEncoding.EncodeToString(r.Peer)
				row.WireKey = r.WireKey
				row.Retry = true
				row.State = "Approved locally. Retry delivery to the gateway."
			}
		} else if probe {
			state, err := s.gateway(ctx, r, nil)
			if err != nil {
				row.State = err.Error()
			} else if key := state.PeerKey; len(key) > 0 {
				row.WireKey = state.WireGuardKey
				row.Key = base64.StdEncoding.EncodeToString(key)
				row.State = "Verify this signing key against the joining device"
				row.Pending = true
			}
		}
		view.Rows = append(view.Rows, row)
	}
	return view
}

func (i *Issuer) DecideTunnel(ctx context.Context, id, public, wire string, approve bool) error {
	return i.decideTunnel(ctx, id, public, wire, approve, false)
}

// DecideSavedTunnel publishes a grant only after the stopped owner's
// privileged companion confirms the peer binding is persisted.
func (i *Issuer) DecideSavedTunnel(ctx context.Context, id, public, wire string) error {
	return i.decideTunnel(ctx, id, public, wire, true, true)
}

func (i *Issuer) decideTunnel(ctx context.Context, id, public, wire string, approve, savedOnly bool) error {

	i.mu.Lock()
	if !i.configured() {
		i.mu.Unlock()
		return errors.New("WireGuard authority unavailable")
	}
	s := i.bootstrap
	r, ok := s.records[id]
	if !ok || r.Published || (!approve && len(r.Peer) > 0) || r.Ticket.Body.Expires <= i.now().Unix() || r.Gateway != i.invite.Body.Directory.PrimaryURL {
		i.mu.Unlock()
		return errors.New("this invitation is no longer pending")
	}
	if !approve {
		defer i.mu.Unlock()
		return s.save(id, reservation{})
	}
	i.mu.Unlock()
	state, err := s.gateway(ctx, r, nil)
	if err != nil {
		return err
	}
	key := state.PeerKey
	if wire != state.WireGuardKey || len(key) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(key) != public {
		return errors.New("device identity changed or missing, refresh and verify again")
	}
	i.mu.Lock()
	current, ok := s.records[id]
	if !i.configured() || !ok || current.Published || (len(current.Peer) > 0 && (wire != current.WireKey || !bytes.Equal(key, current.Peer))) || current.Gateway != i.invite.Body.Directory.PrimaryURL || current.Ticket.Body.Expires <= i.now().Unix() {
		i.mu.Unlock()
		return errors.New("refresh the invitation list")
	}
	// Save the approved binding before sending anything. Retry the same grant
	// after a network interruption or restart, without holding the issuer lock.
	r = current
	if len(r.Peer) == 0 {
		r.Peer = key
		r.WireKey = wire
		r.GrantExpires = min(i.now().Add(i.wireGuardGrantLifetime()).Unix(), i.authority.cert.NotAfter.Unix())
		if err := s.save(id, r); err != nil {
			i.mu.Unlock()
			return err
		}
	}
	owner, _ := url.Parse(i.invite.Body.Endpoint)
	i.mu.Unlock()
	bindOwner := s.bindOwner
	if savedOnly {
		if s.service == "" || s.bindSavedOwner == nil {
			return errors.New("approval saved; grant delivery requires a stopped managed owner tunnel")
		}
		bindOwner = s.bindSavedOwner
	}
	if name := s.service; name != "" {
		binding := signRecord(s.key, "peer-binding", ownerBinding{owner.Hostname(), r.Ticket.Body.Address, wire, time.Now().Add(5 * time.Minute).Unix()})
		data, _ := json.Marshal(binding)
		if err := bindOwner(ctx, name, data); err != nil {
			return fmt.Errorf("update owner tunnel before grant delivery: %w", err)
		}
	}
	g := signRecord(s.key, "grant", grantBody{r.Ticket.Body.Cluster, key, r.Ticket.Body.Address, r.GrantExpires})
	if _, err := s.gateway(ctx, r, &g); err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	r = s.records[id]
	r.Published = true
	return s.save(id, r)
}

// The device signature binds the gateway-approved identity to this exact
// certificate request and claim. A tunnel address alone is not proof.
func enrollmentProof(token, claim string, csr []byte) []byte {
	raw, _ := json.Marshal([]string{token, claim, base64.StdEncoding.EncodeToString(csr)})
	return append([]byte("mesh-enrollment/wireguard/v1\x00"), raw...)
}

func (i *Issuer) reservationFor(token string) (reservation, bool) {
	if !i.configured() || !strings.HasPrefix(token, "wg1-") {
		return reservation{}, false
	}
	hash := identity(token)
	for _, r := range i.bootstrap.records {
		if r.TokenHash == hash && len(r.Peer) == ed25519.PublicKeySize && r.Gateway == i.invite.Body.Directory.PrimaryURL && i.now().Unix() < r.Ticket.Body.Expires {
			return r, true
		}
	}
	return reservation{}, false
}

const grantEndpoint = Endpoint + "/wireguard-grant"
const refreshGrantHeader = "X-Mesh-Refresh-Grant"

// Renewal is available only to the original claim from its tunnel address.
// Neither the peer key nor the address can be selected by the caller.
func (i *Issuer) renewGrant(w http.ResponseWriter, r *http.Request) {
	claim, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	i.mu.Lock()
	defer i.mu.Unlock()
	e := i.entries[identity(claim)]
	cert := e.certificate()
	now := i.now()
	if !ok || !i.configured() || e.TicketID == "" || e.Status.State != Approved || e.Status.IP != ip || cert == nil || !now.Before(cert.NotAfter) {
		http.Error(w, "no active WireGuard membership", http.StatusForbidden)
		return
	}
	binding, found := i.bootstrap.records[e.TicketID]
	if !found || binding.Gateway != i.invite.Body.Directory.PrimaryURL || binding.Ticket.Body.Address != ip || len(binding.Peer) != ed25519.PublicKeySize {
		http.Error(w, "device binding unavailable", http.StatusForbidden)
		return
	}
	g, err := i.renewBoundGrant(binding, now, r.Header.Get(refreshGrantHeader) == "1")
	if err != nil {
		http.Error(w, "could not save renewal", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(g)
}

// renewBoundGrant requires the issuer lock and an authorized, fixed device binding.
func (i *Issuer) renewBoundGrant(binding reservation, now time.Time, refresh bool) (grant, error) {
	expires := min(now.Add(i.wireGuardGrantLifetime()).Unix(), i.authority.cert.NotAfter.Unix())
	due := binding.GrantExpires <= now.Add(6*time.Hour).Unix()
	requested := refresh && expires >= binding.GrantExpires+int64((5*time.Minute)/time.Second)
	if (due || requested) && expires > binding.GrantExpires {
		binding.GrantExpires = expires
		if err := i.bootstrap.save(binding.Ticket.Body.ID, binding); err != nil {
			return grant{}, err
		}
	}
	return signRecord(i.bootstrap.key, "grant", grantBody{binding.Ticket.Body.Cluster, binding.Peer, binding.Ticket.Body.Address, binding.GrantExpires}), nil
}
