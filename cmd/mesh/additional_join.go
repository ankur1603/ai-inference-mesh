package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

// Each additional enrollment has its own credentials, worker and loopback API.
// Never replace the handler serving requests for the primary cluster.
type membershipRow struct {
	Name, URL, Enrollment, Status, Role string
	Online                              bool
}

type membership struct {
	portal     *devicePortal
	base, name string
}

type additionalJoins struct {
	owner    *membership
	mu       sync.Mutex
	profiles map[string]membership
	home     string
	wan      bool
	done     sync.WaitGroup
	closed   bool
}

func (d *devicePortal) restoreMemberships() error {
	root := filepath.Join(d.dir, "memberships")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id := entry.Name()
		if !entry.IsDir() || len(id) != 64 || strings.ToLower(id) != id {
			continue
		}
		if _, err := hex.DecodeString(id); err != nil {
			continue
		}
		job, err := enrollment.ReadJob(filepath.Join(root, id, "joined"))
		if err != nil || job.ClusterID != id {
			log.Printf("cannot read saved membership %s", id)
			continue
		}
		if err := d.startMembership(job); err != nil {
			log.Printf("cannot open saved membership %s: %v", id, err)
		}
	}
	return nil
}

func (a *additionalJoins) wait() {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.done.Wait()
}

func (a *additionalJoins) rows() []membershipRow {
	a.mu.Lock()
	defer a.mu.Unlock()
	var rows []membershipRow
	if a.owner != nil {
		view := a.owner.portal.homeView()
		if view.Network {
			rows = append(rows, membershipRow{Name: view.Cluster, URL: a.owner.base + "/cluster", Role: "Owner", Status: view.State, Online: view.Status})
		}
	}
	for _, m := range a.profiles {
		view := m.portal.homeView()
		row := membershipRow{Name: m.name, Role: "Joined", Enrollment: m.base + "/enroll", Online: view.Status, Status: view.State}
		row.URL = row.Enrollment
		if row.Online {
			row.URL = m.base + "/cluster"
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b membershipRow) int { return strings.Compare(a.Name, b.Name) })
	return rows
}

func (d *devicePortal) addMembership(raw []byte, id string, request enrollment.Request, preference string) error {
	invite, desc, err := cluster.ParseInvite(raw, id, time.Now())
	if err != nil {
		return err
	}
	id = desc.Body.ID
	a := &d.additional
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || d.ctx == nil || d.ctx.Err() != nil {
		return errors.New("the portal is stopping")
	}
	duplicate := errors.New("This cluster is already saved. Open it from Clusters to view its enrollment.")
	if _, ok := a.profiles[id]; ok {
		return duplicate
	}
	if current := d.primaryID(); current == "" {
		return errors.New("Open Clusters to start the first enrollment.")
	} else if current == id {
		return duplicate
	}
	if invite.Body.WireGuard {
		endpoint, _ := url.Parse(invite.Body.Endpoint)
		if d.tunnelAddressInUse(endpoint.Hostname()) {
			return errors.New("This invite uses the same WireGuard owner address as a saved cluster. Ask the owner for a different tunnel address.")
		}
	}
	dir := filepath.Join(d.dir, "memberships", id)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	// Exclusive creation also protects saved profiles that failed to start.
	if err := os.Mkdir(dir, 0700); err != nil {
		if os.IsExist(err) {
			return duplicate
		}
		return err
	}
	job, err := enrollment.NewJobWithRuntime(filepath.Join(dir, "joined"), raw, id, request, preference)
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if err := d.startMembership(job); err != nil {
		// No handler has started. Only remove this newly created profile.
		_ = os.RemoveAll(dir)
		return err
	}
	return nil
}

func (d *devicePortal) primaryID() string {
	if desc, err := cluster.ReadDescriptor(d.author()); err == nil {
		return desc.Body.ID
	}
	if job, err := enrollment.ReadJob(d.joinState()); err == nil {
		return job.ClusterID
	}
	if desc, err := cluster.ReadDescriptor(d.joinState()); err == nil {
		return desc.Body.ID
	}
	return ""
}

func (d *devicePortal) tunnelAddressInUse(ip string) bool {
	d.mu.Lock()
	conflict := d.owner != nil && d.owner.WireGuard && d.owner.IP == ip
	d.mu.Unlock()
	if conflict {
		return true
	}
	matches := func(p *devicePortal) bool {
		job, err := enrollment.ReadJob(p.joinState())
		if err != nil || !job.Invite.Body.WireGuard {
			return false
		}
		endpoint, err := url.Parse(job.Invite.Body.Endpoint)
		return err == nil && (endpoint.Hostname() == ip || job.Status.IP == ip)
	}
	if matches(d) {
		return true
	}
	for _, m := range d.additional.profiles {
		if matches(m.portal) {
			return true
		}
	}
	return false
}

// Called before the parent begins serving or under additional.mu.
func (d *devicePortal) startMembership(job *enrollment.Job) error {
	a := &d.additional
	child := &devicePortal{ctx: d.ctx, dir: filepath.Join(d.dir, "memberships", job.ClusterID), token: rand.Text(), admin: d.admin,
		stageRuntime: d.stageRuntime, runtimeOptions: d.runtimeOptions, joinOnly: true, parentHome: a.home, nodeLogs: d.nodeLogs}
	tunnel, err := wgservice.Open(d.ownerCompanion)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(d.ctx)
	join, closeJoin, err := openJoin(ctx, joinOptions{dir: child.joinState(), clusterID: job.ClusterID, connected: child.pages.attach, wan: a.wan,
		stageRuntime: child.stageRuntime, runtimeOptions: child.runtimeOptions, tunnel: tunnel})
	if err != nil {
		cancel()
		listener.Close()
		return err
	}
	if a.profiles == nil {
		a.profiles = make(map[string]membership)
	}
	a.profiles[job.ClusterID] = membership{portal: child, name: job.Name, base: "http://" + listener.Addr().String()}
	handler := child.routes(join, nil)
	a.done.Add(1)
	go func() {
		defer a.done.Done()
		defer closeJoin()
		defer cancel()
		if err := serveBoundHTTP(ctx, listener, "joined cluster", "/enroll", handler, nil); err != nil {
			log.Printf("joined cluster portal: %v", err)
		}
	}()
	return nil
}
