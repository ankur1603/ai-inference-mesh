package main

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

func TestPortalPortSelection(t *testing.T) {
	if l, err := listenLocalPortal("0.0.0.0:0", true); err == nil {
		l.Close()
		t.Fatal("accepted non-loopback listener")
	}
	occupied, err := listenLocalPortal("127.0.0.1:0", true)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	addr := occupied.Addr().String()
	if l, err := listenLocalPortal(addr, false); !errors.Is(err, syscall.EADDRINUSE) {
		if l != nil {
			l.Close()
		}
		t.Fatalf("explicit port returned %v", err)
	}
	alternate, err := listenLocalPortal(addr, true)
	if err != nil {
		t.Fatal(err)
	}
	defer alternate.Close()
	bound := alternate.Addr().(*net.TCPAddr)
	if !bound.IP.IsLoopback() || bound.Port == 0 || bound.String() == addr {
		t.Fatal(bound)
	}
}
