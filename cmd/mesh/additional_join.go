package main

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
)

type membershipRow struct {
	Connection, Approval string
	Shared, CanShare     bool
	Key, Name, Role, ID  string
	dir                  string
}

func (d *devicePortal) root() string {
	if d.profileRoot != "" {
		return d.profileRoot
	}
	return d.dir
}

// Resolve selectors only against locally enumerated profiles. Never interpret
// input from the browser or the selection file as a filesystem path.
func (d *devicePortal) savedMeshes() []membershipRow {
	root := d.root()
	rows := []membershipRow{}
	add := func(key, dir string) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return
		}
		p := &devicePortal{dir: dir}
		row := membershipRow{Key: key, dir: dir, Role: "Joined"}
		if desc, err := cluster.ReadDescriptor(p.author()); err == nil {
			row.Name, row.ID, row.Role = desc.Body.Name, desc.Body.ID, "Owner"
		} else if job, err := enrollment.ReadJob(p.joinState()); err == nil {
			row.Name, row.ID = job.Name, job.ClusterID
		} else if desc, err := cluster.ReadDescriptor(p.joinState()); err == nil {
			row.Name, row.ID = desc.Body.Name, desc.Body.ID
		} else {
			return
		}
		if strings.HasPrefix(key, "memberships/") && key != "memberships/"+row.ID {
			return
		}
		row.Connection = "Separate connection"
		if id, err := sharedSelection(dir); err != nil {
			row.Connection = "Connection needs review"
		} else if id != "" {
			row.Connection = "Shared WireGuard"
			row.Shared = true
		}
		if job, err := enrollment.ReadJob(p.joinState()); err == nil {
			switch job.Status.State {
			case enrollment.Approved:
				row.Approval = "Approved"
			case enrollment.Rejected:
				row.Approval = "Rejected"
			default:
				if !time.Now().Before(job.Invite.Body.Expires) {
					row.Approval = "Invite expired"
				} else if job.Submitted {
					row.Approval = "Awaiting approval"
				} else {
					row.Approval = "Invite saved"
				}
			}
			if job.Status.GrantExpires != 0 {
				expiry := time.Unix(job.Status.GrantExpires, 0)
				if time.Now().Before(expiry) {
					row.Approval += " · Grant expires " + expiry.UTC().Format("02 Jan 15:04 UTC")
				} else {
					row.Approval += " · Grant expired"
				}
			}
			row.CanShare = job.Invite.Body.WireGuard && job.Status.State == enrollment.Approved && d.sharedService != nil
		}
		rows = append(rows, row)
	}
	add("primary", root)
	add("hosted", filepath.Join(root, "hosted"))
	for _, kind := range []string{"memberships", "owned"} {
		base := filepath.Join(root, kind)
		if info, err := os.Lstat(base); err != nil || !info.IsDir() {
			continue
		}
		entries, _ := os.ReadDir(base)
		for _, entry := range entries {
			id := entry.Name()
			if !entry.IsDir() || len(id) != 64 || strings.ToLower(id) != id {
				continue
			}
			if _, err := hex.DecodeString(id); err == nil {
				add(kind+"/"+id, filepath.Join(base, id))
			}
		}
	}
	return rows
}

func (d *devicePortal) addMembership(raw []byte, id string, request enrollment.Request, preference string) error {
	_, desc, err := cluster.ParseInvite(raw, id, time.Now())
	if err != nil {
		return err
	}
	id = desc.Body.ID
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	if d.ctx == nil || d.ctx.Err() != nil {
		return errors.New("the portal is stopping")
	}
	duplicate := errors.New("This cluster is already saved. Open it from Clusters to view its enrollment.")
	for _, row := range d.savedMeshes() {
		if row.ID == id {
			return duplicate
		}
	}
	if d.primaryID() == "" {
		return errors.New("Finish setting up this mesh before adding another.")
	}
	dir := filepath.Join(d.root(), "memberships", id)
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
	_, err = enrollment.NewJobWithRuntime(filepath.Join(dir, "joined"), raw, id, request, preference)
	if err != nil {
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
