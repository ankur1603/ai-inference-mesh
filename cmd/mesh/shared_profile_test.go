package main

import (
	"ai-inference-mesh/internal/cluster"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type testBroker struct {
	pending, current, previous, blocked string
}

func (b *testBroker) Call(_ context.Context, action, mesh, token string) (string, error) {
	switch action {
	case "preflight":
		if mesh == b.blocked {
			return "", errors.New("approval missing")
		}
		b.pending = mesh
		return "ticket", nil
	case "commit":
		if token != "ticket" || b.pending != mesh {
			return "", errors.New("no ticket")
		}
		b.current, b.previous = mesh, b.current
	case "rollback":
		b.current = b.previous
	case "finish":
		b.pending = ""
	case "disconnect":
		b.current = ""
	default:
		return "", errors.New("unknown")
	}
	return "", nil
}
func TestSharedSwitchMigrationAndRecovery(t *testing.T) {
	root := t.TempDir()
	second := filepath.Join(root, "hosted")
	if err := os.Mkdir(second, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	broker := &testBroker{}
	fail := ""
	signed := map[string]string{}
	s := &meshSwitcher{ctx: ctx, root: root}
	s.shared = &sharedDesktop{service: broker, verify: func(_ context.Context, p *devicePortal, id string) error {
		if id != broker.current || signed[p.dir] != id || fail == id {
			return errors.New("wrong peer")
		}
		return nil
	}}
	for dir, name := range map[string]string{root: "First", second: "Second"} {
		author := filepath.Join(dir, "owner")
		desc, err := cluster.Create(author, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		signed[dir] = desc.Body.ID
		if err := writeOwnerSettings(author, ownerSettings{Name: name, Stopped: true}); err != nil {
			t.Fatal(err)
		}
		if err := s.shared.consent(ctx, dir, signed[dir], true); err != nil {
			t.Fatal(err)
		}
	}
	active := ""
	s.makePortal = func(ctx context.Context, dir string) *devicePortal {
		return &devicePortal{ctx: ctx, dir: dir, profileRoot: root, token: rand.Text(), admin: localAdmin{disabled: true}}
	}
	s.open = func(d *devicePortal) (http.Handler, func(), error) {
		if active != "" || d.shared && broker.current != signed[d.dir] {
			t.Fatal("unauthenticated or overlapping activation")
		}
		active = d.dir
		return d.routes(nil, nil), func() { active = "" }, nil
	}
	if err := s.restore(false); err != nil {
		t.Fatal(err)
	}
	defer s.close()
	broker.blocked = signed[second]
	before := s.current
	if w := postMesh(s, "hosted", before.token); w.Code != 409 || before != s.current {
		t.Fatal("preflight disconnected first mesh")
	}
	broker.blocked = ""
	fail = signed[second]
	if w := postMesh(s, "hosted", s.current.token); w.Code != 503 || broker.current != signed[root] || active != root {
		t.Fatal("authentication rollback", w.Code, active)
	}
	fail = ""
	if w := postMesh(s, "hosted", s.current.token); w.Code != 303 || active != second {
		t.Fatal("switch", w.Code)
	}
	s.close()
	broker.current = ""
	if err := s.restore(false); err != nil || active != second || !s.current.shared {
		t.Fatal("restore", err)
	}
	if err := s.shared.consent(ctx, root, signed[root], false); err != nil {
		t.Fatal(err)
	}
	if w := postMesh(s, "primary", s.current.token); w.Code != 303 || broker.current != "" || s.current.shared {
		t.Fatal("restore separate profile", w.Code)
	}
	if got := s.current.primaryID(); got != signed[root] {
		t.Fatal("identity replaced")
	}
}
