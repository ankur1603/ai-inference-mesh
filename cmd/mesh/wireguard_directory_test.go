package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
)

func TestUpdateOwnerWireGuardDirectory(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "form-token", owner: &ownerSettings{Name: "Home", IP: "10.77.0.10", Mode: "private", WireGuard: true}}
	d.stopOwner = func() { t.Fatal("saving directory settings stopped the owner") }
	desc, err := cluster.Create(d.author(), "Home", []string{"/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwnerSettings(d.author(), *d.owner); err != nil {
		t.Fatal(err)
	}
	issuer, closeIssuer, err := openIssuer(context.Background(), enrollmentConfig{
		author: d.author(), listen: "127.0.0.1:0", endpoint: "https://10.77.0.10:8094", mode: "private", wireGuard: true,
		directory: d.ownerDirectory,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeIssuer()
	download := func() cluster.Invite {
		t.Helper()
		res := httptest.NewRecorder()
		issuer.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/members/invite", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("download returned %d: %s", res.Code, res.Body)
		}
		invite, _, err := cluster.ParseInvite(res.Body.Bytes(), desc.Body.ID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return invite
	}
	old := download()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	authority := base64.StdEncoding.EncodeToString(pub)
	submit := func(primary, backup string) *httptest.ResponseRecorder {
		form := url.Values{"token": {d.token}, "action": {"directory"}, "directory_primary": {primary},
			"directory_backup": {backup}, "directory_authority": {authority}}
		req := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		d.create(res, req)
		return res
	}
	if res := submit("http://primary.example.com", ""); res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected invalid directory to be rejected, got %d", res.Code)
	}
	if res := submit("https://PRIMARY.example.com:443/", "https://backup.example.com/"); res.Code != http.StatusSeeOther {
		t.Fatalf("save returned %d: %s", res.Code, res.Body)
	}
	want := cluster.WireGuardDirectory{PrimaryURL: "https://primary.example.com", BackupURL: "https://backup.example.com", AuthorityKey: authority}
	saved, err := readOwnerSettings(d.author())
	if err != nil || saved.Directory != want {
		t.Fatalf("directory was not saved: %v", err)
	}
	updated := download()
	if updated.Body.Directory != want || updated.Body.Token != old.Body.Token || !updated.Body.Expires.Equal(old.Body.Expires) {
		t.Fatal("expected updated signed invite with the current token and expiration")
	}
	res := httptest.NewRecorder()
	d.downloadOwnerDirectory(res, httptest.NewRequest(http.MethodGet, "/create/wireguard-directory", nil))
	var exported cluster.WireGuardDirectory
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &exported) != nil || exported != want {
		t.Fatalf("unexpected directory export: %d %s", res.Code, res.Body)
	}
}

