package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/hostinfo"
	"ai-inference-mesh/internal/meshregistry"
)

//go:embed public_join.html
var publicJoinHTML string

var publicJoinPage = template.Must(catalogui.ParseDevicePage(template.New("public-join"), publicJoinHTML))

type publicInviteImporter interface {
	ImportPublicInvite([]byte, cluster.PublicJoinRequest) error
}

type publicJoinAttempt struct {
	Request cluster.PublicJoinRequest `json:"request"`
	Key     [32]byte                  `json:"private_key"`
}

type publicJoinView struct {
	Navigation                                catalogui.Navigation
	Owner, Waiting, Retry, CanSubmit          bool
	ID, Name, DeviceName, Token, Error, State string
	Required                                  cluster.PublicWorkerRequirements
	Runtimes                                  catalogui.RuntimeOptions
	Requests                                  []meshregistry.JoinRecord
}

func (d *devicePortal) publicJoinRoutes(mux *http.ServeMux, join http.Handler) {
	if importer, ok := join.(publicInviteImporter); ok && d.canJoinPublic {
		serve := d.admin.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.servePublicJoin(w, r, importer)
		}))
		mux.Handle("GET /discover/join", serve)
		mux.Handle("POST /discover/join", serve)
	}
	owner := d.admin.protect(http.HandlerFunc(d.servePublicJoinRequests))
	mux.Handle("GET /cluster/public-joins", owner)
	mux.Handle("POST /cluster/public-joins", owner)
}

func publicJoinDeviceName() string {
	host, _ := os.Hostname()
	name, _, _ := strings.Cut(strings.TrimSpace(host), ".")
	if name != "" && len(name) <= 80 && strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
		return name
	}
	return cluster.LoginName()
}

func (d *devicePortal) publicJoinRuntimes() catalogui.RuntimeOptions {
	var result catalogui.RuntimeOptions
	for _, option := range d.runtimeOptions {
		if option.Reason == "" && (option.Name == "mlx" || option.Name == "llama.cpp") {
			result = append(result, option)
		}
	}
	return result
}

func publicJoinNumbers(values url.Values, result *cluster.PublicWorkerRequirements, keys [3]string) error {
	for n, target := range []*int64{&result.WeightsMiB, &result.DiskMiB, &result.CPUThreads} {
		value := values.Get(keys[n])
		if value == "" {
			continue
		}
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return errors.New("use whole numbers for worker resources")
		}
		*target = number
	}
	return nil
}

