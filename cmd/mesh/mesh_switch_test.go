package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/wgservice"
)

func postMesh(s *meshSwitcher, key, token string) *httptest.ResponseRecorder {
	data := url.Values{"mesh": {key}, "token": {token}}
	r := httptest.NewRequest("POST", "http://127.0.0.1/cluster/switch", strings.NewReader(data.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestSwitchSingleActiveMesh(t *testing.T) {
	root := t.TempDir()
	second := filepath.Join(root, "hosted")
	if err := os.Mkdir(second, 0700); err != nil {
		t.Fatal(err)
	}
	for dir, name := range map[string]string{root: "First", second: "Second"} {
		author := filepath.Join(dir, "owner")
		if _, err := cluster.Create(author, name, nil); err != nil {
			t.Fatal(err)
		}
		if err := writeOwnerSettings(author, ownerSettings{Name: name, Stopped: true}); err != nil {
			t.Fatal(err)
		}
	}
	active := ""
	fail := false
	s := &meshSwitcher{ctx: t.Context(), root: root}
	s.makePortal = func(ctx context.Context, dir string) *devicePortal {
		return &devicePortal{ctx: ctx, dir: dir, profileRoot: root, token: rand.Text(), admin: localAdmin{disabled: true}}
	}
	s.open = func(d *devicePortal) (http.Handler, func(), error) {
		if active != "" {
			t.Fatal("profile overlap")
		}
		if fail && d.dir == second {
			return nil, nil, errors.New("startup failed")
		}
		active = d.dir
		return d.routes(nil, nil), func() {
			if d.ctx.Err() == nil {
				t.Error("previous context still active")
			}
			active = ""
		}, nil
	}
	if err := s.restore(false); err != nil {
		t.Fatal(err)
	}
	defer s.close()
	token := s.current.token
	for _, test := range []struct {
		key, token string
		code       int
	}{{"hosted", "wrong", 403}, {"../hosted", token, 400}, {"primary", token, 400}} {
		if w := postMesh(s, test.key, test.token); w.Code != test.code || active != root {
			t.Fatal(w.Code, active)
		}
	}
	fail = true
	if w := postMesh(s, "hosted", token); w.Code != 503 || active != root {
		t.Fatal("failed switch did not roll back", w.Code, active)
	}
	if _, err := os.Stat(filepath.Join(root, activeMeshFile)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	fail = false
	if w := postMesh(s, "hosted", s.current.token); w.Code != 303 || active != second {
		t.Fatal(w.Code, active)
	}
	s.close()
	if err := s.restore(false); err != nil || active != second {
		t.Fatal("restart", err, active)
	}
	if w := postMesh(s, "primary", token); w.Code != 403 || active != second {
		t.Fatal("accepted stale form")
	}
	if w := postMesh(s, "primary", s.current.token); w.Code != 303 || active != root {
		t.Fatal("switch back", w.Code, active)
	}
	w := postMesh(s, "new", s.current.token)
	if w.Code != 303 || w.Header().Get("Location") != "/create" || active == root {
		t.Fatal("create", w.Code, active)
	}
	setup := active
	s.close()
	if err := s.restore(false); err != nil || active != setup {
		t.Fatal("restart setup", err, active)
	}
	if w := postMesh(s, "primary", s.current.token); w.Code != 303 || active != root {
		t.Fatal("return from setup", w.Code, active)
	}
	s.close()
	if err := os.WriteFile(filepath.Join(root, activeMeshFile), []byte("../hosted"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.restore(false); err == nil || active != "" {
		t.Fatal("accepted unknown selector")
	}
}

func TestMeshSwitchDrain(t *testing.T) {
	c, err := openStageControl(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &devicePortal{}
	d.pages.control = c
	c.assignments([]workerAssignment{{State: "Ready"}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.drainForSwitch(ctx) }()
	select {
	case <-c.change:
	case <-time.After(2 * time.Second):
		t.Fatal("no drain request")
	}
	if !c.snapshot().Paused {
		t.Fatal("accepting work")
	}
	cancel()
	if err := <-done; err == nil || c.snapshot().Paused {
		t.Fatal("failed to resume on cancel")
	}
	c.assignments([]workerAssignment{{State: "Cached"}})
	if err := d.drainForSwitch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.marker); !os.IsNotExist(err) {
		t.Fatal("persisted transient pause")
	}
}

type fakeSwitchVPN struct {
	state   string
	changes []bool
}

func (f *fakeSwitchVPN) Status(context.Context, wgservice.Setup) string { return f.state }
func (f *fakeSwitchVPN) Control(_ context.Context, _ wgservice.Setup, start bool) error {
	f.changes = append(f.changes, start)
	if start {
		f.state = "active"
	} else {
		f.state = "stopped"
	}
	return nil
}

func TestSwitchSuspendsOnlyRunningTunnel(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "suspended")
	vpn := &fakeSwitchVPN{state: "stopped"}
	change := func(resume bool) error {
		return handoffTunnel(t.Context(), vpn, wgservice.Setup{ClusterID: "second"}, marker, resume)
	}
	if err := change(false); err != nil || len(vpn.changes) != 0 {
		t.Fatal("touched stopped VPN", err)
	}
	vpn.state = "unavailable"
	if err := change(false); err == nil {
		t.Fatal("unknown state allowed")
	}
	vpn.state = "active"
	if err := change(false); err != nil || len(vpn.changes) != 1 || vpn.changes[0] {
		t.Fatal("suspend", err)
	}
	vpn.state = "stopped"
	if err := change(true); err != nil || len(vpn.changes) != 2 || !vpn.changes[1] {
		t.Fatal("resume", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("stale suspension marker")
	}
}

func TestSwitchWaitsForStreamsAndRejectsNewWork(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	s := &meshSwitcher{current: &devicePortal{}, handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		w.WriteHeader(204)
	})}
	request := func() int {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/v1/models", nil))
		return w.Code
	}
	done := make(chan int, 1)
	go func() { done <- request() }()
	<-started
	if s.mu.TryLock() {
		s.mu.Unlock()
		close(finish)
		t.Fatal("switch overlapped stream")
	}
	close(finish)
	if <-done != 204 {
		t.Fatal("stream failed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if request() != 503 {
		t.Fatal("accepted a request during handoff")
	}
}
