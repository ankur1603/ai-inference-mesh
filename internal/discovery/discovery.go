// Package discovery locates serving-stage candidates in a cluster-scoped Kademlia DHT.
package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ai-inference-mesh/internal/placement"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	record "github.com/libp2p/go-libp2p-record"
	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	relay "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multihash"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

type Stage struct {
	Model  string `json:"model"`
	Bundle string `json:"bundle"`
	Rank   int    `json:"rank"`
}

type Config struct {
	Cluster                string
	Listen                 string
	ListenQUIC             string
	AdvertiseQUIC          string
	Identity               string
	Seeds                  []string
	CatalogValidator       record.Validator
	PeerKey                libcrypto.PrivKey
	RelaySeeds             []string
	ServeRelay             bool
	DiscoverLAN            bool
	RecoverOnNetworkChange bool
	Membership             *Membership
}

type Node struct {
	host        host.Host
	dht         *dht.IpfsDHT
	protocol    protocol.ID
	whole       protocol.ID
	stageData   protocol.ID
	stopLAN     func()
	relay       *relay.Relay
	ctx         context.Context
	cancel      context.CancelFunc
	providers   sync.Map
	coldStages  sync.Map
	coldWake    singleflight.Group
	claims      sync.Map
	capacity    sync.Map
	workerOffer atomic.Pointer[placement.WorkerOffer]
	handoff     atomic.Pointer[stageHandoffHandler]
	lookups     providerLookups
	directDials directDialLimiter
	seeds       atomic.Pointer[[]peer.AddrInfo]
	seedMu      sync.Mutex
	seedDials   singleflight.Group
	recovery    *networkRecovery
}

type provider struct {
	address string
	cancel  context.CancelFunc
}

const (
	maxProviders   = 8
	resolveTimeout = 2 * time.Second
)

