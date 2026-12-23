package main

import (
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/ownerkey"
	"ai-inference-mesh/internal/wgservice"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testOwner struct {
	status             string
	installs, renewals int
	deny               bool
}

func (o *testOwner) Prepare(_ context.Context, s wgservice.Setup) error {
	path := filepath.Join(s.StateDir, "wireguard", s.ClusterID, "device.json")
	if s.PublicKey() != "" {
		return nil
	}
	_, k, _ := ed25519.GenerateKey(nil)
	data, _ := json.Marshal(map[string][]byte{"SigningKey": k})
	return cluster.WritePrivate(path, data)
}
func (o *testOwner) Status(context.Context, wgservice.Setup) string { return o.status }
func (o *testOwner) InstallOwner(_ context.Context, _ wgservice.Setup, _ json.RawMessage) error {
	o.installs++
	if o.deny {
		return errors.New("canceled")
	}
	o.status = "running"
	return nil
}
func (o *testOwner) Renew(context.Context, wgservice.Setup, json.RawMessage) error {
	o.renewals++
	return nil
}
func (o *testOwner) Control(context.Context, wgservice.Setup, bool) error {
	return errors.New("unexpected control")
}
func TestManagedOwner(t *testing.T) {
	dir := t.TempDir()
	pub, k, _ := ed25519.GenerateKey(nil)
	o := &testOwner{status: "not installed", deny: true}
	registrations := 0
	p := ownerProvisioner{tunnel: o, key: func(string, string, ed25519.PrivateKey) (ed25519.PrivateKey, error) { return k, nil },
		bound: func(ip net.IP) bool { return ip.String() == "10.77.0.10" || o.status == "running" },
		register: func(_ context.Context, url, key string) error {
			if url != ownerGateway || key != base64.StdEncoding.EncodeToString(pub) {
				t.Fatal("wrong registration")
			}
			registrations++
			return nil
		},
		verify: func(_ context.Context, s wgservice.Setup, g json.RawMessage) error {
			var signed struct {
				Body      json.RawMessage
				Signature []byte
			}
			if json.Unmarshal(g, &signed) != nil || !ed25519.Verify(pub, append([]byte("mesh-vpn/v1/grant\x00"), signed.Body...), signed.Signature) {
				t.Fatal("invalid owner grant")
			}
			if registrations == 0 {
				return enrollment.ErrUnregistered
			}
			return nil
		}}
	if _, _, err := p.apply(t.Context(), dir, cluster.WireGuardDirectory{}, nil); err == nil || o.installs != 1 {
		t.Fatal("canceled setup succeeded")
	}
	o.deny = false
	l, d, e := p.apply(t.Context(), dir, cluster.WireGuardDirectory{}, nil)
	if e != nil || l.IP != "10.77.0.11" || registrations != 1 || o.installs != 2 || d.PrimaryURL != ownerGateway {
		t.Fatal(l, e)
	}
	if _, _, e = p.apply(t.Context(), dir, d, nil); e != nil || o.renewals != 0 || o.installs != 2 {
		t.Fatal("reinstalled")
	}
	l.Expires = time.Now().Add(time.Hour).Unix()
	if e = saveOwnerLease(dir, l); e != nil {
		t.Fatal(e)
	}
	if _, _, e = p.apply(t.Context(), dir, d, nil); e != nil || o.renewals != 1 {
		t.Fatal("renewal", e)
	}
	p.verify = func(context.Context, wgservice.Setup, json.RawMessage) error { return errors.New("disconnected") }
	if _, _, e = p.apply(t.Context(), dir, d, nil); e == nil || registrations != 1 {
		t.Fatal("unexpected gateway fallback")
	}
	if _, e = os.Stat(filepath.Join(dir, "lease.json")); e != nil {
		t.Fatal(e)
	}
}

func TestOwnerSetupUI(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "owner-csrf"}
	for _, saved := range []bool{false, true} {
		if saved {
			d.owner = &ownerSettings{Name: "LAN", IP: "127.0.0.1"}
		}
		w := httptest.NewRecorder()
		d.createPage(w, httptest.NewRequest("GET", "/create", nil))
		page := w.Body.String()
		if strings.Contains(page, "WireGuard · Set up automatically") != ownerkey.Available || !strings.Contains(page, "Advanced settings") || !strings.Contains(page, "directory_authority") {
			t.Fatal("missing setup option or manual fallback")
		}
	}
}