func (d *devicePortal) servePublicJoin(w http.ResponseWriter, r *http.Request, importer publicInviteImporter) {
	if d.publicDirectory == nil {
		http.NotFound(w, r)
		return
	}
	d.publicJoinMu.Lock()
	defer d.publicJoinMu.Unlock()

	if joined, err := d.hasJoin(); err != nil || joined {
		http.Redirect(w, r, "/enroll", http.StatusSeeOther)
		return
	}
	id := r.URL.Query().Get("cluster")
	view := publicJoinView{ID: id, DeviceName: publicJoinDeviceName(), Token: d.token, Runtimes: d.publicJoinRuntimes()}
	path := filepath.Join(d.dir, "public-join-attempt.json")
	var attempt publicJoinAttempt
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, &attempt) != nil {
			http.Error(w, "Could not read the saved join request", http.StatusInternalServerError)
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		http.Error(w, "Could not open the saved join request", http.StatusInternalServerError)
		return
	}
	if id == "" {
		id, view.ID = attempt.Request.ClusterID, attempt.Request.ClusterID
	}
	now := time.Now()
	active := attempt.Request.Verify(now) == nil
	var found bool
	if active {
		reply, err := d.publicDirectory.JoinReply(r.Context(), attempt.Request.ClusterID, attempt.Request.ID)
		if err == nil && reply.Decision == "approved" {
			raw, err := attempt.Request.OpenInvite(reply, attempt.Key, now)
			if err == nil {
				err = importer.ImportPublicInvite(raw, attempt.Request)
			}
			if err != nil {
				view.Error = err.Error()
				renderPublicJoin(w, r, http.StatusConflict, view)
				return
			}
			// The authenticated invite is now in the regular enrollment state.
			_ = os.Remove(path)
			http.Redirect(w, r, "/enroll", http.StatusSeeOther)
			return
		}
		if err == nil && reply.Decision == "declined" {
			active = false
			view.State = "The owner declined your previous request."
		} else if err != nil && !errors.Is(err, meshregistry.ErrNotFound) {
			view.Error = "The public directory is temporarily unavailable."
			view.Waiting = true
			renderPublicJoin(w, r, http.StatusBadGateway, view)
			return
		} else {
			found = err == nil
			view.ID = attempt.Request.ClusterID
		}
	}
	if r.Method == http.MethodPost {
		if !d.validatePublicJoinForm(w, r) {
			return
		}
		if active && found {
			http.Redirect(w, r, joinPageURL(view.ID), http.StatusSeeOther)
			return
		}
	}
	if active {
		view.Waiting, view.Retry = found, !found
		if !found && r.Method == http.MethodPost {
			switch r.PostForm.Get("action") {
			case "send":
				d.submitPublicJoin(w, r, view, attempt.Request)
				return
			case "discard":
				if err := os.Remove(path); err != nil {
					http.Error(w, "Could not discard the saved join request", http.StatusInternalServerError)
					return
				}
				http.Redirect(w, r, "/discover", http.StatusSeeOther)
				return
			}
		}
		renderPublicJoin(w, r, http.StatusOK, view)
		return
	}

	listing, err := d.publicDirectory.Get(r.Context(), id)
	if errors.Is(err, meshregistry.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		view.Error = "The public directory is temporarily unavailable."
		renderPublicJoin(w, r, http.StatusBadGateway, view)
		return
	}
	details := listing.Body.Details
	view.Name, view.Required = listing.Body.Name, details.MinimumWorker
	if view.Required.Runtime != "" {
		view.Runtimes = slices.DeleteFunc(view.Runtimes, func(option catalogui.RuntimeOption) bool { return option.Name != view.Required.Runtime })
	}
	enabled, policyErr := d.publicDirectory.JoinEnabled(r.Context(), id)
	view.CanSubmit = policyErr == nil && enabled && details.InviteRequests == "accepting" && len(view.Runtimes) > 0
	switch {
	case details.InviteRequests == "paused":
		view.State = "The owner has paused new member requests."
	case errors.Is(policyErr, meshregistry.ErrNotFound) || (policyErr == nil && !enabled):
		view.State = "This mesh uses invite-based enrollment. Ask the owner for an invite."
	case policyErr != nil:
		view.Error = "The directory could not check this mesh’s join settings. Try again."
	case len(view.Runtimes) == 0:
		view.State = "This device does not have a runtime that meets the mesh’s requirements."
	}
	if !view.CanSubmit || r.Method != http.MethodPost {
		renderPublicJoin(w, r, http.StatusOK, view)
		return
	}
	if name := strings.TrimSpace(r.PostForm.Get("name")); name != "" {
		view.DeviceName = name
	}
	resources := cluster.PublicWorkerRequirements{Runtime: r.PostForm.Get("runtime")}
	if err := publicJoinNumbers(r.PostForm, &resources, [3]string{"weights", "disk", "threads"}); err != nil {
		view.Error = err.Error()
		renderPublicJoin(w, r, http.StatusBadRequest, view)
		return
	}
	if !slices.ContainsFunc(view.Runtimes, func(v catalogui.RuntimeOption) bool { return v.Name == resources.Runtime }) ||
		resources.CPUThreads < 1 || resources.CPUThreads > int64(runtime.NumCPU()) ||
		(hostinfo.PhysicalMemory() > 0 && resources.WeightsMiB > int64(hostinfo.PhysicalMemory()>>20)) ||
		!(cluster.PublicJoinRequest{Resources: resources}).Matches(view.Required) {
		view.Error = "Choose an available runtime and resources that meet the mesh’s minimums."
		renderPublicJoin(w, r, http.StatusBadRequest, view)
		return
	}
	request, key, err := cluster.NewPublicJoinRequest(id, view.DeviceName, resources, now)
	if err != nil {
		view.Error = err.Error()
		renderPublicJoin(w, r, http.StatusBadRequest, view)
		return
	}
	raw, err := json.Marshal(publicJoinAttempt{Request: request, Key: key})
	if err == nil {
		err = cluster.WritePrivate(path, raw)
	}
	if err != nil {
		http.Error(w, "Could not save the join request on this device", http.StatusInternalServerError)
		return
	}
	d.submitPublicJoin(w, r, view, request)
}

