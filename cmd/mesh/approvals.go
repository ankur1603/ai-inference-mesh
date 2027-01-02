package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
)

type approvalInbox struct {
	mu     sync.RWMutex
	groups []approvalGroup
}

type approvalRef struct {
	Profile, Kind, ID string
	Public, Wire      string
}

type approvalRow struct {
	Name, Detail, Key, Value, Label string
	Expires                         time.Time
}

func (r approvalRow) Deadline() string {
	if r.Expires.IsZero() {
		return ""
	}
	return r.Expires.Local().Format("2 Jan 15:04 MST")
}

type approvalGroup struct {
	Mesh   string
	Rows   []approvalRow
	Notice string
}

func (in *approvalInbox) count() int {
	in.mu.RLock()
	defer in.mu.RUnlock()
	return approvalCount(in.groups)
}

func approvalCount(groups []approvalGroup) int {
	count := 0
	for _, group := range groups {
		count += len(group.Rows)
	}
	return count
}

func approvalValue(ref approvalRef) string {
	data, _ := json.Marshal(ref)
	return base64.RawURLEncoding.EncodeToString(data)
}

func (d *devicePortal) withApprovalIssuer(ctx context.Context, row membershipRow, use func(*enrollment.Issuer, bool) error) error {
	if d.dir == row.dir {
		d.approvalOps.Lock()
		defer d.approvalOps.Unlock()
		d.mu.Lock()
		active := d.approvalIssuer
		transitioning := d.starting || d.stopping
		d.mu.Unlock()
		if active != nil {
			return use(active, true)
		}
		if transitioning {
			return errors.New("Enrollment is restarting. Try again shortly.")
		}
	}
	inactive := &devicePortal{dir: row.dir}
	settings, err := readOwnerSettings(inactive.author())
	if err != nil {
		return err
	}
	if net.ParseIP(settings.IP) == nil {
		return errors.New("Saved owner address is unavailable")
	}
	port := settings.EnrollmentPort
	if port == 0 {
		port = d.enrollPort
	}
	if port == 0 {
		port = 8094
	}
	managed := ""
	if settings.ManagedTunnel {
		managed = inactive.managedDir()
	}
	var seeds []string
	if raw, readErr := os.ReadFile(filepath.Join(inactive.author(), "enrollment", "cluster.mesh-invite")); readErr == nil {
		if invite, _, parseErr := cluster.ParseInvite(raw, row.ID, time.Now()); parseErr == nil {
			seeds = invite.Body.Seeds
		}
	}
	issuer, _, _, _, release, err := openIssuerState(ctx, enrollmentConfig{
		seeds: seeds, publicDirectory: func() (string, error) { return d.invitePublicDirectory(inactive.author()) },
		author: inactive.author(), managedDir: managed,
		endpoint: "https://" + net.JoinHostPort(settings.IP, strconv.Itoa(port)),
		mode:     settings.Mode, wireGuard: settings.WireGuard,
		directory: inactive.ownerDirectory, grantDays: inactive.ownerGrantDays,
	})
	if err != nil {
		return err
	}
	defer release()
	return use(issuer, false)
}

func (d *devicePortal) ownerApprovalProfiles() []membershipRow {
	rows := d.savedMeshes()
	return slices.DeleteFunc(rows, func(row membershipRow) bool {
		if row.Role != "Owner" {
			return true
		}
		_, err := readOwnerSettings(filepath.Join(row.dir, "owner"))
		return err != nil
	})
}

func (d *devicePortal) publicApprovalRequests(ctx context.Context, row membershipRow) ([]meshregistry.JoinRecord, *meshregistry.Client, error) {
	author := filepath.Join(row.dir, "owner")
	s, err := cluster.ReadPublicListingSettings(author)
	if err != nil || !s.Enabled || !s.DirectoryJoin {
		return nil, nil, nil
	}
	owner, err := readOwnerSettings(author)
	if err != nil {
		return nil, nil, err
	}
	directory := d.ownerPublicDirectory(owner)
	if directory == nil {
		return nil, nil, nil
	}
	cmd, err := cluster.SignPublicJoinCommand(author, "list", "", cluster.PublicJoinReply{}, false, time.Now())
	if err != nil {
		return nil, nil, err
	}
	requests, err := directory.OwnerJoins(ctx, cmd)
	return requests, directory, err
}