func TestPrepareDirectoryBeforeTunnel(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "token", owner: &ownerSettings{IP: "127.0.0.1", Name: "LAN"}}
	if _, err := cluster.Create(d.author(), "LAN", nil); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	form := url.Values{"token": {d.token}, "action": {"directory"}, "directory_primary": {"https://gateway.example.com"}, "directory_authority": {key}}
	r := httptest.NewRequest("POST", "/create", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	d.create(w, r)
	if w.Code != 303 || d.owner.WireGuard || !d.owner.Directory.Configured() {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if dir, err := d.ownerDirectory(); err != nil || dir.Configured() {
		t.Fatalf("LAN directory: %v %v", dir, err)
	}
	w = httptest.NewRecorder()
	d.createPage(w, httptest.NewRequest("GET", "/create", nil))
	for _, want := range []string{"LAN invites omit", "https://gateway.example.com", "Download directory settings"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestLANRemembersGatewayWithoutActivatingIt(t *testing.T) {
	view := catalogui.CreateView{Name: "Test", Mode: "private", IP: "127.0.0.1", Directory: cluster.WireGuardDirectory{PrimaryURL: "https://ALPHA.example:443/"}}
	settings, err := parseOwnerSettings(view, enrollment.WorkerResources{})
	if err != nil || settings.PendingDirectory.PrimaryURL != "https://alpha.example" || settings.Directory.Configured() {
		t.Fatal(settings, err)
	}
	d := &devicePortal{dir: t.TempDir(), token: "token", owner: &settings, members: http.NotFoundHandler(), stopOwner: func() { t.Fatal("URL edit restarted owner") }}
	if err = d.saveOwner(settings); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"token": {"token"}, "network": {"lan"}, "ip": {"127.0.0.1"}, "directory_primary": {"https://beta.example"}}
	r := httptest.NewRequest("POST", "/create", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	d.create(w, r)
	saved, err := readOwnerSettings(d.author())
	if w.Code != 303 || err != nil || saved.PendingDirectory.PrimaryURL != "https://beta.example" || saved.WireGuard {
		t.Fatal(w.Code, saved, err)
	}
	if conf, err := d.ownerDirectory(); err != nil || conf.Configured() {
		t.Fatal("LAN invite exposed pending directory")
	}
	d.owner = saved
	w = httptest.NewRecorder()
	d.createPage(w, httptest.NewRequest("GET", "/create", nil))
	if !strings.Contains(w.Body.String(), `value="https://beta.example"`) || strings.Contains(w.Body.String(), "Download directory settings") {
		t.Fatal("saved gateway missing or incomplete directory exposed")
	}
}

// A saved grant policy is available to the running issuer without restarting it.
func TestOwnerGrantPolicyUpdatesSavedCluster(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "test-token", owner: &ownerSettings{
		Name: "Owner cluster", WireGuard: true, IP: "10.77.0.10", Stopped: true,
		Directory: cluster.WireGuardDirectory{PrimaryURL: "https://directory.example"},
	}}
	if err := os.MkdirAll(d.author(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeOwnerSettings(d.author(), *d.owner); err != nil {
		t.Fatal(err)
	}
	if view := d.ownerSettingsView(*d.owner); view.GrantDays != 1 {
		t.Fatalf("existing configuration defaulted to %d days", view.GrantDays)
	}
	form := url.Values{"token": {d.token}, "action": {"grant-policy"}, "grant_days": {"3"}}
	request := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	d.create(response, request)
	if response.Code != http.StatusSeeOther || d.ownerGrantDays() != 3 || !d.owner.Stopped || d.done != nil {
		t.Fatalf("grant policy response %d, days %d, stopped %t", response.Code, d.ownerGrantDays(), d.owner.Stopped)
	}
}

func TestOwnerInviteSettingsCarryBothURLs(t *testing.T) {
	const seed = "/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	const gateway = "https://gateway.example.test"
	const directory = "https://discover.example.test/mesh"

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	settings := ownerSettings{Name: "Home", IP: "10.77.0.10", Mode: "private", WireGuard: true,
		Directory: cluster.WireGuardDirectory{PrimaryURL: gateway, AuthorityKey: base64.StdEncoding.EncodeToString(pub)}}
	d := &devicePortal{dir: t.TempDir(), token: "form-token", owner: &settings}
	desc, err := cluster.Create(d.author(), settings.Name, []string{seed})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwnerSettings(d.author(), settings); err != nil {
		t.Fatal(err)
	}
	if err := cluster.WritePrivate(filepath.Join(d.author(), "enrollment", "wireguard-authority.key"), key); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MESH_WIREGUARD_AUTHORITY_KEY", "")
	issuer, _, _, _, release, err := openIssuerState(t.Context(), enrollmentConfig{
		author: d.author(), endpoint: "https://10.77.0.10:8094", mode: settings.Mode, wireGuard: true,
		directory: d.ownerDirectory, publicDirectory: func() (string, error) { return d.invitePublicDirectory(d.author()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	submit := func(directory string) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"token": {d.token}, "action": {"public-directory"}, "public_directory_url": {directory}}
		r := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		d.create(w, r)
		return w
	}
	if response := submit("http://discover.example.test"); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("accepted an invalid directory, status %d", response.Code)
	}
	if response := submit(directory); response.Code != http.StatusSeeOther {
		t.Fatalf("saving discovery returned %d", response.Code)
	}
	// Export the device invite before any generic invite download refreshes it.
	raw, err := issuer.DeviceInvite("Ash", "10.77.0.11")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := cluster.ParseInvite(raw, desc.Body.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if source, err := invite.DiscoveryURL(desc.Body.ID); err != nil || source != directory ||
		invite.Body.Directory.PrimaryURL != gateway || len(invite.Body.Bootstrap) == 0 {
		t.Fatalf("device invite missing directory or WireGuard settings: %v", err)
	}
	page := httptest.NewRecorder()
	d.createPage(page, httptest.NewRequest(http.MethodGet, "/create", nil))
	for _, expected := range []string{"Invite settings", directory, gateway} {
		if !strings.Contains(page.Body.String(), expected) {
			t.Errorf("owner settings are missing %q", expected)
		}
	}
	if err := cluster.WritePublicListingSettings(d.author(), cluster.PublicListingSettings{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if response := submit("https://other.example.test"); response.Code != http.StatusConflict {
		t.Fatalf("expected an explicit withdrawal before changing the live listing, status %d", response.Code)
	}
}
