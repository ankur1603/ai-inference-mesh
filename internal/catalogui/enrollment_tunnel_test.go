package catalogui

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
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
