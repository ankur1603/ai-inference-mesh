package enrollment

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestRequesterInviteBindsOneDeviceAndPersists(t *testing.T) {
	root := t.TempDir()
	author := filepath.Join(root, "author")
	seeds := []string{"/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"}
	desc, err := cluster.Create(author, "Private mesh", seeds)
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := CreateAuthority("test issuer")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := cluster.NewInvite(author, "https://127.0.0.1:8093", "private", ca, nil, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "issuer")
	owner, err := OpenIssuer(guest, authority, dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := owner.CreateRequesterInvite(author, desc)
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := cluster.ParseInvite(raw, desc.Body.ID, time.Now())
	if err != nil || !invite.Body.RequesterOnly {
		t.Fatalf("expected a signed requester invite: %v", err)
	}
	if _, _, err := cluster.ParseInvite(raw, "a-different-cluster", time.Now()); err == nil {
		t.Fatal("requester invitation verified for a different cluster")
	}

	newJob := func(name string, invitation []byte) *Job {
		t.Helper()
		job, err := NewJob(filepath.Join(root, name), invitation, desc.Body.ID, Request{
			Name: name, Platform: "ios/arm64", DiskMiB: 1024, WeightsMiB: 256, CPUThreads: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	post := func(owner *Issuer, job *Job, token string, invitation []byte) *httptest.ResponseRecorder {
		body, _ := json.Marshal(struct {
			Request Request         `json:"request"`
			Claim   string          `json:"claim"`
			Invite  json.RawMessage `json:"requester_invite,omitempty"`
		}{job.Request, job.Claim, invitation})
		request := httptest.NewRequest(http.MethodPost, Endpoint, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.RemoteAddr = "192.168.0.12:41000"
		response := httptest.NewRecorder()
		owner.Handler().ServeHTTP(response, request)
		return response
	}
	type attempt struct {
		job      *Job
		response *httptest.ResponseRecorder
	}
	results := make(chan attempt, 2)
	for _, name := range []string{"phone-one", "phone-two"} {
		job := newJob(name, raw)
		if job.Request.WeightsMiB != 0 || job.Request.CPUThreads != 0 {
			t.Fatal("requester asked for a worker budget")
		}
		go func() { results <- attempt{job, post(owner, job, invite.Body.Token, raw)} }()
	}
	var winner attempt
	for range 2 {
		result := <-results
		switch result.response.Code {
		case http.StatusOK:
			if winner.job != nil {
				t.Fatal("both devices redeemed a single-use invite")
			}
			winner = result
		case http.StatusConflict:
		default:
			t.Fatalf("unexpected enrollment result: %d %s", result.response.Code, result.response.Body)
		}
	}
	if winner.job == nil || len(owner.Entries()) != 1 || len(owner.RequesterInvites()) != 0 {
		t.Fatal("owner did not record exactly one redemption")
	}
	if err := json.Unmarshal(winner.response.Body.Bytes(), &winner.job.Status); err != nil {
		t.Fatal(err)
	}
	proof, _ := pem.Decode(winner.job.Status.Certificate)
	if proof == nil || winner.job.Status.State != Approved {
		t.Fatal("preauthorized requester was not approved")
	}
	cert, err := x509.ParseCertificate(proof.Bytes)
	if err != nil || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Fatalf("requester must have client-only usage: %v", err)
	}
	if err := winner.job.Install(filepath.Join(root, winner.job.Request.Name)); err != nil {
		t.Fatal(err)
	}
	owner, err = OpenIssuer(guest, authority, dir)
	if err != nil {
		t.Fatal(err)
	}
	retry := post(owner, winner.job, invite.Body.Token, raw)
	if retry.Code != http.StatusOK || !bytes.Equal(retry.Body.Bytes(), winner.response.Body.Bytes()) {
		t.Fatal("retry did not return the original certificate after restart")
	}
	if response := post(owner, newJob("third-device", raw), invite.Body.Token, raw); response.Code != http.StatusConflict {
		t.Fatal("redeemed invitation could be reused after restart")
	}

	unused, err := owner.CreateRequesterInvite(author, desc)
	if err != nil {
		t.Fatal(err)
	}
	unusedInvite, _, err := cluster.ParseInvite(unused, desc.Body.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.RevokeRequesterInvite(identity(unusedInvite.Body.Token)); err != nil {
		t.Fatal(err)
	}
	if response := post(owner, newJob("revoked-device", unused), unusedInvite.Body.Token, unused); response.Code != http.StatusForbidden {
		t.Fatal("revoked invitation was accepted")
	}
	expiring, err := owner.CreateRequesterInvite(author, desc)
	if err != nil {
		t.Fatal(err)
	}
	expiry, _, err := cluster.ParseInvite(expiring, desc.Body.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	expiredJob := newJob("late-device", expiring)
	owner.now = func() time.Time { return expiry.Body.Expires }
	if response := post(owner, expiredJob, expiry.Body.Token, expiring); response.Code != http.StatusForbidden {
		t.Fatal("expired invitation was accepted")
	}
	owner.now = time.Now

	guestRaw, _ := json.Marshal(guest)
	ordinary := newJob("ordinary-guest", guestRaw)
	response := post(owner, ordinary, guest.Body.Token, nil)
	if response.Code != http.StatusOK {
		t.Fatal(response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &ordinary.Status); err != nil || ordinary.Status.State != Pending {
		t.Fatal("the ordinary private invitation bypassed manual approval")
	}
}