func Open(ctx context.Context, config Config) (*Node, error) {
	if config.Cluster == "" || config.Identity == "" {
		return nil, errors.New("discovery needs both a cluster ID and an identity file")
	}
	seeds, err := parseAddresses(config.Seeds)
	if err != nil {
		return nil, err
	}
	relays, err := parseAddresses(config.RelaySeeds)
	if err != nil {
		return nil, err
	}
	key := config.PeerKey
	if key == nil {
		key, err = loadIdentity(config.Identity)
		if err != nil {
			return nil, err
		}
	}
	listen := []string{config.Listen}
	if config.ListenQUIC != "" {
		listen = append(listen, config.ListenQUIC)
	}
	if config.Membership == nil {
		for _, value := range listen {
			addr, err := multiaddr.NewMultiaddr(value)
			if err != nil {
				return nil, err
			}
			ip, err := addr.ValueForProtocol(multiaddr.P_IP4)
			if err != nil {
				ip, _ = addr.ValueForProtocol(multiaddr.P_IP6)
			}
			if !net.ParseIP(ip).IsLoopback() {
				return nil, errors.New("non-loopback discovery requires enrolled membership credentials")
			}
		}
	}
	opts := []libp2p.Option{libp2p.Identity(key), libp2p.ListenAddrStrings(listen...)}
	if config.AdvertiseQUIC != "" {
		if config.Membership == nil {
			return nil, errors.New("advertising an external QUIC address requires enrolled membership credentials")
		}
		address, err := multiaddr.NewMultiaddr(config.AdvertiseQUIC)
		if err != nil {
			return nil, fmt.Errorf("parse advertised QUIC address: %w", err)
		}
		opts = append(opts, libp2p.AddrsFactory(func([]multiaddr.Multiaddr) []multiaddr.Multiaddr {
			return []multiaddr.Multiaddr{address}
		}))
	}
	switch {
	case config.ServeRelay:
		if config.Membership == nil {
			return nil, errors.New("serving a relay requires enrolled membership credentials")
		}
		opts = append(opts, libp2p.EnableRelay(), libp2p.ForceReachabilityPublic())
	case len(relays) > 0:
		if len(relays) > 4 {
			return nil, errors.New("configure up to four static relays")
		}
		opts = append(opts, libp2p.EnableRelay(), libp2p.EnableHolePunching(), libp2p.ForceReachabilityPrivate())
	default:
		opts = append(opts, libp2p.DisableRelay())
	}
	ctx, cancel := context.WithCancel(ctx)
	local, err := libp2p.New(opts...)
	if err != nil {
		cancel()
		return nil, err
	}
	hash := sha256.Sum256([]byte(config.Cluster))
	prefix := protocol.ID("/mlx-mesh/" + hex.EncodeToString(hash[:]))
	if config.Membership != nil {
		local = protectHost(local, prefix+"/admission/1", *config.Membership)
	}
	node := &Node{host: local, protocol: prefix + "/stage-address/1", whole: prefix + "/whole-model/1",
		stageData: prefix + "/stage-data/1", ctx: ctx, cancel: cancel}
	mode := dht.ModeServer
	if err := node.requireWorker(); err != nil {
		if config.ServeRelay {
			cancel()
			_ = local.Close()
			return nil, err
		}
		mode = dht.ModeClient
	}
	node.seeds.Store(&seeds)
	if config.RecoverOnNetworkChange {
		node.recovery = newNetworkRecovery()
	}
	options := []dht.Option{dht.Mode(mode), dht.ProtocolPrefix(prefix),
		dht.BootstrapPeersFunc(func() []peer.AddrInfo { return *node.seeds.Load() })}
	if protected, ok := local.(*memberHost); ok {
		options = append(options, dht.RoutingTableFilter(func(_ any, id peer.ID) bool {
			return protected.verify(ctx, id) == nil
		}))
	}
	if config.CatalogValidator == nil {
		options = append(options, dht.DisableValues())
	} else {
		options = append(options, dht.Validator(config.CatalogValidator))
	}
	table, err := dht.New(local, options...)
	if err != nil {
		cancel()
		_ = local.Close()
		return nil, err
	}
	node.dht = table
	if config.ServeRelay {
		resources := relay.DefaultResources()
		resources.Limit.Data = 16 << 20
		resources.Limit.Duration = 5 * time.Minute
		// Install the relay handler through the same membership check as discovery.
		node.relay, err = relay.New(local, relay.WithResources(resources))
		if err != nil {
			node.Close()
			return nil, fmt.Errorf("start cluster relay: %w", err)
		}
		log.Print("serving relay for enrolled cluster peers")
	}
	local.SetStreamHandler(node.protocol, node.resolveEndpoint)
	if config.DiscoverLAN {
		node.stopLAN = startLAN(ctx, local, "_mesh-"+hex.EncodeToString(hash[:4])+"._udp", node.HandlePeerFound)
	}
	if len(relays) > 0 {
		if err := node.startRelayReservations(relays); err != nil {
			node.Close()
			return nil, err
		}
	}
	if err := table.Bootstrap(ctx); err != nil {
		node.Close()
		return nil, err
	}
	for _, address := range local.Addrs() {
		log.Printf("discovery address %s/p2p/%s", address, local.ID())
	}
	node.connectSeeds(seeds)
	go node.maintainSeeds()
	if node.recovery != nil {
		go node.watchNetwork()
	}
	return node, nil
}

func parseAddresses(values []string) ([]peer.AddrInfo, error) {
	var seeds []peer.AddrInfo
	for _, value := range values {
		address, err := multiaddr.NewMultiaddr(value)
		if err != nil {
			return nil, fmt.Errorf("invalid discovery address %q: %w", value, err)
		}
		info, err := peer.AddrInfoFromP2pAddr(address)
		if err != nil || len(info.Addrs) == 0 {
			return nil, fmt.Errorf("discovery address %q requires a transport address and peer ID", value)
		}
		seeds = append(seeds, *info)
	}
	return seeds, nil
}

// Streams adapts a cluster-scoped libp2p protocol to the inference transport.
type Streams struct {
	node     *Node
	protocol protocol.ID
}

func (n *Node) WholeStreams() Streams { return Streams{n, n.whole} }
func (n *Node) StageStreams() Streams { return Streams{n, n.stageData} }

