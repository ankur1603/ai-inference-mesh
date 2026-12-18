package discovery

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

func TestLANBrowseCanExitBeforeOpeningMulticastSockets(t *testing.T) {
	unavailable := errors.New("no multicast interface")
	done := make(chan error, 1)
	go func() {
		done <- browseLAN(t.Context(), func(chan<- *zeroconf.ServiceEntry) error {
			return unavailable // Startup failed before Browse took ownership of the channel.
		}, func(*zeroconf.ServiceEntry) {})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, unavailable) {
			t.Fatalf("browse returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("LAN shutdown waited for a channel that was never closed")
	}
}

func TestLANAdvertisementRefreshesWhenWiFiAddressChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticks := make(chan time.Time)
	registered, stopped := make(chan string, 2), make(chan string, 2)
	var switched atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchLAN(ctx, ticks, func() (lanAdvertisement, error) {
			ip := "192.168.0.118"
			if switched.Load() {
				ip = "192.168.1.21"
			}
			return lanAdvertisement{ips: []string{ip}, text: []string{"dnsaddr=/ip4/" + ip + "/tcp/41001"}}, nil
		}, func(adv lanAdvertisement) (*lanListener, error) {
			ip := adv.ips[0]
			registered <- ip
			closed := make(chan struct{})
			return &lanListener{done: closed, stop: func() { stopped <- ip; close(closed) }}, nil
		}, func(lanAdvertisement, lanAdvertisement) {})
	}()
	expect := func(ch <-chan string, want string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for %s", want)
		}
	}
	expect(registered, "192.168.0.118")
	switched.Store(true)
	ticks <- time.Now()
	expect(stopped, "192.168.0.118")
	expect(registered, "192.168.1.21")
	cancel()
	expect(stopped, "192.168.1.21")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("LAN discovery did not shut down")
	}
}
