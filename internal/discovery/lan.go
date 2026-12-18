package discovery

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/zeroconf/v2"
	"github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

const lanDNSPrefix = "dnsaddr="

type lanAdvertisement struct {
	ips, text []string
}

func startLAN(ctx context.Context, h host.Host, service string, found func(peer.AddrInfo)) func() {
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		watchLAN(ctx, ticker.C, func() (lanAdvertisement, error) {
			// Resolve live OS addresses directly. The swarm caches expanded
			// listener addresses, which can be stale during a Wi-Fi switch.
			addrs, err := manet.ResolveUnspecifiedAddresses(h.Network().ListenAddresses(), nil)
			if err != nil {
				return lanAdvertisement{}, err
			}
			return lanAddresses(h.ID(), addrs)
		}, func(adv lanAdvertisement) (*lanListener, error) {
			return listenLAN(ctx, h.ID(), service, adv, found)
		}, func(previous, next lanAdvertisement) {
			closeStaleLANConnections(h, previous.ips, next.ips)
		})
	}()
	return func() { cancel(); <-stopped }
}

type lanListener struct {
	done <-chan struct{}
	stop func()
}

func watchLAN(ctx context.Context, ticks <-chan time.Time, snapshot func() (lanAdvertisement, error),
	start func(lanAdvertisement) (*lanListener, error), changed func(lanAdvertisement, lanAdvertisement)) {
	var listener *lanListener
	var last lanAdvertisement
	var lastError string
	var retryAt time.Time
	defer func() {
		if listener != nil {
			listener.stop()
		}
	}()
	for ctx.Err() == nil {
		current, err := snapshot()
		if err != nil {
			current = lanAdvertisement{}
		}
		addressesChanged := !slices.Equal(last.text, current.text)
		if addressesChanged {
			changed(last, current)
			last = current
			retryAt = time.Time{}
		}
		if listener != nil {
			select {
			case <-listener.done:
				listener.stop()
				listener = nil
				if !addressesChanged {
					retryAt = time.Now().Add(15 * time.Second)
				}
			default:
				if addressesChanged {
					listener.stop()
					listener = nil
				}
			}
		}
		if err == nil && listener == nil && len(current.text) != 0 && !time.Now().Before(retryAt) {
			listener, err = start(current)
			if err != nil {
				retryAt = time.Now().Add(15 * time.Second)
			}
		}
		if err == nil {
			lastError = ""
		} else if err.Error() != lastError && ctx.Err() == nil {
			lastError = err.Error()
			log.Printf("LAN peer discovery unavailable: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

func lanAddresses(id peer.ID, addrs []multiaddr.Multiaddr) (lanAdvertisement, error) {
	var eligible []multiaddr.Multiaddr
	var ips []string
	for _, addr := range addrs {
		// Advertise Mesh's direct IP transports over multicast.
		_, transport := multiaddr.SplitLast(addr)
		if transport == nil || (transport.Protocol().Code != multiaddr.P_TCP && transport.Protocol().Code != multiaddr.P_QUIC_V1) {
			continue
		}
		first, _ := multiaddr.SplitFirst(addr)
		if first == nil {
			continue
		}
		ip := first.Value()
		if net.ParseIP(ip) == nil {
			continue
		}
		if first.Protocol().Code != multiaddr.P_IP4 && first.Protocol().Code != multiaddr.P_IP6 {
			continue
		}
		ips = append(ips, ip)
		eligible = append(eligible, addr)
	}
	if len(eligible) == 0 {
		return lanAdvertisement{}, errors.New("no direct IP addresses for LAN discovery")
	}
	p2p, err := peer.AddrInfoToP2pAddrs(&peer.AddrInfo{ID: id, Addrs: eligible})
	if err != nil {
		return lanAdvertisement{}, err
	}
	text := make([]string, 0, len(p2p))
	for _, address := range p2p {
		text = append(text, lanDNSPrefix+address.String())
	}
	slices.Sort(ips)
	slices.Sort(text)
	return lanAdvertisement{slices.Compact(ips), slices.Compact(text)}, nil
}

func closeStaleLANConnections(h host.Host, previous, next []string) {
	if len(previous) == 0 {
		return
	}
	for _, conn := range h.Network().Conns() {
		first, _ := multiaddr.SplitFirst(conn.LocalMultiaddr())
		if first != nil && slices.Contains(previous, first.Value()) && !slices.Contains(next, first.Value()) {
			_ = conn.Close()
		}
	}
}

func listenLAN(ctx context.Context, self peer.ID, service string, adv lanAdvertisement, found func(peer.AddrInfo)) (*lanListener, error) {
	// DNS-SD needs address records. Peer routing uses the TXT multiaddresses.
	var ips []string
	var ipv4, ipv6 bool
	for _, ip := range adv.ips {
		isIPv4 := net.ParseIP(ip).To4() != nil
		if (isIPv4 && !ipv4) || (!isIPv4 && !ipv6) {
			ips = append(ips, ip)
			ipv4, ipv6 = ipv4 || isIPv4, ipv6 || !isIPv4
		}
	}
	name := "mesh-" + rand.Text()
	server, err := zeroconf.RegisterProxy(name, service, "local", 4001, name, ips, adv.text, nil)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := browseLAN(ctx, func(entries chan<- *zeroconf.ServiceEntry) error {
			return zeroconf.Browse(ctx, service, "local", entries)
		}, func(entry *zeroconf.ServiceEntry) {
			var addrs []multiaddr.Multiaddr
			for _, text := range entry.Text {
				value, ok := strings.CutPrefix(text, lanDNSPrefix)
				if !ok {
					continue
				}
				if addr, err := multiaddr.NewMultiaddr(value); err == nil {
					addrs = append(addrs, addr)
				}
			}
			peers, err := peer.AddrInfosFromP2pAddrs(addrs...)
			if err == nil {
				for _, info := range peers {
					if info.ID != self {
						go found(info)
					}
				}
			}
		}); err != nil && ctx.Err() == nil {
			log.Printf("LAN peer browsing unavailable: %v", err)
		}
	}()
	return &lanListener{done: stopped, stop: func() {
		cancel()
		server.Shutdown()
		<-stopped
	}}, nil
}

// A failed Browse can return before the library owns or closes the result channel.
func browseLAN(ctx context.Context, browse func(chan<- *zeroconf.ServiceEntry) error, found func(*zeroconf.ServiceEntry)) error {
	entries := make(chan *zeroconf.ServiceEntry, 32)
	done := make(chan error, 1)
	go func() { done <- browse(entries) }()
	for {
		select {
		case err := <-done:
			return err
		case entry, ok := <-entries:
			if !ok {
				return <-done
			}
			// Keep consuming until Browse returns so its pending send can finish.
			if ctx.Err() == nil {
				found(entry)
			}
		}
	}
}
