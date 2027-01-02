package main

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/localapi"
)

func (d *devicePortal) routes(join, manualJoin http.Handler) http.Handler {
	mux := http.NewServeMux()
	d.publicDiscoveryRoutes(mux)
	d.publicJoinRoutes(mux, join)
	mux.HandleFunc("GET /terms", catalogui.ServeTerms)
	mux.Handle("/", &d.pages)
	mux.HandleFunc("GET /catalog/status", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		lan := d.owner != nil && !d.owner.WireGuard
		members := d.members != nil
		d.mu.Unlock()
		if members {
			r = r.WithContext(catalogui.WithMembership(r.Context()))
		}
		if lan {
			r = r.WithContext(catalogui.WithLANOwner(r.Context()))
		}
		d.pages.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /{$}", d.serveClusterList)
	mux.HandleFunc("GET /cluster", d.serveClusterDetails)
	primary := d.onlyWhenJoining(join)
	var enroll http.Handler = primary
	if !d.joinOnly {
		form := catalogui.NewJoinForm(d.runtimeOptions, d.addMembership)
		mux.Handle("/join-worker", d.admin.protect(form))
		enroll = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id := r.URL.Query().Get("cluster_id"); r.Method == http.MethodGet && id != "" {
				if current := d.primaryID(); current != "" && current != id {
					form.ServeHTTP(w, r)
					return
				}
			}
			primary.ServeHTTP(w, r)
		})
	}
	mux.Handle("/enroll", d.admin.protect(enroll))
	mux.Handle("POST /cluster/start", d.admin.protect(http.HandlerFunc(d.changeOwnerState)))
	mux.Handle("POST /cluster/stop", d.admin.protect(http.HandlerFunc(d.changeOwnerState)))
	if d.approvals != nil && !d.joinOnly {
		mux.Handle("GET /approvals", d.admin.protect(http.HandlerFunc(d.serveApprovals)))
		mux.Handle("POST /approvals", d.admin.protect(http.HandlerFunc(d.serveApprovals)))
		mux.Handle("GET /approvals/count", d.admin.protect(http.HandlerFunc(d.serveApprovalCount)))
	}
	mux.Handle("GET /model-cache", d.admin.protect(http.HandlerFunc(d.modelCache)))
	mux.Handle("POST /model-cache", d.admin.protect(http.HandlerFunc(d.modelCache)))
	mux.Handle("POST /worker/serving", d.admin.protect(http.HandlerFunc(d.changeServing)))
	if d.managed != nil {
		controls := d.admin.protect(d.managed.proxy)
		for _, route := range []string{
			"GET /new", "GET /models", "GET /models/add", "GET /models/add/hugging-face",
			"GET /delete-cluster", "GET /assets/app.css", "GET /assets/theme.js", "POST /save", "POST /resume",
			"POST /prepare", "POST /import-bundle", "POST /local-model", "POST /stop", "POST /delete-cluster",
		} {
			mux.Handle(route, controls)
		}
		mux.HandleFunc("GET /new-cluster", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/new", http.StatusSeeOther)
		})
	}
	if !d.joinOnly {
		mux.Handle("POST /cluster/connectivity", d.admin.protect(http.HandlerFunc(d.changeConnectivity)))
		mux.Handle("GET /create-another", d.admin.protect(http.HandlerFunc(d.serveNewOwner)))
		mux.Handle("GET /create", d.admin.protect(http.HandlerFunc(d.createPage)))
		mux.Handle("POST /create", d.admin.protect(http.HandlerFunc(d.create)))
		mux.HandleFunc("GET /create/network.js", catalogui.ServeCreateScript)
		mux.Handle("GET /create/wireguard-directory", d.admin.protect(http.HandlerFunc(d.downloadOwnerDirectory)))
	}
	mux.Handle("/join", d.admin.protect(d.onlyWhenJoining(manualJoin)))
	mux.Handle("/members", d.admin.protect(http.HandlerFunc(d.serveMembers)))
	mux.Handle("/members/", d.admin.protect(http.HandlerFunc(d.serveMembers)))
	mux.Handle("GET /debug/logs", d.admin.protect(http.HandlerFunc(d.serveNodeLogs)))
	mux.Handle("GET /debug/nodes/{peer}/logs", d.admin.protect(http.HandlerFunc(d.servePeerLogs)))
	mux.Handle("GET /debug/stage-history", d.admin.protect(http.HandlerFunc(d.serveStageHistory)))
	return localapi.LoopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		ownerOnline := d.members != nil && !d.starting && !d.stopping
		d.mu.Unlock()
		_, connected := d.pages.connection()
		ctx := catalogui.WithPortalNavigation(r.Context(), ownerOnline || connected, ownerOnline)
		ctx = catalogui.WithDeviceSettings(ctx)
		if d.approvals != nil && !d.joinOnly {
			ctx = catalogui.WithApprovals(ctx, d.approvals.count())
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func (d *devicePortal) serveClusterList(w http.ResponseWriter, r *http.Request) {
	view := d.clusterView(r.Host)
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Meshes")
	view.Token = d.token
	if d.shared {
		view.Connection = "Shared WireGuard"
	} else if view.WireGuardIP != "" {
		view.Connection = "Separate WireGuard"
	}
	if !d.joinOnly {
		for _, m := range d.savedMeshes() {
			if m.dir != d.dir {
				view.Memberships = append(view.Memberships, m)
			}
		}
		if view.State != "" && view.Error == "" {
			view.ShowLauncher = view.CreateURL == "/new"
			view.CreateURL = "/create-another"
		}
	}
	if !d.joinOnly && (view.Network || view.Join && view.State != "") {
		view.JoinURL = "/join-worker"
	}
	if view.Status && r.URL.Query().Get("dashboard") == "1" {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/catalog/status", http.StatusSeeOther)
		return
	}
	view.Discover = true
	if d.managedUnavailable {
		view.ManagedError = "Mesh could not load saved meshes. Check the Mesh portal log."
	}
	if d.managed != nil {
		list, err := d.managed.list(r.Context())
		if err != nil {
			view.ManagedError = "Saved meshes are temporarily unavailable."
		} else {
			view.Managed = list
			for _, row := range list.Rows {
				view.Transitioning = view.Transitioning || row.Busy
			}
		}
	}
	renderMeshHome(w, view)
}

func (d *devicePortal) serveClusterDetails(w http.ResponseWriter, r *http.Request) {
	navigation := catalogui.PortalNavigation(r.Context(), "Mesh details")
	query := r.URL.Query()
	if query.Has("state") {
		if d.managed == nil {
			renderMeshHomeStatus(w, http.StatusServiceUnavailable, meshHomeView{Navigation: navigation, Details: true, Error: "Saved mesh details are temporarily unavailable."})
			return
		}
		d.admin.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.serveManagedDetails(w, r, query.Get("state"))
		})).ServeHTTP(w, r)
		return
	}
	view := d.clusterView(r.Host)
	if view.State == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view.Details = true
	view.Navigation = navigation
	_, _, view.PublicListing = d.publicListingView()
	renderMeshHome(w, view)
}

