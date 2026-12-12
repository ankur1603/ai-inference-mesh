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
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multihash"
)

type Stage struct {
	Model  string `json:"model"`
	Bundle string `json:"bundle"`
	Rank   int    `json:"rank"`
}

type Config struct {
	Cluster  string
	Listen   string
	Identity string
	Seeds    []string
}

type Node struct {
	host     host.Host
	dht      *dht.IpfsDHT
	protocol protocol.ID
	ctx      context.Context
	cancel   context.CancelFunc
}

const (
	maxProviders   = 8
	resolveTimeout = 2 * time.Second
)

func Open(ctx context.Context, config Config) (*Node, error) {
	if config.Cluster == "" || config.Identity == "" {
		return nil, errors.New("discovery needs both a cluster ID and an identity file")
	}
	var seeds []peer.AddrInfo
	for _, value := range config.Seeds {
		address, err := multiaddr.NewMultiaddr(value)
		if err != nil {
			return nil, fmt.Errorf("invalid discovery seed %q: %w", value, err)
		}
		info, err := peer.AddrInfoFromP2pAddr(address)
		if err != nil {
			return nil, fmt.Errorf("seed %q needs a peer ID: %w", value, err)
		}
		if len(info.Addrs) == 0 {
			return nil, fmt.Errorf("seed %q needs a transport address", value)
		}
		seeds = append(seeds, *info)
	}
	key, err := loadIdentity(config.Identity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	local, err := libp2p.New(libp2p.Identity(key), libp2p.ListenAddrStrings(config.Listen), libp2p.DisableRelay())
	if err != nil {
		cancel()
		return nil, err
	}
	hash := sha256.Sum256([]byte(config.Cluster))
	prefix := protocol.ID("/mlx-mesh/" + hex.EncodeToString(hash[:]))
	table, err := dht.New(local, dht.Mode(dht.ModeServer),
		dht.ProtocolPrefix(prefix), dht.BootstrapPeers(seeds...), dht.DisableValues())
	if err != nil {
		cancel()
		_ = local.Close()
		return nil, err
	}
	node := &Node{host: local, dht: table, protocol: prefix + "/stage-address/1", ctx: ctx, cancel: cancel}
	if err := table.Bootstrap(ctx); err != nil {
		node.Close()
		return nil, err
	}
	for _, address := range local.Addrs() {
		log.Printf("discovery address %s/p2p/%s", address, local.ID())
	}
	if len(seeds) != 0 {
		node.connectSeeds(seeds)
		go node.maintainSeeds(seeds)
	}
	return node, nil
}

func (n *Node) connectSeeds(seeds []peer.AddrInfo) {
	for _, seed := range seeds {
		if seed.ID == n.host.ID() {
			continue
		}
		// Start promptly even if one of the configured seeds is offline.
		go func() {
			ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
			defer cancel()
			if err := n.host.Connect(ctx, seed); err != nil && n.ctx.Err() == nil {
				log.Printf("discovery seed %s: %v", seed.ID, err)
			}
		}()
	}
}

func (n *Node) maintainSeeds(seeds []peer.AddrInfo) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			if n.dht.RoutingTable().Size() == 0 {
				n.connectSeeds(seeds)
			}
		}
	}
}

func (n *Node) Close() {
	n.cancel()
	_ = n.dht.Close()
	_ = n.host.Close()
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

// Publish installs one endpoint resolver and periodically advertises the stage.
// Each stage daemon owns one stage and its advertisement for its lifetime.
func (n *Node) Publish(stage Stage, address string) error {
	key, err := stageKey(stage)
	if err != nil {
		return err
	}
	if !validEndpoint(address) {
		return errors.New("stage discovery requires a routable QUIC address; set -peer-advertise when binding a wildcard")
	}
	n.host.SetStreamHandler(n.protocol, func(stream network.Stream) {
		defer stream.Close()
		_ = stream.SetDeadline(time.Now().Add(resolveTimeout))
		var queried string
		if err := json.NewDecoder(io.LimitReader(stream, 512)).Decode(&queried); err == nil && queried == key.String() {
			_ = json.NewEncoder(stream).Encode(address)
		}
	})
	go n.publishLoop(key, stage.Rank)
	return nil
}

func (n *Node) publishLoop(key cid.Cid, rank int) {
	published := false
	for n.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
		err := n.dht.Provide(ctx, key, true)
		cancel()
		delay := 2 * time.Second
		if err == nil {
			if !published {
				log.Printf("discovery published stage %d", rank)
			}
			published = true
			delay = time.Minute + time.Duration(rand.IntN(15))*time.Second
		} else if published {
			log.Printf("refresh stage %d discovery: %v", rank, err)
			published = false
		}
		timer := time.NewTimer(delay)
		select {
		case <-n.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Find returns candidate endpoints; the inference router still validates and reserves them.
func (n *Node) Find(ctx context.Context, stage Stage) ([]string, error) {
	key, err := stageKey(stage)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var addresses []string
	seen := make(map[string]bool)
	for provider := range n.dht.FindProvidersAsync(ctx, key, maxProviders) {
		address, err := n.resolve(ctx, provider, key)
		if err == nil && !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	return addresses, nil
}

func (n *Node) resolve(ctx context.Context, provider peer.AddrInfo, key cid.Cid) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	if err := n.host.Connect(ctx, provider); err != nil {
		return "", err
	}
	stream, err := n.host.NewStream(ctx, provider.ID, n.protocol)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	deadline, _ := ctx.Deadline()
	_ = stream.SetDeadline(deadline)
	if err := json.NewEncoder(stream).Encode(key.String()); err != nil {
		return "", err
	}
	var address string
	if err := json.NewDecoder(io.LimitReader(stream, 512)).Decode(&address); err != nil {
		return "", err
	}
	if !validEndpoint(address) {
		return "", errors.New("invalid advertised endpoint")
	}
	return address, nil
}