func joinPageURL(id string) string {
	return "/discover/join?" + url.Values{"cluster": {id}}.Encode()
}

func (d *devicePortal) submitPublicJoin(w http.ResponseWriter, r *http.Request, view publicJoinView, request cluster.PublicJoinRequest) {
	if err := d.publicDirectory.SubmitJoin(r.Context(), request); err != nil {
		view.CanSubmit, view.Retry = false, true
		view.Error = "The directory did not accept the request. Try again when the mesh is accepting new members."
		renderPublicJoin(w, r, http.StatusConflict, view)
		return
	}
	http.Redirect(w, r, joinPageURL(request.ClusterID), http.StatusSeeOther)
}

func (d *devicePortal) validatePublicJoinForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if r.ParseForm() != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid directory join form", http.StatusForbidden)
		return false
	}
	return true
}

func (d *devicePortal) servePublicJoinRequests(w http.ResponseWriter, r *http.Request) {
	if d.approvals != nil && !d.joinOnly {
		http.Redirect(w, r, "/approvals", http.StatusSeeOther)
		return
	}
	if _, ok := d.publicListingView(); !ok || d.publicDirectory == nil {
		http.NotFound(w, r)
		return
	}
	d.publicListingMu.Lock()
	defer d.publicListingMu.Unlock()
	view := publicJoinView{Owner: true, Token: d.token}
	settings, err := cluster.ReadPublicListingSettings(d.author())
	if err != nil {
		http.Error(w, "Could not read the discovery settings", http.StatusInternalServerError)
		return
	}
	d.mu.Lock()
	issuer := d.publicJoinIssuer
	running := d.owner != nil && d.owner.Mode == "public" && !d.owner.Stopped && !d.stopping
	d.mu.Unlock()
	view.CanSubmit = settings.Enabled && settings.DirectoryJoin && issuer != nil && running
	now := time.Now()
	list, err := cluster.SignPublicJoinCommand(d.author(), "list", "", cluster.PublicJoinReply{}, false, now)
	if err == nil {
		view.Requests, err = d.publicDirectory.OwnerJoins(r.Context(), list)
	}
	if err != nil {
		view.Error = "Could not load the public join requests."
		renderPublicJoin(w, r, http.StatusBadGateway, view)
		return
	}
	if r.Method != http.MethodPost {
		renderPublicJoin(w, r, http.StatusOK, view)
		return
	}
	if !d.validatePublicJoinForm(w, r) {
		return
	}

	id := r.PostForm.Get("request")
	index := slices.IndexFunc(view.Requests, func(row meshregistry.JoinRecord) bool { return row.Request.ID == id })
	if index < 0 {
		http.Error(w, "This public join request is no longer pending", http.StatusConflict)
		return
	}
	reply := cluster.PublicJoinReply{Decision: "declined"}
	switch r.PostForm.Get("action") {
	case "approve":
		if !view.CanSubmit {
			http.Error(w, "Enable directory joining before approving requests", http.StatusConflict)
			return
		}
		reply, err = issuer.ApprovePublicJoin(view.Requests[index].Request, settings.PublicJoinPool, settings.PublicJoinLimit, settings.MinimumWorker)
		if err != nil {
			view.Error = err.Error()
			renderPublicJoin(w, r, http.StatusConflict, view)
			return
		}
	case "decline":
	default:
		http.Error(w, "Choose approve or decline", http.StatusBadRequest)
		return
	}
	decision, err := cluster.SignPublicJoinCommand(d.author(), "decide", id, reply, false, time.Now())
	if err == nil {
		err = d.publicDirectory.OwnerJoinDecision(r.Context(), decision)
	}
	if err != nil {
		view.Error = "The directory did not confirm the decision. Reload the request list to retry."
		renderPublicJoin(w, r, http.StatusBadGateway, view)
		return
	}
	http.Redirect(w, r, "/cluster/public-joins", http.StatusSeeOther)
}

func renderPublicJoin(w http.ResponseWriter, r *http.Request, code int, view publicJoinView) {
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Join cluster")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = publicJoinPage.Execute(w, view)
}