// StageServiceAddress identifies a particular stage on a shared membership connection.
func StageServiceAddress(id string, stage Stage) (string, error) {
	key, err := stageKey(stage)
	if err != nil {
		return "", err
	}
	return "stage-p2p:" + id + "/" + key.String(), nil
}

func (n *Node) StageServiceStreams(service string) Streams {
	return Streams{n, n.stageData + "/" + protocol.ID(service)}
}

func (s Streams) OpenStream(ctx context.Context, id peer.ID) (network.Stream, error) {
	stream, err := s.node.host.NewStream(network.WithAllowLimitedConn(ctx, "mesh inference"), id, s.protocol)
	if err == nil && stream.Conn().Stat().Limited {
		s.node.tryDirect(id)
	}
	return stream, err
}

func (s Streams) ServeStreams(handle network.StreamHandler) func() {
	s.node.host.SetStreamHandler(s.protocol, handle)
	return func() { s.node.host.RemoveStreamHandler(s.protocol) }
}

func (n *Node) HandlePeerFound(info peer.AddrInfo) {
	if info.ID == n.host.ID() || n.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 3*time.Second)
	defer cancel()
	_ = n.host.Connect(ctx, info)
}

func (n *Node) ID() string { return n.host.ID().String() }

// Addresses returns the node's listening multiaddresses with its peer ID.
func (n *Node) Addresses() []string {
	addrs := n.host.Addrs()
	result := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		result = append(result, addr.String()+"/p2p/"+n.ID())
	}
	return result
}

func (n *Node) PutCatalog(ctx context.Context, key string, raw []byte) error {
	return n.dht.PutValue(ctx, key, raw)
}

func (n *Node) FetchCatalog(ctx context.Context, key string) ([]byte, error) {
	return n.dht.GetValue(ctx, key)
}

func (n *Node) connectSeeds(seeds []peer.AddrInfo) {
	for _, seed := range seeds {
		if seed.ID == n.host.ID() {
			continue
		}
		// Start promptly even if one of the configured seeds is offline.
		n.seedDials.DoChan(seed.String(), func() (any, error) {
			ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
			defer cancel()
			if err := n.host.Connect(ctx, seed); err != nil && n.ctx.Err() == nil {
				log.Printf("discovery seed %s: %v", seed.ID, err)
			}
			return nil, nil
		})
	}
}

// ReplaceSeeds changes the configured bootstrap addresses without closing
// working peer connections. Existing routes can continue serving requests.
func (n *Node) ReplaceSeeds(addresses []string) error {
	seeds, err := parseAddresses(addresses)
	if err != nil {
		return err
	}
	n.seedMu.Lock()
	defer n.seedMu.Unlock()
	if err := n.ctx.Err(); err != nil {
		return err
	}
	next := make(map[peer.ID]map[string]bool)
	for _, seed := range seeds {
		if next[seed.ID] == nil {
			next[seed.ID] = make(map[string]bool)
		}
		for _, addr := range seed.Addrs {
			next[seed.ID][addr.String()] = true
		}
	}
	for _, seed := range *n.seeds.Swap(&seeds) {
		for _, addr := range seed.Addrs {
			if !next[seed.ID][addr.String()] {
				n.host.Peerstore().SetAddr(seed.ID, addr, 0)
			}
		}
	}
	for _, seed := range seeds {
		if seed.ID != n.host.ID() {
			n.host.Peerstore().AddAddrs(seed.ID, seed.Addrs, peerstore.TempAddrTTL)
		}
	}
	n.connectSeeds(seeds)
	return nil
}

func (n *Node) maintainSeeds() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			if n.dht.RoutingTable().Size() == 0 {
				n.connectSeeds(*n.seeds.Load())
			}
		}
	}
}

func (n *Node) Close() {
	n.cancel()
	if n.relay != nil {
		_ = n.relay.Close()
	}
	if n.stopLAN != nil {
		n.stopLAN()
	}
	_ = n.host.Close()
	_ = n.dht.Close()
}

