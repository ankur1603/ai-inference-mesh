package catalogui

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

func TestEnrollmentShowsRequiredActionsOutsideTroubleshooting(t *testing.T) {
	view := enrollmentView{
		CanRefresh: true, CanRestoreRecovery: true, CanEnableRecovery: true,
		Status: "Waiting for WireGuard", TunnelGrantExpired: true,
		Tunnel: tunnelSetupView{Available: true, Installed: true, PublicKey: "device-key"},
	}
	response := httptest.NewRecorder()
	renderEnrollment(response, http.StatusOK, view)
	if response.Code != http.StatusOK {
		t.Fatalf("render enrollment: %d", response.Code)
	}
	body := response.Body.String()
	before, after, found := strings.Cut(body, "<details")
	if !found || strings.Count(body, "<details") != 1 {
		t.Fatal("expected one WireGuard troubleshooting disclosure")
	}
	troubleshooting, worker, found := strings.Cut(after, "</details>")
	if !found {
		t.Fatal("missing closing troubleshooting disclosure")
	}
	for _, control := range []string{`value="restore-recovery"`, `value="wireguard-start"`, `value="refresh"`} {
		if !strings.Contains(before, control) {
			t.Errorf("expected %s before troubleshooting", control)
		}
	}
	if !strings.Contains(troubleshooting, `value="wireguard-enable-recovery"`) ||
		!strings.Contains(troubleshooting, `value="wireguard-renew"`) {
		t.Fatal("missing manual support actions")
	}
	if !strings.Contains(worker, `value="resources"`) {
		t.Fatal("worker settings are missing outside troubleshooting")
	}
}

func TestEnrollmentExplainsCurrentOwnerEndpointFailure(t *testing.T) {
	view := enrollmentView{
		CanRefresh: true,
		Tunnel: tunnelSetupView{
			Available: true, Installed: true, Running: true, PeerUnreachable: true,
			State: "WireGuard is running · Owner connection unavailable",
		},
		TunnelHealth: tunnelHealth{Checked: time.Now()},
	}
	response := httptest.NewRecorder()
	renderEnrollment(response, http.StatusOK, view)
	body := response.Body.String()
	for _, want := range []string{"Owner connection unavailable", "could not verify the owner’s enrollment endpoint",
		"Last background check", "ask its network administrator"} {
		if !strings.Contains(body, want) {
			t.Errorf("enrollment page is missing %q", want)
		}
	}
	if strings.Contains(body, "Owner enrollment endpoint verified") {
		t.Fatal("a historical successful probe conflicts with the current owner endpoint failure")
	}
}

func TestEnrollmentKeepsOnlyCurrentGrantRecoveryWarningsProminent(t *testing.T) {
	now := time.Now()
	declined := enrollment.ErrGrantRecoveryDeclined.Error()
	pending := enrollment.ErrGrantRecoveryPending.Error()
	const updateRequired = "Update tunnel health check requires administrator approval."
	for _, test := range []struct {
		name, failure, notice   string
		expiry                  int64
		busy                    bool
		wantFailure, wantNotice string
		wantHistory             string
	}{
		{name: "valid grant after declined recovery", failure: declined, notice: pending,
			expiry: now.Add(time.Hour).Unix(), wantHistory: declined},
		{name: "valid grant while a gateway reply was pending", notice: pending,
			expiry: now.Add(time.Hour).Unix(), wantHistory: pending},
		{name: "expired grant still needs recovery", notice: pending,
			expiry: now.Unix(), wantNotice: pending},
		{name: "service update remains actionable", failure: updateRequired,
			expiry: now.Add(time.Hour).Unix(), wantFailure: updateRequired},
		{name: "in-flight recovery still needs attention", notice: pending, busy: true,
			expiry: now.Add(time.Hour).Unix(), wantNotice: pending},
	} {
		t.Run(test.name, func(t *testing.T) {
			view := enrollmentView{CanRefresh: true, TunnelNotice: test.notice,
				Tunnel: tunnelSetupView{Available: true, Running: true, Installed: true,
					State: "Owner reachable over WireGuard", Error: test.failure, Busy: test.busy}}
			describePastGrantRecovery(&view, now, test.expiry)
			if view.PastGrantRecovery != test.wantHistory || view.Tunnel.Error != test.wantFailure || view.TunnelNotice != test.wantNotice {
				t.Fatalf("wrong active or historical status: %+v", view)
			}
			response := httptest.NewRecorder()
			renderEnrollment(response, http.StatusOK, view)
			if shown := strings.Contains(response.Body.String(), "Earlier grant recovery message"); shown != (test.wantHistory != "") {
				t.Fatalf("historical recovery message visibility = %t", shown)
			}
		})
	}
}

