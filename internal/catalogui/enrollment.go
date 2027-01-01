package catalogui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/hostinfo"
	"ai-inference-mesh/internal/wgservice"
)

//go:embed enrollment.html
var enrollmentHTML string

//go:embed enrollment.js
var enrollmentJS string

//go:embed worker-resources.html
var workerResourcesHTML string

var enrollmentPage = template.Must(ParseDevicePage(template.New("enrollment").Funcs(template.FuncMap{"memorySize": memorySize}), enrollmentHTML+workerResourcesHTML))

func memorySize(mib int64) string {
	if mib < 1024 {
		return fmt.Sprintf("%d MiB", mib)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(mib)/1024), ".0") + " GiB"
}

type enrollmentView struct {
	Additional                                bool
	Navigation                                Navigation
	CanReplace                                bool
	TunnelRunRequested                        bool
	TunnelGrantExpired                        bool
	TunnelExpiry                              string
	TunnelNotice                              string
	PastGrantRecovery                         string
	TunnelHealth                              tunnelHealth
	CanEnableRecovery, CanUpdateProbe         bool
	CanRefreshGrant, CanRestoreRecovery       bool
	Waiting, CanJoin, CanRefresh, WireGuard   bool
	Mode, Token, Error, Name, Cluster, Status string
	NextStep, ActionBy                        string
	Joined                                    bool
	ClusterID                                 string
	Resources                                 resourceView
	Directory                                 cluster.WireGuardDirectory
	Tunnel                                    tunnelSetupView
}

type RuntimeOption struct {
	Name, Label, Reason, Detail string
}
type RuntimeOptions []RuntimeOption

func (options RuntimeOptions) preference(value string) (string, error) {
	if value == "" || value == "auto" {
		return "", nil
	}
	for _, option := range options {
		if option.Name == value && option.Reason == "" {
			return value, nil
		}
	}
	return "", errors.New("Choose Automatic or an available runtime on this device.")
}

type resourceView struct {
	Runtimes RuntimeOptions
	CPU      cpuThreadOptions
	Memory   memoryOptions
	enrollment.WorkerResources
	OptionalCompute, Compute bool
	MemoryPreset, CPUPreset  string
	DiskInput, WeightsInput  string
	CPUInput                 string
}

type cpuThreadOptions struct {
	Available, Light, More int
}

type memoryOptions struct {
	Total, Light, More, Max int64
}

func modelMemoryOptions(totalBytes uint64) memoryOptions {
	total := int64(totalBytes >> 20)
	limit := int64(enrollment.MaxModelWeightsMiB)
	options := memoryOptions{Total: total, Light: min(total/4, limit), More: min(total/2, limit), Max: limit}
	if total > 0 {
		options.Max = min(total, limit)
	}
	return options
}

func (m memoryOptions) weightsMiB(preset, custom string) (int64, error) {
	switch preset {
	case "light":
		if m.Light > 0 {
			return m.Light, nil
		}
	case "more":
		if m.More > 0 {
			return m.More, nil
		}
	case "custom", "":
		if preset == "" && custom == "" {
			return 0, errors.New("Choose a model memory budget to join as a worker.")
		}
		weights, err := strconv.ParseInt(strings.TrimSpace(custom), 10, 64)
		if err != nil || weights < 1 || weights > m.Max {
			return 0, fmt.Errorf("Enter an inference memory budget from 1 to %d MiB.", m.Max)
		}
		return weights, nil
	default:
		return 0, errors.New("Choose a model memory budget to join as a worker.")
	}
	return 0, errors.New("Memory detection is unavailable. Choose a custom model memory budget.")
}

func cpuOptions(available int) cpuThreadOptions {
	return cpuThreadOptions{Available: available, Light: max(1, available/4), More: max(1, available/2)}
}

func (c cpuThreadOptions) threads(preset, custom string) (int, error) {
	switch preset {
	case "light":
		return c.Light, nil
	case "more":
		return c.More, nil
	case "":
		if custom == "" {
			return c.More, nil
		}
		if custom == "0" {
			return 0, nil // Older join forms used zero for automatic selection.
		}
	case "custom":
	default:
		return 0, errors.New("Choose a CPU sharing option.")
	}
	threads, err := strconv.Atoi(custom)
	if err != nil || threads < 1 || threads > c.Available {
		return 0, fmt.Errorf("Enter a CPU thread count from 1 to %d.", c.Available)
	}
	return threads, nil
}