func stageKey(stage Stage) (cid.Cid, error) {
	digest, err := hex.DecodeString(stage.Bundle)
	if err != nil || len(digest) != sha256.Size || stage.Model == "" || stage.Rank < 0 {
		return cid.Undef, errors.New("invalid stage identity")
	}
	body, err := json.Marshal(stage)
	if err != nil {
		return cid.Undef, err
	}
	hash, err := multihash.Sum(body, multihash.SHA2_256, -1)
	if err != nil {
		return cid.Undef, err
	}
	return cid.NewCidV1(cid.Raw, hash), nil
}

func validEndpoint(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || net.ParseIP(host).IsUnspecified() {
		return false
	}
	value, err := strconv.ParseUint(port, 10, 16)
	return err == nil && value != 0
}

// Publish periodically advertises one service endpoint for this peer's lifetime.
func (n *Node) Publish(stage Stage, address string) error {
	if err := n.requireWorker(); err != nil {
		return err
	}
	key, err := stageKey(stage)
	if err != nil {
		return err
	}
	if !validProviderAddress(address, n.host.ID()) {
		return errors.New("stage discovery requires a routable QUIC address; set -peer-advertise when binding a wildcard")
	}
	ctx, cancel := context.WithCancel(n.ctx)
	previous, exists := n.providers.Swap(key.String(), provider{address, cancel})
	if exists {
		previous.(provider).cancel()
	}
	value, _ := n.claims.Load(placementKey(key).String())
	claim, _ := value.(*StageClaim)
	go n.publishLoop(ctx, key, stage.Rank, claim)
	return nil
}

// Unpublish removes the endpoint immediately. DHT records may persist until
// expiry, but the endpoint resolver no longer returns an address for them.
func (n *Node) Unpublish(stage Stage) {
	key, err := stageKey(stage)
	if err != nil {
		return
	}
	if previous, ok := n.providers.LoadAndDelete(key.String()); ok {
		previous.(provider).cancel()
	}
}

func (n *Node) resolveEndpoint(stream network.Stream) {
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(resolveTimeout))
	var queried string
	if err := json.NewDecoder(io.LimitReader(stream, 512)).Decode(&queried); err != nil {
		return
	}
	if key, ok := strings.CutPrefix(queried, "warm-cached:"); ok {
		if value, exists := n.coldStages.Load(key); exists && value.(*coldStage).wakeCached() {
			_ = json.NewEncoder(stream).Encode("warming")
		}
		return
	}
	if key, ok := strings.CutPrefix(queried, "warm:"); ok {
		if value, exists := n.coldStages.Load(key); exists && value.(*coldStage).wake() {
			_ = json.NewEncoder(stream).Encode("warming")
		}
		return
	}
	if value, exists := n.coldStages.Load(queried); exists && value.(*coldStage).ctx.Err() == nil {
		_ = json.NewEncoder(stream).Encode(value.(*coldStage).state)
		return
	}
	if queried == workerOfferQuery {
		if offer := n.workerOffer.Load(); offer != nil {
			raw, _ := json.Marshal(offer)
			_ = json.NewEncoder(stream).Encode(string(raw))
		}
		return
	}
	if value, ok := n.capacity.Load(queried); ok {
		ctx, cancel := context.WithTimeout(n.ctx, resolveTimeout)
		defer cancel()
		if offer, err := value.(func(context.Context) (placement.Offer, error))(ctx); err == nil && offer.Valid() {
			raw, _ := json.Marshal(offer)
			wire, _ := json.Marshal(string(raw))
			if len(wire) > 511 && offer.Fleet != nil {
				// Preserve the original offer for peers with the 512-byte
				// resolver limit when optional fields do not fit.
				offer.Fleet = nil
				raw, _ = json.Marshal(offer)
			}
			_ = json.NewEncoder(stream).Encode(string(raw))
		}
		return
	}
	if value, ok := n.providers.Load(queried); ok {
		_ = json.NewEncoder(stream).Encode(value.(provider).address)
	} else if value, ok := n.claims.Load(queried); ok {
		if status := value.(*StageClaim).status(); status != "" {
			_ = json.NewEncoder(stream).Encode(status)
		}
	}
}

