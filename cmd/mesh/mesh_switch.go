package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/localapi"
)

const activeMeshFile = "active-mesh"

// Keep the loopback listener stable. An HTTP request holds a read lease until
// its response (including streaming) finishes. Reject arrivals during a switch
// so a request for the old mesh cannot silently run on the new one.
type meshSwitcher struct {
	shared     *sharedDesktop
	ctx        context.Context
	root       string
	makePortal func(context.Context, string) *devicePortal
	open       func(*devicePortal) (http.Handler, func(), error)
	mu         sync.RWMutex
	current    *devicePortal
	handler    http.Handler
	shutdown   func()
}

func (s *meshSwitcher) restore(container bool) error {
	if container {
		return s.start(s.root)
	}
	data, err := os.ReadFile(filepath.Join(s.root, activeMeshFile))
	key := strings.TrimSpace(string(data))
	if errors.Is(err, os.ErrNotExist) || err == nil && key == "primary" {
		return s.reopen(s.root)
	}
	if err != nil {
		return err
	}
	d := &devicePortal{dir: s.root}
	for _, row := range d.savedMeshes() {
		if row.Key == key {
			return s.reopen(row.dir)
		}
	}
	// An interrupted create flow may have selected an empty setup directory.
	if id, ok := strings.CutPrefix(key, "owned/"); ok && len(id) == 64 {
		if _, err := hex.DecodeString(id); err == nil {
			dir := filepath.Join(s.root, "owned", id)
			if info, err := os.Lstat(dir); err == nil && info.IsDir() {
				return s.reopen(dir)
			}
		}
	}
	return errors.New("selected mesh profile is missing or unreadable")
}

func (s *meshSwitcher) start(dir string) error { return s.startMode(dir, "") }
func (s *meshSwitcher) startMode(dir string, sharedID string) error {
	ctx, cancel := context.WithCancel(s.ctx)
	d := s.makePortal(ctx, dir)
	d.shared = sharedID != ""
	d.sharedService = s.shared
	owner, err := readOwnerSettings(d.author())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		cancel()
		return err
	}
	if owner != nil && d.joinOnly {
		cancel()
		return errors.New("container worker mode requires a device directory without an owner profile")
	}
	d.owner = owner
	if d.shared {
		if d.primaryID() != sharedID {
			cancel()
			return errors.New("mesh changed during switch")
		}
		auth, done := context.WithTimeout(ctx, 10*time.Second)
		err = s.shared.verify(auth, d, sharedID)
		done()
		if err != nil {
			cancel()
			return err
		}
	}
	// Opening a joined portal immediately starts polling. Finish the service
	// transition first so polling cannot race a companion start.
	_, markerErr := os.Stat(filepath.Join(dir, tunnelSuspendedFile))
	if err = d.switchTunnel(true); err != nil {
		cancel()
		return err
	}
	handler, cleanup, err := s.open(d)
	if err != nil {
		cancel()
		if markerErr == nil {
			err = errors.Join(err, d.switchTunnel(false))
		}
		return err
	}
	if owner != nil && !owner.Stopped {
		d.startOwner()
	}
	var monitors sync.WaitGroup
	monitors.Go(d.retryOwnerTunnel)
	if !d.shared {
		monitors.Go(d.renewOwner)
	}
	monitors.Go(d.maintainPublicListing)
	s.current, s.handler = d, handler
	s.shutdown = func() {
		cancel()
		cleanup()
		monitors.Wait()
		d.mu.Lock()
		done := d.done
		d.mu.Unlock()
		if done != nil {
			<-done
		}
	}
	return nil
}

func (s *meshSwitcher) close() {
	if s.shutdown != nil {
		s.shutdown()
	}
	s.current, s.handler, s.shutdown = nil, nil, nil
}

func (s *meshSwitcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.mu.TryRLock() {
		http.Error(w, "Mesh switch in progress", 503)
		return
	}
	d := s.current
	if d == nil {
		s.mu.RUnlock()
		http.Error(w, "Restart Mesh to reopen your saved profile", 503)
		return
	}
	if r.URL.Path == "/cluster/switch" && r.Method == http.MethodPost && !d.joinOnly {
		s.mu.RUnlock()
		localapi.LoopbackOnly(d.admin.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.change(w, r, d)
		}))).ServeHTTP(w, r)
		return
	}
	defer s.mu.RUnlock()
	s.handler.ServeHTTP(w, r)
}

func (s *meshSwitcher) change(w http.ResponseWriter, r *http.Request, d *devicePortal) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil || d.token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Reload Clusters before switching", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != d || r.Context().Err() != nil || s.ctx.Err() != nil {
		http.Error(w, "The active mesh changed. Reload Clusters.", 409)
		return
	}
	key := r.PostForm.Get("mesh")
	var dir string
	next := "/"
	if key == "new" && d.primaryID() != "" {
		var id [32]byte
		rand.Read(id[:])
		key = "owned/" + hex.EncodeToString(id[:])
		dir = filepath.Join(s.root, key)
		if err := os.MkdirAll(dir, 0700); err != nil {
			http.Error(w, "Unable to prepare a new mesh", 500)
			return
		}
		next = "/create"
	} else {
		for _, row := range d.savedMeshes() {
			if row.Key == key && row.dir != d.dir {
				dir = row.dir
				break
			}
		}
	}
	if dir == "" {
		http.Error(w, "Choose another saved mesh", 400)
		return
	}
	target, token, err := s.prepare(r.Context(), dir)
	if err != nil {
		http.Error(w, "This saved mesh needs an approved connection. Your selection has not changed.", 409)
		return
	}
	if err := d.drainForSwitch(r.Context()); err != nil {
		http.Error(w, "Still serving requests. Try switching again when idle.", 409)
		return
	}
	s.close()
	err = s.detach(d, target != "")
	if err == nil {
		err = s.activate(dir, target, token)
	}
	if err == nil {
		err = cluster.WritePrivate(filepath.Join(s.root, activeMeshFile), []byte(key+"\n"))
		if err != nil {
			failed := s.current
			s.close()
			if stopErr := s.detach(failed, false); stopErr != nil {
				log.Printf("could not stop new tunnel: %v", stopErr)
				http.Error(w, "Could not restore the previous tunnel. Check Mesh VPN before restarting.", 503)
				return
			}
		}
	}
	if err != nil {
		log.Printf("switch mesh: %v", err)
		if restoreErr := s.reopen(d.dir); restoreErr != nil {
			log.Printf("restore mesh: %v", restoreErr)
			http.Error(w, "Could not reopen the previous mesh. Check Mesh VPN and restart Mesh.", 503)
			return
		}
		http.Error(w, "Switch failed. Previous mesh reopened. Check Mesh VPN and the portal log.", 503)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (d *devicePortal) drainForSwitch(ctx context.Context) error {
	c := d.pages.servingControl()
	if c == nil {
		return ctx.Err()
	}
	c.mu.Lock()
	c.switching = true
	c.notify()
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		busy := false
		for _, a := range c.snapshot().Assignments {
			if a.State != "Cached" && a.State != "Download required" {
				busy = true
				break
			}
		}
		if !busy && ctx.Err() == nil {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			c.mu.Lock()
			c.switching = false
			c.notify()
			c.mu.Unlock()
			return fmt.Errorf("drain mesh: %w", ctx.Err())
		}
	}
}
