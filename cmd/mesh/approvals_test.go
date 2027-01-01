package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
)

func TestApprovalsInboxDecidesAcrossMeshesWithoutSwitching(t *testing.T) {
	root := t.TempDir()
	one := filepath.Join(root, "owner")
	two := filepath.Join(root, "hosted", "owner")
	if err := os.Mkdir(filepath.Dir(two), 0700); err != nil {
		t.Fatal(err)
	}
	for author, name := range map[string]string{one: "First mesh", two: "Second mesh"} {
		if _, err := cluster.Create(author, name, []string{"/ip4/127.0.0.1/tcp/41002/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"}); err != nil {
			t.Fatal(err)
		}
		if err := writeOwnerSettings(author, ownerSettings{Name: name, IP: "127.0.0.1", Mode: "private"}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(author, "enrollment")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
		if err != nil {
			t.Fatal(err)
		}
		e := enrollment.Entry{ID: "same-request-id", Created: time.Now(), Request: enrollment.Request{Name: name + " worker", Platform: "darwin/arm64", DiskMiB: 4096, WeightsMiB: 1024, CSR: csr}, Status: enrollment.Status{State: enrollment.Pending, IP: "127.0.0.2"}}
		raw, err := json.Marshal(map[string]enrollment.Entry{e.ID: e})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "requests.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	current := &devicePortal{dir: root, profileRoot: root, token: "approvals-csrf", approvals: &approvalInbox{}, admin: localAdmin{disabled: true}}
	active, _, _, _, closeActive, err := openIssuerState(t.Context(), enrollmentConfig{author: one, endpoint: "https://127.0.0.1:8094", mode: "private"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeActive()
	current.approvalIssuer = active
	routes := current.routes(nil, nil)
	streamOpen := make(chan struct{})
	finishStream := make(chan struct{})
	defer close(finishStream)
	streamDone := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			routes.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: active\n\n"))
		close(streamOpen)
		<-finishStream
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	switcher := &meshSwitcher{current: current, handler: handler}
	streamed := httptest.NewRecorder()
	go func() {
		defer close(streamDone)
		switcher.ServeHTTP(streamed, httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/chat/completions", nil))
	}()
	select {
	case <-streamOpen:
	case <-time.After(2 * time.Second):
		t.Fatal("active mesh stream did not start")
	}
	get := httptest.NewRecorder()
	routes.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/approvals", nil))
	for _, want := range []string{"First mesh worker", "Second mesh worker", "Approve all 2 shown", "Approve by ", `aria-label="Approvals, 2 waiting"`} {
		if !strings.Contains(get.Body.String(), want) {
			t.Fatalf("missing %q in inbox (HTTP %d): %.900s", want, get.Code, get.Body.String())
		}
	}
	doPost := func(token string) *httptest.ResponseRecorder {
		form := url.Values{"token": {token}, "batch": {"approve"}, "approve_all": {
			approvalValue(approvalRef{Profile: "primary", Kind: "member", ID: "same-request-id"}),
			approvalValue(approvalRef{Profile: "hosted", Kind: "member", ID: "same-request-id"}),
		}}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/approvals", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		switcher.ServeHTTP(w, r)
		return w
	}
	if w := doPost("wrong"); w.Code != http.StatusForbidden {
		t.Fatalf("invalid form token: %d", w.Code)
	}
	if w := doPost(current.token); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Approved 2 request(s).") {
		t.Fatalf("approve all failed: %d %s", w.Code, w.Body.String())
	}
	if current.dir != root || current.approvalIssuer != active {
		t.Fatal("approving requests changed the active profile")
	}
	select {
	case <-streamDone:
		t.Fatal("approving requests interrupted the active stream")
	default:
	}

	inactive, _, _, _, release, err := openIssuerState(context.Background(), enrollmentConfig{author: two, endpoint: "https://127.0.0.1:8094", mode: "private"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, i := range []*enrollment.Issuer{active, inactive} {
		if entries := i.Entries(); len(entries) != 1 || entries[0].Status.State != enrollment.Approved || len(entries[0].Status.Certificate) == 0 {
			t.Fatal("approval did not persist")
		}
	}
	if w := doPost(current.token); !strings.Contains(w.Body.String(), "no longer pending") {
		t.Fatal("duplicate approval was not rejected")
	}
}
