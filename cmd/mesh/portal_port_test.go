package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestPortalPortSelection(t *testing.T) {
	if l, err := listenLoopback("0.0.0.0:0", true); err == nil {
		l.Close()
		t.Fatal("accepted non-loopback listener")
	}
	occupied, err := listenLoopback("127.0.0.1:0", true)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	addr := occupied.Addr().String()
	if l, err := listenLoopback(addr, false); !errors.Is(err, portalAddressInUse) {
		if l != nil {
			l.Close()
		}
		t.Fatalf("explicit port returned %v", err)
	}
	alternate, err := listenLoopback(addr, true)
	if err != nil {
		t.Fatal(err)
	}
	defer alternate.Close()
	bound := alternate.Addr().(*net.TCPAddr)
	if !bound.IP.IsLoopback() || bound.Port == 0 || bound.String() == addr {
		t.Fatal(bound)
	}
}

func TestBusyExplicitPortLeavesDeviceUninitialized(t *testing.T) {
	busy, err := listenLoopback("127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	dir := t.TempDir()
	err = runDevicePortal([]string{"-listen", busy.Addr().String(), "-dir", dir})
	if !errors.Is(err, portalAddressInUse) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "admin.token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("portal initialized device before binding: %v", err)
	}
}