func (d *devicePortal) collectApprovals(ctx context.Context, renew bool) []approvalGroup {
	var groups []approvalGroup
	for _, row := range d.ownerApprovalProfiles() {
		if ctx.Err() != nil {
			break
		}
		group := approvalGroup{Mesh: row.Name}
		check, cancel := context.WithTimeout(ctx, 12*time.Second)
		err := d.withApprovalIssuer(check, row, func(issuer *enrollment.Issuer, active bool) error {
			if renew && !active {
				if err := issuer.PollGatewayRenewals(check); err != nil {
					group.Notice = "The renewal gateway could not be checked."
				}
			}
			for _, entry := range issuer.Entries() {
				if entry.Status.State != enrollment.Pending || entry.RequestExpired(time.Now()) {
					continue
				}
				kind, detail := "member", "Device enrollment"
				if entry.RequesterTicket != "" {
					detail = "Requester enrollment"
				}
				group.Rows = append(group.Rows, approvalRow{Name: entry.Request.Name, Detail: detail, Expires: entry.ApprovalDeadline(),
					Value: approvalValue(approvalRef{Profile: row.Key, Kind: kind, ID: entry.ID}), Label: "Approve"})
			}
			tunnels := issuer.Tunnels(check, true)
			for _, tunnel := range tunnels.Rows {
				if !tunnel.Pending && !tunnel.Retry {
					continue
				}
				label := "Approve Mesh and WireGuard"
				if tunnel.Retry {
					label = "Finish grant delivery"
				}
				detail := "WireGuard enrollment · " + tunnel.Address
				if !active {
					detail += " · Owner tunnel stays stopped"
				}
				group.Rows = append(group.Rows, approvalRow{Name: tunnel.Label, Detail: detail, Key: tunnel.Key, Expires: tunnel.Expires,
					Value: approvalValue(approvalRef{Profile: row.Key, Kind: "tunnel", ID: tunnel.ID, Public: tunnel.Key, Wire: tunnel.WireKey}), Label: label})
			}
			return nil
		})
		if err != nil {
			group.Notice = "Could not check enrollment for this mesh. Refresh to retry."
		}
		public, _, publicErr := d.publicApprovalRequests(check, row)
		if publicErr != nil {
			group.Notice = "Could not check public join requests. Refresh to retry."
		}
		for _, item := range public {
			if item.Reply.Decision != "" || item.Request.Verify(time.Now()) != nil {
				continue
			}
			group.Rows = append(group.Rows, approvalRow{Name: item.Request.Name, Detail: "Public directory request", Expires: item.Request.ExpiresAt,
				Value: approvalValue(approvalRef{Profile: row.Key, Kind: "public", ID: item.Request.ID}), Label: "Approve"})
		}
		cancel()
		if len(group.Rows) != 0 || group.Notice != "" {
			groups = append(groups, group)
		}
	}
	return groups
}

