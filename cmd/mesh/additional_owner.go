package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// Use a separate device profile so creating an owner never replaces the
// catalog, credentials or worker of the current cluster.
func (d *devicePortal) serveNewOwner(w http.ResponseWriter, r *http.Request) {
	a := &d.additional
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || d.ctx == nil || d.ctx.Err() != nil {
		http.Error(w, "Mesh is stopping", http.StatusServiceUnavailable)
		return
	}
	if err := d.openAdditionalOwner(); err != nil {
		log.Printf("open additional owner: %v", err)
		http.Error(w, "Could not open the additional cluster setup", http.StatusServiceUnavailable)
		return
	}
	http.Redirect(w, r, a.owner.base+"/create", http.StatusSeeOther)
}

// Called during startup or with additional.mu held.
func (d *devicePortal) openAdditionalOwner() error {
	a := &d.additional
	if a.owner != nil {
		return nil
	}
	child := &devicePortal{dir: filepath.Join(d.dir, "hosted"), ctx: d.ctx, parentHome: a.home, token: rand.Text(),
		admin: d.admin, stageRuntime: d.stageRuntime, runtimeOptions: d.runtimeOptions, nodeLogs: d.nodeLogs,
		publicDirectory: d.publicDirectory, publicListingWake: make(chan struct{}, 1),
		ownerCompanion: d.ownerCompanion, discoveryPort: d.discoveryPort, enrollPort: d.enrollPort, serveRelay: d.serveRelay}
	owner, err := readOwnerSettings(child.author())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if owner == nil {
		discovery, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			return err
		}
		defer discovery.Close()
		enrollment, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			return err
		}
		defer enrollment.Close()
		child.discoveryPort = discovery.Addr().(*net.TCPAddr).Port
		child.enrollPort = enrollment.Addr().(*net.TCPAddr).Port
	}
	if err := os.MkdirAll(child.dir, 0700); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(d.ctx)
	child.ctx, child.owner = ctx, owner
	a.owner = &membership{portal: child, base: "http://" + listener.Addr().String()}
	if owner != nil && !owner.Stopped {
		child.startOwner()
	}
	var monitors sync.WaitGroup
	monitors.Go(child.maintainPublicListing)
	monitors.Go(child.retryOwnerTunnel)
	monitors.Go(child.renewOwner)
	handler := child.routes(nil, nil)
	a.done.Go(func() {
		if err := serveBoundHTTP(ctx, listener, "additional owner portal", "/create", handler, nil); err != nil {
			log.Printf("additional owner portal: %v", err)
		}
		cancel()
		monitors.Wait()
		child.mu.Lock()
		done := child.done
		child.mu.Unlock()
		if done != nil {
			<-done
		}
	})
	return nil
}