func (d *devicePortal) clusterView(host string) meshHomeView {
	view := d.homeView()
	if view.Status {
		view.Tools = d.pages.access(host)
		view.Tools.Logs = "/debug/logs"
		if control := d.pages.servingControl(); control != nil {
			serving := control.snapshot()
			view.Serving = &serving
			view.Token = d.token
		}
	}
	return view
}

func (d *devicePortal) changeServing(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid serving form", http.StatusForbidden)
		return
	}
	action := r.PostForm.Get("serving")
	if action != "pause" && action != "resume" {
		http.Error(w, "Choose pause or resume", http.StatusBadRequest)
		return
	}
	paused := action == "pause"
	if id := r.PostForm.Get("peer"); id != "" {
		d.mu.Lock()
		change := d.controlPeerServing
		d.mu.Unlock()
		if change == nil {
			http.NotFound(w, r)
			return
		}
		if err := change(r.Context(), id, paused); err != nil {
			http.Error(w, "Could not change worker serving state: "+err.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, "/members", http.StatusSeeOther)
		return
	}
	control := d.pages.servingControl()
	if control == nil {
		http.NotFound(w, r)
		return
	}
	if err := control.pause(paused); err != nil {
		http.Error(w, "Could not save the serving state", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/cluster", http.StatusSeeOther)
}

func (d *devicePortal) serveManagedDetails(w http.ResponseWriter, r *http.Request, state string) {
	navigation := catalogui.PortalNavigation(r.Context(), "Mesh details")
	details, err := d.managed.details(r.Context(), state)
	if errors.Is(err, errManagedClusterNotFound) {
		renderMeshHomeStatus(w, http.StatusNotFound, meshHomeView{Navigation: navigation, Details: true, Error: err.Error()})
		return
	}
	if err != nil {
		renderMeshHomeStatus(w, http.StatusServiceUnavailable, meshHomeView{Navigation: navigation, Details: true, Error: "Saved mesh details are temporarily unavailable."})
		return
	}
	view := meshHomeView{
		Navigation: navigation,
		Cluster:    details.Name, State: details.Status, Detail: details.Description, Role: details.Role,
		Details: true, Status: details.Online, Tools: details.Tools, Saved: &details,
		Transitioning: details.Busy || (details.Workers != nil && details.Workers.Pending),
	}
	renderMeshHome(w, view)
}

func (d *devicePortal) homeView() meshHomeView {
	d.mu.Lock()
	owner, ready, starting, stopping, waitingForTunnel, startupError := d.owner, d.members != nil, d.starting, d.stopping, d.waitingForTunnel, d.startError
	d.mu.Unlock()
	var createAnother string
	if d.managed != nil {
		createAnother = "/new"
	}
	if owner != nil {
		online := ready && !starting && !stopping
		view := meshHomeView{Cluster: owner.Name, Role: "Owner", State: "Stopped", Network: true,
			CreateURL: createAnother, JoinURL: "/join-worker", Members: online, Editor: online, Status: online, Error: startupError,
			Transitioning: starting || stopping || waitingForTunnel, Token: d.token}
		if owner.WireGuard {
			view.WireGuardIP = owner.IP
		}
		switch {
		case stopping:
			view.State = "Stopping"
		case starting:
			view.State = "Starting"
		case waitingForTunnel:
			view.State, view.Action = "Waiting for WireGuard", "stop"
		case online:
			view.State, view.Action = "Running", "stop"
		default:
			view.Action = "start"
			if startupError != "" {
				view.State = "Startup failed"
			}
		}
		return view
	}
	if name, connected := d.pages.connection(); connected {
		view := meshHomeView{Cluster: name, Role: "Joined", State: "Connected", Join: true, Status: true, CreateURL: createAnother}
		if job, err := enrollment.ReadJob(d.joinState()); err == nil && job.Invite.Body.WireGuard {
			view.WireGuardIP = job.Status.IP
		}
		return view
	}
	if joined, err := d.hasJoin(); err != nil {
		return meshHomeView{Error: "Could not read this device’s mesh profile."}
	} else if joined {
		view := meshHomeView{Join: true, Role: "Joined", State: "Connecting", CreateURL: createAnother,
			EnrollmentDetail: "Open enrollment to see what this device is waiting for."}
		if job, err := enrollment.ReadJob(d.joinState()); err == nil {
			view.Cluster = job.Name
			view.State, view.EnrollmentDetail = savedEnrollmentState(job, time.Now())
		}
		return view
	}
	if !d.joinOnly {
		createAnother = "/create"
	}
	return meshHomeView{CreateURL: createAnother, Join: true}
}

func savedEnrollmentState(job *enrollment.Job, now time.Time) (string, string) {
	switch {
	case job.Status.State == enrollment.Rejected:
		return "Join declined", "Check enrollment for the owner’s decision."
	case job.MembershipExpired(now):
		if job.WireGuardRecoveryAvailable() && job.Status.GrantExpires > 0 {
			return "Credentials expired", "Keep Mesh open. This device can recover through its gateway when the owner is online."
		}
		return "Credentials expired", "Open enrollment to apply an updated invite from the owner."
	case job.Status.State == enrollment.Approved:
		return "Reconnecting", "Your membership is approved. Open enrollment to check the connection to the owner."
	case !now.Before(job.Invite.Body.Expires):
		return "Invite expired", "Ask the owner for a fresh invite and open enrollment to apply it."
	case job.Status.State == enrollment.Pending:
		return "Awaiting approval", "Keep Mesh open while the owner reviews your request."
	default:
		return "Connecting", "Open enrollment to check the connection to the owner."
	}
}

func (d *devicePortal) changeOwnerState(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid mesh form", http.StatusForbidden)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner == nil {
		http.NotFound(w, r)
		return
	}
	start := r.URL.Path == "/cluster/start"
	if d.starting || d.stopping || start == (d.members != nil || d.waitingForTunnel) {
		http.Error(w, "The mesh state changed. Refresh the page.", http.StatusConflict)
		return
	}
	settings := *d.owner
	settings.Stopped = !start
	if err := writeOwnerSettings(d.author(), settings); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	d.owner = &settings
	if start {
		d.startOwner()
	} else if d.waitingForTunnel {
		d.waitingForTunnel = false
	} else {
		d.stopping = true
		d.stopOwner()
	}
	target := "/"
	if r.PostForm.Get("details") == "1" {
		target = "/cluster"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (d *devicePortal) onlyWhenJoining(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.owner != nil || next == nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (d *devicePortal) serveMembers(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	members, owner := d.members, d.owner != nil
	d.mu.Unlock()
	if members != nil {
		members.ServeHTTP(w, r)
	} else if owner {
		http.Redirect(w, r, "/create", http.StatusSeeOther)
	} else {
		http.NotFound(w, r)
	}
}

// Only change inactive profiles. Consent is local and cannot grant a route.
func (d *devicePortal) changeConnectivity(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil || d.token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Reload Meshes before updating connectivity", 403)
		return
	}
	mode := r.PostForm.Get("mode")
	if mode != "isolated" && (mode != "shared" || r.PostForm.Get("consent") != "yes") {
		http.Error(w, "Choose a connection mode", 400)
		return
	}
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	for _, row := range d.savedMeshes() {
		if row.dir == d.dir || row.Key != r.PostForm.Get("mesh") || row.ID != r.PostForm.Get("id") {
			continue
		}
		if mode == "shared" && !row.CanShare {
			break
		}
		if err := d.sharedService.consent(r.Context(), row.dir, row.ID, mode == "shared"); err != nil {
			http.Error(w, "Could not verify the connection. Your settings have not changed.", 409)
			return
		}
		http.Redirect(w, r, "/", 303)
		return
	}
	http.Error(w, "Choose an eligible inactive mesh", 409)
}