func (n *Node) publishLoop(ctx context.Context, key cid.Cid, rank int, claim *StageClaim) {
	published := false
	for ctx.Err() == nil {
		var networkChanged <-chan struct{}
		if n.recovery != nil {
			networkChanged = n.recovery.changed()
		}
		announce, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := n.dht.Provide(announce, key, true)
		cancel()
		delay := 2 * time.Second
		if err == nil {
			if claim != nil {
				claim.Release()
				claim = nil
			}
			if !published && rank >= 0 {
				log.Printf("discovery published stage %d", rank)
			}
			published = true
			delay = time.Minute + time.Duration(rand.IntN(15))*time.Second
		} else if published {
			if rank >= 0 {
				log.Printf("refresh stage %d discovery: %v", rank, err)
			}
			published = false
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-networkChanged:
			timer.Stop()
		}
	}
}

// Find returns candidate endpoints; the inference router still validates and reserves them.
func (n *Node) Find(ctx context.Context, stage Stage) ([]string, error) {
	key, err := stageKey(stage)
	if err != nil {
		return nil, err
	}
	var addresses []string
	seen := make(map[string]bool)
	if local, ok := n.providers.Load(key.String()); ok {
		address := local.(provider).address
		seen[address] = true
		addresses = append(addresses, address)
	}
	answers := n.providerResponses(ctx, key, maxProviders)
	if len(answers) == 0 && n.recovery != nil {
		answers = n.connectedStageProviders(ctx, key)
	}
	for _, answer := range answers {
		address := answer.value
		if validProviderAddress(address, answer.id) && !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
			if len(addresses) == maxProviders {
				break
			}
		}
	}
	return addresses, nil
}

type providerResponse struct {
	id    peer.ID
	value string
}

func (n *Node) providerResponses(ctx context.Context, key cid.Cid, limit int) []providerResponse {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var entries []providerResponse
	var mu sync.Mutex
	var lookups errgroup.Group
	lookups.SetLimit(8)
	for info := range n.dht.FindProvidersAsync(ctx, key, limit) {
		if info.ID == n.host.ID() {
			continue
		}
		lookups.Go(func() error {
			value, err := n.queryProvider(ctx, info, key)
			if err == nil {
				mu.Lock()
				entries = append(entries, providerResponse{info.ID, value})
				mu.Unlock()
			}
			return nil
		})
	}
	_ = lookups.Wait()
	return entries
}

func validProviderAddress(address string, id peer.ID) bool {
	if service, ok := strings.CutPrefix(address, "stage-p2p:"+id.String()+"/"); ok {
		key, err := cid.Decode(service)
		return err == nil && key.Version() == 1 && key.Type() == cid.Raw && key.String() == service
	}
	return validEndpoint(address) || address == "p2p:"+id.String() || address == "stage-p2p:"+id.String()
}

func (n *Node) queryProvider(ctx context.Context, provider peer.AddrInfo, key cid.Cid) (string, error) {
	value, _, err := n.queryPeer(ctx, provider, key.String())
	return value, err
}

func (n *Node) queryPeer(ctx context.Context, provider peer.AddrInfo, query string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	ctx = network.WithAllowLimitedConn(ctx, "mesh provider resolution")
	if err := n.host.Connect(ctx, provider); err != nil {
		return "", false, err
	}
	if h, ok := n.host.(*memberHost); ok {
		member, err := h.member(ctx, provider.ID)
		if err != nil {
			return "", false, err
		}
		if !member.canServe {
			return "", false, errors.New("provider membership does not allow serving as a worker")
		}
	}
	stream, err := n.host.NewStream(ctx, provider.ID, n.protocol)
	if err != nil {
		return "", false, err
	}
	defer stream.Close()
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	if err := json.NewEncoder(stream).Encode(query); err != nil {
		return "", false, err
	}
	var answer string
	err = json.NewDecoder(io.LimitReader(stream, 512)).Decode(&answer)
	return answer, err == nil || errors.Is(err, io.EOF), err
}