func (s *meshSwitcher) watchApprovals(ctx context.Context, inbox *approvalInbox) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	var lastRenew time.Time
	for ctx.Err() == nil {
		if s.mu.TryRLock() {
			if d := s.current; d != nil {
				renew := time.Since(lastRenew) >= enrollment.GatewayRenewalInterval
				scan, cancel := context.WithTimeout(ctx, 15*time.Second)
				groups := d.collectApprovals(scan, renew)
				cancel()
				inbox.mu.Lock()
				inbox.groups = groups
				inbox.mu.Unlock()
				if renew {
					lastRenew = time.Now()
				}
			}
			s.mu.RUnlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *devicePortal) decideApproval(ctx context.Context, ref approvalRef, approve bool) error {
	rows := d.ownerApprovalProfiles()
	idx := slices.IndexFunc(rows, func(row membershipRow) bool { return row.Key == ref.Profile })
	if idx < 0 {
		return errors.New("saved owner profile is unavailable")
	}
	row := rows[idx]
	if ref.Kind == "public" {
		return d.decidePublicApproval(ctx, row, ref.ID, approve)
	}
	return d.withApprovalIssuer(ctx, row, func(issuer *enrollment.Issuer, active bool) error {
		switch ref.Kind {
		case "member":
			return issuer.Decide(ref.ID, approve)
		case "tunnel":
			if approve && !active {
				return issuer.DecideSavedTunnel(ctx, ref.ID, ref.Public, ref.Wire)
			}
			return issuer.DecideTunnel(ctx, ref.ID, ref.Public, ref.Wire, approve)
		default:
			return errors.New("unknown approval type")
		}
	})
}

func (d *devicePortal) decidePublicApproval(ctx context.Context, row membershipRow, id string, approve bool) error {
	requests, directory, err := d.publicApprovalRequests(ctx, row)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(requests, func(r meshregistry.JoinRecord) bool { return r.Request.ID == id && r.Reply.Decision == "" })
	if idx < 0 {
		return errors.New("public join request is no longer pending")
	}
	author := filepath.Join(row.dir, "owner")
	reply := cluster.PublicJoinReply{Decision: "declined"}
	if approve {
		settings, err := cluster.ReadPublicListingSettings(author)
		if err != nil || !settings.Enabled || !settings.DirectoryJoin {
			return errors.New("public joining is disabled")
		}
		err = d.withApprovalIssuer(ctx, row, func(issuer *enrollment.Issuer, _ bool) error {
			var issueErr error
			reply, issueErr = issuer.ApprovePublicJoin(requests[idx].Request, settings.PublicJoinPool, settings.PublicJoinLimit, settings.MinimumWorker)
			return issueErr
		})
		if err != nil {
			return err
		}
	}
	cmd, err := cluster.SignPublicJoinCommand(author, "decide", id, reply, false, time.Now())
	if err != nil {
		return err
	}
	return directory.OwnerJoinDecision(ctx, cmd)
}

func (d *devicePortal) serveApprovalCount(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Count int `json:"count"`
	}{d.approvals.count()})
}

type approvalsPage struct {
	Navigation catalogui.Navigation
	Token      string
	Groups     []approvalGroup
	Errors     []string
	Notice     string
	Count      int
}

func (d *devicePortal) serveApprovals(w http.ResponseWriter, r *http.Request) {
	view := approvalsPage{Token: d.token}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
		if r.ParseForm() != nil || d.token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
			http.Error(w, "Reload Approvals before submitting a decision", http.StatusForbidden)
			return
		}
		values, approve := r.PostForm["approve_all"], true
		if key := r.PostForm.Get("approve"); key != "" {
			values = []string{key}
		}
		if key := r.PostForm.Get("decline"); key != "" {
			values, approve = []string{key}, false
		}
		if r.PostForm.Get("approve") == "" && r.PostForm.Get("decline") == "" && r.PostForm.Get("batch") != "approve" {
			http.Error(w, "Choose an approval action", http.StatusBadRequest)
			return
		}
		completed := 0
		seen := make(map[string]bool)
		for _, value := range values {
			if seen[value] {
				continue
			}
			seen[value] = true
			var ref approvalRef
			raw, err := base64.RawURLEncoding.DecodeString(value)
			if err != nil || json.Unmarshal(raw, &ref) != nil {
				view.Errors = append(view.Errors, "A request could not be read. Refresh the inbox.")
				continue
			}
			if err := d.decideApproval(r.Context(), ref, approve); err != nil {
				view.Errors = append(view.Errors, err.Error())
			} else {
				completed++
			}
		}
		if completed != 0 {
			verb := "Approved"
			if !approve {
				verb = "Declined"
			}
			view.Notice = fmt.Sprintf("%s %d request(s).", verb, completed)
		}
	}
	view.Groups = d.collectApprovals(r.Context(), false)
	view.Count = approvalCount(view.Groups)
	d.approvals.mu.Lock()
	d.approvals.groups = view.Groups
	d.approvals.mu.Unlock()
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Approvals")
	view.Navigation.ApprovalCount = view.Count
	catalogui.RenderDevicePage(w, http.StatusOK, approvalsTemplate, view)
}

//go:embed approvals.html
var approvalsHTML string

var approvalsTemplate = template.Must(catalogui.ParseDevicePage(template.New("approvals"), approvalsHTML))