func TestTunnelSetupUsesOnlyTheVerifiedWireGuardInvite(t *testing.T) {
	job := &enrollment.Job{ClusterID: strings.Repeat("a", 64)}
	job.Invite.Body.Endpoint = "https://10.77.0.10:8094"
	job.Invite.Body.Directory = cluster.WireGuardDirectory{PrimaryURL: "https://directory.example.com"}
	job.Invite.Body.Expires = time.Now().Add(time.Hour)
	join := &joining{job: job, tunnel: &wgservice.Companion{}, dir: t.TempDir()}
	if _, ok := join.tunnelSetup(); ok {
		t.Fatal("enabled WireGuard setup for a LAN invite")
	}
	job.Invite.Body.WireGuard = true
	setup, ok := join.tunnelSetup()
	if !ok || setup.PeerIP != "10.77.0.10" || setup.Directory != job.Invite.Body.Directory {
		t.Fatalf("did not preserve the verified directory and issuer: %+v", setup)
	}
	job.Status.State = enrollment.Rejected
	if _, ok := join.tunnelSetup(); ok {
		t.Fatal("enabled WireGuard setup for an invite with rejected enrollment")
	}
}

type enrollmentWriter struct {
	*httptest.ResponseRecorder
	join     *joining
	unlocked bool
}

func (w *enrollmentWriter) Write(data []byte) (int, error) {
	w.unlocked = w.join.mu.TryLock()
	if w.unlocked {
		w.join.mu.Unlock()
	}
	return w.ResponseRecorder.Write(data)
}

func TestEnrollmentDoesNotHoldLockWhileWriting(t *testing.T) {
	j := &joining{}
	w := &enrollmentWriter{ResponseRecorder: httptest.NewRecorder(), join: j}
	j.page(w, httptest.NewRequest(http.MethodGet, "/enroll", nil), http.StatusOK, "")
	if !w.unlocked || w.Code != 200 {
		t.Fatalf("response status %d, enrollment lock available: %v", w.Code, w.unlocked)
	}
}

func TestInviteAutomaticallyRequestsWireGuardGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mesh-vpn")
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"service) echo '{\"state\":\"not installed\"}' ;;\n" +
		"device) printf '%s\\n' '{\"SigningKey\":\"" + base64.StdEncoding.EncodeToString(key) + "\"}' > \"$3\" ;;\n" +
		"bootstrap) echo pending ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	companion, err := wgservice.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	job := &enrollment.Job{ClusterID: strings.Repeat("a", 64)}
	job.Invite.Body.WireGuard = true
	job.Invite.Body.Endpoint = "https://10.77.0.10:8093"
	job.Invite.Body.Expires = time.Now().Add(time.Hour)
	job.Invite.Body.Directory = cluster.WireGuardDirectory{PrimaryURL: "https://seed.example.com"}
	job.Invite.Body.Bootstrap = []byte(`{"ticket":"fixture"}`)
	j := &joining{job: job, tunnel: companion, tunnelContext: t.Context(), dir: dir}
	// Simulate an old LAN worker still draining after a connection refresh.
	j.restart, j.worker = true, make(chan error)
	j.step(t.Context())
	select {
	case <-j.tunnelDone:
	case <-time.After(5 * time.Second):
		t.Fatal("bootstrap did not finish")
	}
	if j.bootstrapReady || j.tunnelBusy || j.tunnelError != "" || !strings.Contains(j.bootstrapMessage, "approve") {
		t.Fatalf("unexpected enrollment state: %q (%s)", j.bootstrapMessage, j.tunnelError)
	}
	setup, _ := j.tunnelSetup()
	if setup.PublicKey() == "" {
		t.Fatal("invite polling did not create the local identity")
	}
}