func describeInstalledGrant(view *enrollmentView, waitingForOwner bool) {
	if !waitingForOwner || view.CanJoin || view.CanRefresh || !view.Tunnel.Bootstrap ||
		!view.Tunnel.Running || view.Tunnel.AddressMissing || view.Tunnel.Busy {
		return
	}
	view.Status = "WireGuard grant installed"
	view.ActionBy = "Mesh owner"
	view.NextStep = "Waiting for the mesh owner’s enrollment connection. Keep Mesh open. There’s no need to import the invite again."
	view.Error = ""
	view.Waiting = true
}

func renderEnrollment(w http.ResponseWriter, code int, view enrollmentView) {
	w.Header().Set("Content-Security-Policy", devicePageCSP+" 'self'")
	RenderDevicePage(w, code, enrollmentPage, view)
}

func EnrollmentAdmin(issuer *enrollment.Issuer, desc cluster.Descriptor, mode, clusterPage string, devices MemberDevices, author string) http.Handler {
	mux := http.NewServeMux()
	token := rand.Text()
	viewFor := func(r *http.Request, message, notice string) membersView {
		view := membersView{Cluster: desc.Body.Name, ClusterID: desc.Body.ID, Mode: mode, ClusterPage: clusterPage,
			Navigation: PortalNavigation(r.Context(), "Members"), Token: token, Error: message, Notice: notice,
			JoinURL: "http://127.0.0.1:8086/enroll?" + url.Values{"cluster_id": {desc.Body.ID}}.Encode()}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		view.Tunnels = issuer.Tunnels(ctx, r.Method == http.MethodGet && r.URL.Path == "/members" && r.URL.Query().Get("check") == "wireguard")
		view.ShowRequesterInvites = author != ""
		if view.ShowRequesterInvites && !view.Tunnels.WireGuard {
			view.RequesterInvites = issuer.RequesterInvites()
		}
		view.group(issuer.Entries(), time.Now())
		devicePage, _ := strconv.Atoi(r.URL.Query().Get("device_page"))
		view.checkDevices(ctx, devices, devicePage, strings.TrimSpace(r.URL.Query().Get("device_search")))
		return view
	}
	page := func(w http.ResponseWriter, r *http.Request, code int, message, notice string) {
		w.Header().Set("Content-Security-Policy", devicePageCSP+" 'self'; connect-src 'self'")
		RenderDevicePage(w, code, membersPage, viewFor(r, message, notice))
	}
	if devices.WireGuard {
		mux.HandleFunc("GET /members/network", func(w http.ResponseWriter, r *http.Request) {
			view := viewFor(r, "", "")
			view.Navigation.Page = "Network health"
			var health NetworkHealth
			if devices.NetworkHealth != nil {
				health = devices.NetworkHealth(r.Context())
			}
			w.Header().Set("Content-Security-Policy", devicePageCSP+" 'self'; connect-src 'self'")
			RenderDevicePage(w, http.StatusOK, networkPage, networkView{view, health, time.Now()})
		})
	}
	mux.HandleFunc("GET /members/tunnels", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		view := membersView{Token: token, Tunnels: issuer.Tunnels(ctx, true)}
		var buf bytes.Buffer
		if err := membersPage.ExecuteTemplate(&buf, "tunnel-rows", view); err != nil {
			http.Error(w, "Cannot render tunnel requests", 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
	})
	mux.HandleFunc("GET /members/devices", func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		if err := membersPage.ExecuteTemplate(&body, "member-device-rows", viewFor(r, "", "")); err != nil {
			http.Error(w, "Could not render worker devices", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body.Bytes())
	})
	mux.HandleFunc("GET /members/devices.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(memberDevicesJS))
	})
	mux.HandleFunc("GET /members", func(w http.ResponseWriter, r *http.Request) {
		var notice string
		switch r.URL.Query().Get("decision") {
		case "tunnel-approve":
			notice = "Mesh and WireGuard approved. The device will finish joining after it starts its tunnel."
		case "tunnel-cancel":
			notice = "Invitation canceled."
		case "approve":
			notice = "Device approved. It can now finish joining."
		case "reject":
			notice = "Join request declined."
		}
		page(w, r, http.StatusOK, "", notice)
	})
	mux.HandleFunc("GET /members/invite", func(w http.ResponseWriter, r *http.Request) {
		raw, err := issuer.DownloadInvite()
		if err != nil {
			page(w, r, http.StatusServiceUnavailable, "Could not issue a current invitation.", "")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		filename := "cluster-lan.mesh-invite"
		if issuer.Tunnels(r.Context(), false).WireGuard {
			filename = "cluster-manual-wireguard.mesh-invite"
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("POST /members", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(token)) != 1 {
			http.Error(w, "Invalid approval form", http.StatusForbidden)
			return
		}
		choice := r.PostForm.Get("decision")
		switch choice {
		case "requester-invite":
			if author == "" {
				http.Error(w, "Requester invitations require the mesh owner", http.StatusForbidden)
				return
			}
			data, err := issuer.CreateRequesterInvite(author, desc)
			if err != nil {
				page(w, r, http.StatusConflict, err.Error(), "")
				return
			}
			view := viewFor(r, "", "")
			view.RequesterLink = "meshworker://join#" + desc.Body.ID + "." + base64.RawURLEncoding.EncodeToString(data)
			w.Header().Set("Content-Security-Policy", devicePageCSP+" 'self'; connect-src 'self'")
			RenderDevicePage(w, http.StatusOK, membersPage, view)
			return
		case "revoke-requester-invite":
			if author == "" {
				http.Error(w, "Requester invitations require the mesh owner", http.StatusForbidden)
				return
			}
			if err := issuer.RevokeRequesterInvite(r.PostForm.Get("id")); err != nil {
				page(w, r, http.StatusConflict, err.Error(), "")
				return
			}
			http.Redirect(w, r, "/members#requester-invites", http.StatusSeeOther)
			return
		case "tunnel-invite":
			data, err := issuer.DeviceInvite(r.PostForm.Get("label"), r.PostForm.Get("address"))
			if err != nil {
				page(w, r, 400, err.Error(), "")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="device-wireguard.mesh-invite"`)
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
			return
		case "tunnel-approve", "tunnel-cancel":
			if err := issuer.DecideTunnel(r.Context(), r.PostForm.Get("id"), r.PostForm.Get("public"), r.PostForm.Get("wire"), choice == "tunnel-approve"); err != nil {
				page(w, r, 409, err.Error(), "")
				return
			}
			http.Redirect(w, r, "/members?decision="+choice+"#wireguard-requests", http.StatusSeeOther)
			return
		}
		if choice != "approve" && choice != "reject" {
			http.Error(w, "Invalid decision", http.StatusBadRequest)
			return
		}
		if err := issuer.Decide(r.PostForm.Get("id"), choice == "approve"); err != nil {
			page(w, r, http.StatusConflict, err.Error(), "")
			return
		}
		http.Redirect(w, r, "/members?decision="+choice+"#join-requests", http.StatusSeeOther)
	})
	return mux
}

type EnrolledWorker struct {
	Done   <-chan error
	Update func(previous, next enrollment.Job) bool
}

type LaunchEnrolledWorker func(context.Context, enrollment.Job) (EnrolledWorker, error)

// AdditionalJoin creates a separate membership after form validation. The
// main enrollment handler keeps ownership of its own job and worker.
type AdditionalJoin func(raw []byte, id string, request enrollment.Request, preference string) error

func NewJoinForm(options RuntimeOptions, create AdditionalJoin) http.Handler {
	j := &joining{additional: create, token: rand.Text(), runtimes: options, memory: modelMemoryOptions(hostinfo.PhysicalMemory())}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			j.page(w, r, http.StatusOK, "")
		case http.MethodPost:
			j.submit(w, r)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

type joining struct {
	additional                 AdditionalJoin
	runtimes                   RuntimeOptions
	dir, clusterID, token, err string
	mu                         sync.Mutex
	job                        *enrollment.Job
	launch                     LaunchEnrolledWorker
	worker                     <-chan error
	updateWorker               func(enrollment.Job, enrollment.Job) bool
	stopWorker                 context.CancelFunc
	restart                    bool
	started                    bool
	waitingForTunnel           bool
	waitingForEnrollmentPeer   bool
	memory                     memoryOptions
	tunnel                     *wgservice.Companion
	tunnelContext              context.Context
	tunnelBusy                 bool
	tunnelError                string
	tunnelNotice               string
	bootstrapMessage           string
	bootstrapNext              time.Time
	renewalNext                time.Time
	membershipNext             time.Time
	membershipNotice           string
	health                     tunnelHealth
	healthDone                 chan struct{}
	bootstrapReady             bool
	bootstrapNeedsRetry        bool
	tunnelDone                 chan struct{}
}

func EnrollmentJoin(ctx context.Context, dir, clusterID string, launch LaunchEnrolledWorker, tunnel *wgservice.Companion) (http.Handler, func(), error) {
	return EnrollmentJoinWithRuntimes(ctx, dir, clusterID, launch, tunnel, nil)
}

func EnrollmentJoinWithRuntimes(ctx context.Context, dir, clusterID string, launch LaunchEnrolledWorker, tunnel *wgservice.Companion, options RuntimeOptions) (http.Handler, func(), error) {
	job, err := enrollment.ReadJob(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if job != nil && clusterID != "" && job.ClusterID != clusterID {
		return nil, nil, errors.New("the join state belongs to another mesh")
	}
	ctx, cancel := context.WithCancel(ctx)
	join := &joining{runtimes: options, dir: dir, clusterID: clusterID, token: rand.Text(), job: job, launch: launch,
		memory: modelMemoryOptions(hostinfo.PhysicalMemory()), tunnel: tunnel, tunnelContext: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		join.poll(ctx)
		if join.worker != nil {
			<-join.worker
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /enroll", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("asset") == "status" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_, _ = io.WriteString(w, enrollmentJS)
			return
		}
		if r.URL.Query().Get("download") == "wireguard-directory" {
			join.mu.Lock()
			settings := join.directorySettings()
			join.mu.Unlock()
			DownloadWireGuardDirectory(w, r, settings)
			return
		}
		join.page(w, r, http.StatusOK, "")
	})
	mux.HandleFunc("POST /enroll", join.submit)
	return &enrollmentJoinHandler{ServeMux: mux, join: join}, func() {
		cancel()
		<-done
		join.mu.Lock()
		tunnelDone, healthDone := join.tunnelDone, join.healthDone
		join.mu.Unlock()
		if healthDone != nil {
			<-healthDone
		}
		if tunnelDone != nil {
			<-tunnelDone
		}
	}, nil
}

type enrollmentJoinHandler struct {
	*http.ServeMux
	join *joining
}

func (h *enrollmentJoinHandler) ImportPublicInvite(raw []byte, request cluster.PublicJoinRequest) error {
	j := h.join
	r := request.Resources
	if j.tunnel == nil {
		return errors.New("install the Mesh WireGuard companion before joining")
	}
	if _, err := j.runtimes.preference(r.Runtime); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.tunnelBusy || (j.job != nil && (j.job.Status.State == enrollment.Approved ||
		(j.job.Status.State != enrollment.Rejected && time.Now().Before(j.job.Invite.Body.Expires)))) {
		return errors.New("this device already has an enrollment request")
	}
	if j.clusterID != "" && request.ClusterID != j.clusterID {
		return errors.New("this device is already configured for another mesh")
	}
	job, err := enrollment.NewPublicJoinJob(j.dir, raw, request, runtime.GOOS+"/"+runtime.GOARCH)
	if err != nil {
		return err
	}
	j.job, j.err, j.started = job, "", false
	j.bootstrapReady, j.bootstrapNeedsRetry = false, false
	j.bootstrapMessage, j.tunnelError, j.bootstrapNext = "", "", time.Time{}
	return nil
}

func (j *joining) poll(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		j.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (j *joining) step(ctx context.Context) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.job == nil {
		return
	}
	// A retiring LAN worker can take time to drain. The device grant
	// uses the directory independently. Still wait before starting a new worker.
	if j.job.Status.State != enrollment.Approved && len(j.job.Invite.Body.Bootstrap) != 0 && !j.bootstrapReady {
		j.startWireGuardBootstrap()
		return
	}
	if j.restart {
		select {
		case <-j.worker:
			j.worker = nil
		default:
			if j.worker != nil {
				return
			}
		}
		j.started, j.restart = false, false
	}
	if j.job.Status.State != enrollment.Approved {
		if j.tunnelBusy {
			return
		}
		j.err = ""
		err := j.job.Advance(ctx, j.dir)
		j.waitingForEnrollmentPeer = errors.Is(err, enrollment.ErrEnrollmentPeerUnavailable)
		if err != nil {
			j.err = err.Error()
		}
		return
	}
	j.renewMembershipIfDue(ctx)
	j.renewTunnelIfDue()
	j.monitorTunnel()
	if !j.started {
		j.started = true
		if err := j.job.Install(j.dir); err != nil {
			j.err = err.Error()
			return
		}
		j.err = ""
		if j.launch == nil {
			return
		}
		workerCtx, stop := context.WithCancel(ctx)
		worker, err := j.launch(workerCtx, *j.job)
		if err != nil {
			stop()
			if errors.Is(err, enrollment.ErrTunnelNotReady) {
				j.started, j.waitingForTunnel = false, true
				return
			}
			j.waitingForTunnel = false
			j.err = "Worker could not start: " + err.Error()
			return
		}
		j.worker, j.stopWorker, j.updateWorker = worker.Done, stop, worker.Update
		j.waitingForTunnel = false
	}
	select {
	case err := <-j.worker:
		j.stopWorker()
		j.worker = nil
		j.updateWorker = nil
		j.err = "Worker stopped. Restart the join portal to reconnect."
		if err != nil {
			j.err += " " + err.Error()
		}
	default:
	}
}

// directorySettings is read while holding j.mu, after the invite has been verified.
func (j *joining) directorySettings() cluster.WireGuardDirectory {
	if job := j.job; job != nil && job.Invite.Body.WireGuard && job.Status.State != enrollment.Rejected &&
		(job.Status.State == enrollment.Approved || time.Now().Before(job.Invite.Body.Expires)) {
		return job.Invite.Body.Directory
	}
	return cluster.WireGuardDirectory{}
}

func (j *joining) page(w http.ResponseWriter, r *http.Request, code int, message string) {
	candidate := strings.ToLower(strings.TrimSpace(r.FormValue("cluster_id")))
	j.mu.Lock()
	id := j.clusterID
	if id == "" {
		if r.Method == http.MethodGet && len(candidate) == 64 {
			if _, err := hex.DecodeString(candidate); err == nil {
				id = candidate
			}
		}
	}
	view := enrollmentView{Additional: j.additional != nil, CanJoin: true, Token: j.token, Name: cluster.LoginName(), Error: message,
		ClusterID: id, Directory: j.directorySettings(), Resources: resourceView{Runtimes: j.runtimes, CPU: cpuOptions(runtime.NumCPU()), Memory: j.memory,
			WorkerResources: enrollment.WorkerResources{DiskMiB: 32768}}}
	if message == "" {
		view.Error = j.err
	}
	if job := j.job; job != nil {
		view.Cluster, view.Name, view.Mode = job.Name, job.Request.Name, job.Invite.Body.Mode
		view.WireGuard = job.Invite.Body.WireGuard
		view.TunnelRunRequested = job.TunnelRunRequested != nil && *job.TunnelRunRequested
		view.CanReplace = view.WireGuard && !job.Submitted && job.Status.State == "" && !j.tunnelBusy
		expired := time.Now().After(job.Invite.Body.Expires) && job.Status.State != enrollment.Approved
		view.CanJoin = job.Status.State == enrollment.Rejected || expired
		if job.Status.GrantExpires > 0 {
			view.CanRefreshGrant = job.WireGuardRecoveryAvailable()
			view.CanRestoreRecovery = job.Status.State == enrollment.Approved && job.Invite.Body.WireGuard &&
				job.Invite.Body.Directory.Configured() && !view.CanRefreshGrant
			view.TunnelExpiry = time.Unix(job.Status.GrantExpires, 0).Local().Format(time.RFC1123)
			view.TunnelGrantExpired = job.Status.GrantExpires <= time.Now().Unix()
		}
		switch job.Status.State {
		case enrollment.Rejected:
			view.Status = "Join request declined"
			view.ActionBy, view.NextStep = "You", "Ask the owner for a new invite if you still want to join."
		case enrollment.Approved:
			view.CanRefresh = true
			view.Resources.WorkerResources = job.Resources()
			view.Status = "Approved · Installing credentials"
			view.Waiting = !j.started
			view.ActionBy, view.NextStep = "Mesh", "Keep Mesh open while it installs your credentials."
			if j.membershipNotice != "" {
				view.ActionBy, view.NextStep = "Mesh owner", j.membershipNotice
			}
			if j.waitingForTunnel {
				view.Status, view.Waiting = "Waiting for WireGuard", true
				view.ActionBy, view.NextStep = "You", "Start the tunnel if it is stopped. Mesh will continue enrollment when the owner is reachable."
				if view.TunnelGrantExpired && view.CanRestoreRecovery {
					view.NextStep = "Restore the recovery ticket from this device’s original invite, then refresh the grant and start the tunnel."
				}
			} else if j.restart {
				view.Status, view.Waiting = "Updating mesh connection", true
				view.ActionBy, view.NextStep = "Mesh", "Keep Mesh open while it reconnects."
			} else if j.started && j.err == "" {
				view.Status, view.Joined = "Joined", true
				view.ActionBy, view.NextStep = "", ""
				if j.worker != nil && view.Resources.WeightsMiB > 0 {
					view.Status += " · Worker running"
				}
			}
		case enrollment.Pending:
			view.Status, view.Waiting = "Waiting for owner approval", true
			view.ActionBy, view.NextStep = "Mesh owner", "The owner can review this device in the Approvals inbox."
		default:
			view.Status, view.Waiting = "Connecting to the mesh", !view.CanJoin
			view.ActionBy, view.NextStep = "Mesh", "Keep Mesh open while it contacts the owner and submits your request."
		}
		if expired {
			view.Status, view.Waiting = "Invitation expired", false
			view.ActionBy, view.NextStep = "You", "Ask the owner for a fresh invite and import it below."
		}
	}
	setup, available := j.tunnelSetup()
	var tunnelIP string
	var grantExpires int64
	waitingForGrantOwner := false
	if j.job != nil {
		tunnelIP = j.job.TunnelAddress()
		grantExpires = j.job.Status.GrantExpires
		waitingForGrantOwner = j.waitingForEnrollmentPeer && !j.job.Submitted
	}
	companion, busy, tunnelError := j.tunnel, j.tunnelBusy, j.tunnelError
	view.TunnelNotice = j.tunnelNotice
	view.TunnelHealth = j.health
	view.CanUpdateProbe = runtime.GOOS == "darwin" && view.CanRefresh && os.Getuid() > 0
	view.CanEnableRecovery = view.CanUpdateProbe && view.TunnelExpiry != ""
	bootstrap := j.job != nil && len(j.job.Invite.Body.Bootstrap) != 0
	publicJoin := j.job != nil && j.job.PublicJoin
	bootstrapMessage, retry := j.bootstrapMessage, j.bootstrapNeedsRetry
	j.mu.Unlock()

	// The companion can take a second to answer. Never block enrollment
	// progress on a subprocess or on a slow dashboard client.
	if available {
		view.Tunnel = tunnelView(r.Context(), companion, setup, busy, tunnelError)
		view.Tunnel.checkAddress(tunnelIP)
		if view.CanRefresh && view.Tunnel.Running && !view.Tunnel.AddressMissing {
			view.Tunnel.PeerUnreachable = !setup.ProbePeer(r.Context(), tunnelIP)
			if view.Tunnel.PeerUnreachable {
				view.Tunnel.State = "WireGuard is running · Owner connection unavailable"
			} else {
				view.Tunnel.State = "Owner reachable over WireGuard"
				describePastGrantRecovery(&view, time.Now(), grantExpires)
			}
		}
		view.Tunnel.Bootstrap, view.Tunnel.Retry = bootstrap, retry
		if message == "" {
			describeInstalledGrant(&view, waitingForGrantOwner)
		}
		if bootstrap && !view.CanRefresh && !view.CanJoin && !view.Tunnel.Installed {
			switch {
			case retry:
				view.Status = "WireGuard setup needs attention"
				view.ActionBy, view.NextStep = "You", "Review the WireGuard message below, then retry setup."
				view.Waiting = false
			case view.Tunnel.PublicKey == "":
				view.Status = "Preparing this device"
				view.ActionBy, view.NextStep = "Mesh", "Keep Mesh open while it creates this device’s signing key."
			case bootstrapMessage != "" && publicJoin:
				view.Status = "Approved · Waiting for WireGuard grant"
				view.ActionBy, view.NextStep = "Mesh owner", "Keep Mesh open. Setup continues when the owner delivers the grant."
			case bootstrapMessage != "":
				view.Status = "Waiting for owner approval"
				view.ActionBy, view.NextStep = "Mesh owner", "The owner can review this device in the Approvals inbox. Compare the signing key below."
			default:
				view.Status = "Setting up WireGuard"
				view.ActionBy, view.NextStep = "Mesh", "If an administrator prompt appears, approve it to continue setup."
			}
		}
		if view.WireGuard && !bootstrap && !view.CanRefresh && !view.CanJoin && !view.Tunnel.Running && view.Status == "Connecting to the mesh" {
			view.Status = "Waiting for WireGuard"
			view.ActionBy, view.NextStep = "You", "Start the tunnel so Mesh can submit your join request."
		}
	}
	view.Waiting = view.Waiting || view.Tunnel.Busy
	view.Navigation = PortalNavigation(r.Context(), "Enrollment")
	renderEnrollment(w, code, view)
}

func (j *joining) submit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, cluster.MaxInviteBytes+(16<<10))
	if err := r.ParseMultipartForm(cluster.MaxInviteBytes + (16 << 10)); err != nil {
		http.Error(w, "Expected a Mesh invitation", http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(j.token)) != 1 {
		http.Error(w, "Invalid enrollment form", http.StatusForbidden)
		return
	}
	if j.additional != nil && r.PostForm.Get("action") != "" {
		http.Error(w, "Expected a new enrollment request", http.StatusBadRequest)
		return
	}
	if r.PostForm.Get("action") == "resources" {
		j.updateResources(w, r)
		return
	}
	switch r.PostForm.Get("action") {
	case "wireguard-bootstrap-retry":
		j.mu.Lock()
		j.bootstrapNeedsRetry = false
		j.bootstrapNext = time.Time{}
		j.mu.Unlock()
		http.Redirect(w, r, "/enroll#wireguard", http.StatusSeeOther)
		return
	case "wireguard-enable-recovery", "wireguard-update-probe", "wireguard-prepare", "wireguard-install", "wireguard-renew", "wireguard-refresh", "wireguard-start", "wireguard-stop":
		j.configureTunnel(w, r)
		return
	}
	file, _, err := r.FormFile("invite")
	if err != nil {
		j.page(w, r, http.StatusBadRequest, "Choose the .mesh-invite file.")
		return
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, cluster.MaxInviteBytes+1))
	if err != nil {
		j.page(w, r, http.StatusBadRequest, "Could not read the invitation.")
		return
	}
	if r.PostForm.Get("action") == "replace-wireguard" {
		j.mu.Lock()
		err := errors.New("cannot replace this enrollment now")
		if j.job != nil && !j.tunnelBusy {
			err = j.job.ReplaceUnsubmittedInvite(j.dir, raw)
			if err == nil {
				j.bootstrapReady, j.bootstrapNeedsRetry = false, false
				j.bootstrapNext = time.Time{}
				j.bootstrapMessage, j.tunnelError, j.err = "", "", ""
			}
		}
		j.mu.Unlock()
		if err != nil {
			j.page(w, r, 422, err.Error())
			return
		}
		http.Redirect(w, r, "/enroll", http.StatusSeeOther)
		return
	}
	switch r.PostForm.Get("action") {
	case "refresh":
		j.refresh(w, r, raw)
		return
	case "restore-recovery":
		j.restoreWireGuardRecovery(w, r, raw)
		return
	}
	resources, err := j.workerResources(r.PostForm)
	if err != nil {
		j.page(w, r, http.StatusBadRequest, err.Error())
		return
	}
	id := strings.TrimSpace(r.PostForm.Get("cluster_id"))
	request := enrollment.Request{Name: r.PostForm.Get("name"), Platform: runtime.GOOS + "/" + runtime.GOARCH,
		DiskMiB: resources.DiskMiB, WeightsMiB: resources.WeightsMiB, CPUThreads: resources.CPUThreads}
	if j.additional != nil {
		if err := j.additional(raw, id, request, resources.Runtime); err != nil {
			j.page(w, r, http.StatusUnprocessableEntity, err.Error())
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	j.mu.Lock()
	if j.tunnelBusy || (j.job != nil && (j.job.Status.State == enrollment.Approved ||
		(j.job.Status.State != enrollment.Rejected && time.Now().Before(j.job.Invite.Body.Expires)))) {
		j.mu.Unlock()
		j.page(w, r, http.StatusConflict, "This node already has an enrollment request.")
		return
	}
	if j.clusterID != "" && id != j.clusterID {
		j.mu.Unlock()
		j.page(w, r, http.StatusConflict, "This daemon is already configured for another mesh.")
		return
	}
	job, err := enrollment.NewJobWithRuntime(j.dir, raw, id, request, resources.Runtime)
	if err == nil {
		j.job, j.err, j.started = job, "", false
		j.bootstrapReady, j.bootstrapNeedsRetry = false, false
		j.bootstrapMessage, j.tunnelError, j.bootstrapNext = "", "", time.Time{}
	}
	j.mu.Unlock()
	if err != nil {
		j.page(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	http.Redirect(w, r, "/enroll", http.StatusSeeOther)
}

func (j *joining) workerResources(form url.Values) (enrollment.WorkerResources, error) {
	resources, err := parseWorkerResources(j.memory, cpuOptions(runtime.NumCPU()), form, true)
	if err == nil {
		resources.Runtime, err = j.runtimes.preference(form.Get("runtime"))
	}
	return resources, err
}

func parseWorkerResources(memory memoryOptions, cpu cpuThreadOptions, form url.Values, compute bool) (enrollment.WorkerResources, error) {
	disk, err := strconv.ParseInt(form.Get("disk"), 10, 64)
	if err != nil || disk < 1 || disk > 1<<20 {
		return enrollment.WorkerResources{}, errors.New("Enter a disk budget from 1 to 1048576 MiB.")
	}
	if !compute {
		return enrollment.WorkerResources{DiskMiB: disk}, nil
	}
	preset := form.Get("memory_preset")
	if preset == "" && form.Get("weights") == "" && memory.More > 0 {
		preset = "more"
	}
	weights, err := memory.weightsMiB(preset, form.Get("weights"))
	if err != nil {
		return enrollment.WorkerResources{}, err
	}
	threads, err := cpu.threads(form.Get("cpu_preset"), form.Get("cpu_threads"))
	if err != nil {
		return enrollment.WorkerResources{}, err
	}
	return enrollment.WorkerResources{DiskMiB: disk, WeightsMiB: weights, CPUThreads: threads}, nil
}

func (j *joining) updateResources(w http.ResponseWriter, r *http.Request) {
	resources, err := j.workerResources(r.PostForm)
	if err != nil {
		j.page(w, r, http.StatusBadRequest, err.Error())
		return
	}
	j.mu.Lock()
	switch {
	case j.job == nil || j.job.Status.State != enrollment.Approved:
		err = errors.New("the node has no approved membership to update")
	case j.job.Resources() != resources:
		previous := *j.job
		err = j.job.UpdateWorkerResources(j.dir, resources)
		if err == nil {
			j.applyWorkerUpdate(previous)
		}
	}
	j.mu.Unlock()
	if err != nil {
		j.page(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	http.Redirect(w, r, "/enroll", http.StatusSeeOther)
}

func (j *joining) restartWorker() {
	j.restart, j.err = true, ""
	if j.stopWorker != nil {
		j.stopWorker()
	}
}

func (j *joining) applyWorkerUpdate(previous enrollment.Job) {
	if !j.restart && j.worker != nil && j.updateWorker != nil && j.updateWorker(previous, *j.job) {
		j.err = ""
		return
	}
	j.restartWorker()
}

func (j *joining) refresh(w http.ResponseWriter, r *http.Request, raw []byte) {
	j.mu.Lock()
	err := errors.New("the node has no approved membership to update")
	if j.tunnelBusy {
		err = errors.New("wait for the tunnel operation to finish before refreshing the invitation")
	} else if j.job != nil {
		previous := *j.job
		oldSetup, hadSetup := j.tunnelSetup()
		err = j.job.RefreshInvite(j.dir, raw, time.Now())
		if err == nil {
			j.health = tunnelHealth{}
			j.renewalNext, j.membershipNext, j.membershipNotice = time.Time{}, time.Time{}, ""
			j.applyWorkerUpdate(previous)
			if newSetup, ok := j.tunnelSetup(); ok && hadSetup && newSetup.PeerIP == oldSetup.PeerIP &&
				newSetup.PeerProbePort != oldSetup.PeerProbePort {
				j.updateRefreshedTunnelProbe(newSetup)
			}
		}
	}
	j.mu.Unlock()
	if err != nil {
		j.page(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	http.Redirect(w, r, "/enroll", http.StatusSeeOther)
}
