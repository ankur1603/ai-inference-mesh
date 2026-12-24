package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/peerstage"
)

func TestRequesterReadsCatalogWithoutWorkerRights(t *testing.T) {
	root := t.TempDir()
	author := filepath.Join(root, "author")
	desc, err := cluster.Create(author, "Requester test", nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"layer_count":2,"stage_count":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := cluster.AddModel(author, "test-model", manifest)
	if err != nil {
		t.Fatal(err)
	}
	ca, key, err := enrollment.CreateAuthority("requester test")
	if err != nil {
		t.Fatal(err)
	}
	authority, err := enrollment.NewAuthority(ca, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, key, err := authority.OwnerCredentials("owner", "127.0.0.1", desc.Body.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{"ca.pem": ca, "peer.pem": cert, "peer.key": key} {
		if err := os.WriteFile(filepath.Join(root, name), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	creds, err := peerstage.LoadCredentials(filepath.Join(root, "ca.pem"), filepath.Join(root, "peer.pem"), filepath.Join(root, "peer.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer creds.Close()
	peerKey, err := creds.MembershipKey(desc.Body.ID)
	if err != nil {
		t.Fatal(err)
	}
	proof, verify := creds.DiscoveryProof(desc.Body.ID)
	owner, err := discovery.Open(t.Context(), discovery.Config{
		Cluster: desc.Body.ID, Identity: filepath.Join(root, "identity"), PeerKey: peerKey,
		Listen: "/ip4/127.0.0.1/tcp/0", CatalogValidator: desc,
		Membership: &discovery.Membership{Certificate: proof, Verify: verify, CanServe: creds.CanServe},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	reachedWorker := make(chan struct{}, 1)
	ready := make(chan string, 1)
	workerErr := make(chan error, 1)
	workerCtx, stopWorker := context.WithCancel(t.Context())
	defer stopWorker()
	go func() {
		workerErr <- peerstage.ServeWholeHost(workerCtx, "127.0.0.1:0", creds, func(address string) error {
			ready <- address
			return nil
		}, func(_, _ string) (peerstage.WholeService, bool) {
			// Record the authenticated reserve frame without loading weights.
			select {
			case reachedWorker <- struct{}{}:
			default:
			}
			return peerstage.WholeService{}, false
		})
	}()
	select {
	case address := <-ready:
		for rank := range 2 {
			if err := owner.Publish(discovery.Stage{
				Model: "test-model", Bundle: catalog.Body.Models[0].Bundle, Rank: rank,
			}, address); err != nil {
				t.Fatal(err)
			}
		}
	case err := <-workerErr:
		t.Fatalf("start worker fixture: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker fixture did not start")
	}
	rawCatalog, err := os.ReadFile(filepath.Join(author, cluster.CatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	// A lone owner initially has no other DHT servers to receive the write.
	// Its locally stored catalog must still be available to requesters.
	_ = owner.PutCatalog(t.Context(), desc.CatalogKey(), rawCatalog)

	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	enrollmentCert, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{enrollmentCert}}
	invite, err := cluster.NewInvite(author, "https://"+server.Listener.Addr().String(),
		"private", ca, owner.Addresses(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := enrollment.OpenIssuer(invite, authority, filepath.Join(root, "issuer"))
	if err != nil {
		t.Fatal(err)
	}
	peerEnrollment := issuer.Handler()
	var lostReply atomic.Bool
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			peerEnrollment.ServeHTTP(w, r)
			return
		}
		if lostReply.Swap(true) {
			// Emulate an expired link after the owner saved its first approval.
			w.WriteHeader(http.StatusForbidden)
			return
		}
		result := httptest.NewRecorder()
		peerEnrollment.ServeHTTP(result, r)
		if result.Code != http.StatusOK {
			t.Errorf("owner could not redeem the requester invite: %s", result.Body.String())
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	server.StartTLS()

	portal := catalogui.EnrollmentAdmin(issuer, desc, "private", "/", catalogui.MemberDevices{}, author)
	page := httptest.NewRecorder()
	portal.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/members", nil))
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(token) != 2 {
		t.Fatal("the owner portal did not provide an invite form")
	}
	form := url.Values{"token": {token[1]}, "decision": {"requester-invite"}}
	submit := httptest.NewRequest(http.MethodPost, "/members", strings.NewReader(form.Encode()))
	submit.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	invitePage := httptest.NewRecorder()
	portal.ServeHTTP(invitePage, submit)
	extractLink := regexp.MustCompile(`meshworker://join#` + desc.Body.ID + `\.([A-Za-z0-9_-]+)`)
	link := extractLink.FindStringSubmatch(invitePage.Body.String())
	if invitePage.Code != http.StatusOK || len(link) != 2 {
		t.Fatal("the owner portal did not create a requester link")
	}
	raw, err := base64.RawURLEncoding.DecodeString(link[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enrollment.PreviewRequesterInvite(raw, desc.Body.ID); err != nil {
		t.Fatal(err)
	}
	phone := filepath.Join(root, "phone")
	if _, err := enrollment.BeginMobile(t.Context(), phone, raw, desc.Body.ID, "iPhone"); err != nil {
		t.Fatal(err)
	}
	if _, err := enrollment.AdvanceMobile(t.Context(), phone); err == nil {
		t.Fatal("expected the first approval response to be lost")
	}
	approved, err := enrollment.AdvanceMobile(t.Context(), phone)
	if err != nil || approved.State != enrollment.Approved || !approved.RequesterOnly {
		t.Fatalf("requester was not approved: %+v, %v", approved, err)
	}
	models, err := queryMesh(t.Context(), phone, "", "")
	if err != nil || !slices.Equal(models.Models, []string{"test-model"}) {
		t.Fatalf("read signed catalog: %v, %v", models, err)
	}
	// Reopening the discovery client with a cached catalog must still wait
	// long enough to reach the advertised worker.
	_, err = queryMesh(t.Context(), phone, "test-model", "test prompt")
	select {
	case <-reachedWorker:
	default:
		t.Fatalf("no worker received the request after loading the cached catalog: %v", err)
	}

	client, err := peerstage.LoadCredentials(filepath.Join(phone, enrollment.PeerCA),
		filepath.Join(phone, enrollment.PeerCert), filepath.Join(phone, enrollment.PeerKey))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	serving := peerstage.WholeService{Model: "test-model", Digest: "test",
		Run: func(context.Context, inference.Request, func(inference.Event) error) error { return nil }}
	if err := serving.Serve(t.Context(), "127.0.0.1:0", client, nil); err == nil ||
		err.Error() != "membership does not allow serving as a worker" {
		t.Fatalf("requester was not rejected at the serving boundary: %v", err)
	}
}