func TestTunnelMonitorChecksBeforeRenewalAndRespectsStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mesh-vpn")
	script := "#!/bin/sh\n[ \"$1 $2\" = 'service status' ] || exit 1\necho '{\"state\":\"stopped\"}'\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	companion, err := wgservice.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	requested := true
	job := &enrollment.Job{ClusterID: strings.Repeat("a", 64), TunnelRunRequested: &requested}
	job.Invite.Body.WireGuard = true
	job.Invite.Body.Endpoint = "https://10.77.0.10:8094"
	job.Invite.Body.Directory = cluster.WireGuardDirectory{PrimaryURL: "https://seed.example.com"}
	job.Status.State = enrollment.Approved
	job.Status.IP = "10.77.0.11"
	job.Status.GrantExpires = time.Now().Add(24 * time.Hour).Unix()
	j := &joining{job: job, started: true, tunnel: companion, tunnelContext: t.Context(), dir: dir}
	run := func() <-chan struct{} {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.monitorTunnel()
		return j.healthDone
	}
	select {
	case <-run():
	case <-time.After(5 * time.Second):
		t.Fatal("health check never completed")
	}
	if !strings.Contains(j.health.Problem, "stopped") || j.health.Checked.IsZero() || j.tunnelBusy {
		t.Fatalf("unexpected health result: %+v", j.health)
	}
	if run() != nil {
		t.Fatal("second check inside interval")
	}
	j.health.Checked = time.Now().Add(-time.Minute)
	requested = false
	job.Status.GrantExpires = time.Now().Add(-time.Minute).Unix()
	j.step(t.Context())
	if j.healthDone != nil || j.tunnelDone != nil {
		t.Fatal("monitor ran or attempted renewal after Stop")
	}
	setup, ok := j.tunnelSetup()
	if !ok {
		t.Fatal("missing verified setup")
	}
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	deviceDir := filepath.Join(dir, "wireguard", setup.ClusterID)
	if err := os.MkdirAll(deviceDir, 0700); err != nil {
		t.Fatal(err)
	}
	identity := `{"SigningKey":"` + base64.StdEncoding.EncodeToString(key) + `"}`
	if err := os.WriteFile(filepath.Join(deviceDir, "device.json"), []byte(identity), 0600); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	j.page(response, httptest.NewRequest(http.MethodGet, "/enroll", nil), 200, "")
	if strings.Contains(response.Body.String(), "Enable automatic recovery") != (runtime.GOOS == "darwin" && os.Getuid() > 0) {
		t.Fatal("unexpected automatic recovery control for this platform")
	}
	if !strings.Contains(response.Body.String(), "Last background check") || !strings.Contains(response.Body.String(), "service is stopped") {
		t.Fatal("health diagnosis missing from enrollment page")
	}
	// An explicit start can recover an expired managed grant that background
	// renewal left alone after Stop. This fixture has no usable recovery ticket.
	job.Invite.Body.Bootstrap = []byte(`{}`)
	response = httptest.NewRecorder()
	j.page(response, httptest.NewRequest(http.MethodGet, "/enroll", nil), http.StatusOK, "")
	if !strings.Contains(response.Body.String(), "Refresh grant and start tunnel") {
		t.Fatal("an expired managed grant has no recovery control")
	}
	request := httptest.NewRequest(http.MethodPost, "/enroll", nil)
	request.PostForm = url.Values{"action": {"wireguard-start"}}
	response = httptest.NewRecorder()
	j.configureTunnel(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("start returned HTTP %d: %s", response.Code, response.Body)
	}
	select {
	case <-j.tunnelDone:
	case <-time.After(5 * time.Second):
		t.Fatal("grant recovery did not complete")
	}
	if j.job.TunnelRunRequested == nil || !*j.job.TunnelRunRequested ||
		!strings.Contains(j.tunnelError, "does not support WireGuard grant recovery") {
		t.Fatalf("start did not save intent and try grant recovery: %q", j.tunnelError)
	}
}

func TestTunnelHealthDistinguishesFailureCauses(t *testing.T) {
	var job enrollment.Job
	job.Status.IP = "10.77.0.11"
	job.Status.GrantExpires = time.Now().Add(-time.Minute).Unix()
	for _, test := range []struct{ state, message string }{
		{"waiting", "expired"},
		{"not installed", "missing"},
		{"unavailable", "Unable to read"},
		{"inactive", "stopped"},
	} {
		if result := checkTunnel(t.Context(), wgservice.Setup{}, job, test.state); !strings.Contains(result, test.message) {
			t.Fatalf("%s reported %q", test.state, result)
		}
	}
}

func TestTunnelRenewalRetriesWhenGrantExpires(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "mesh-vpn")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"state\":\"not installed\"}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	companion, err := wgservice.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Minute).Truncate(time.Second)
	job := &enrollment.Job{ClusterID: strings.Repeat("a", 64)}
	job.Status.State = enrollment.Approved
	job.Status.GrantExpires = deadline.Unix()
	job.Invite.Body.WireGuard = true
	job.Invite.Body.Endpoint = "https://10.77.0.10:8093"
	job.Invite.Body.Directory = cluster.WireGuardDirectory{PrimaryURL: "https://seed.example.com"}
	j := &joining{job: job, tunnel: companion, tunnelContext: t.Context(), dir: dir}
	j.renewTunnelIfDue()
	select {
	case <-j.tunnelDone:
	case <-time.After(5 * time.Second):
		t.Fatal("renewal attempt did not finish")
	}
	if !j.renewalNext.Equal(deadline) {
		t.Fatalf("next renewal attempt at %v, want grant expiry %v", j.renewalNext, deadline)
	}
}
