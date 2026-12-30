package catalogui

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
)

func TestManagedInviteUI(t *testing.T) {
	t.Setenv("MESH_WIREGUARD_AUTHORITY_KEY", "")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	author := filepath.Join(t.TempDir(), "owner")
	dir := filepath.Join(author, "enrollment")
	const seed = "/ip4/10.77.0.10/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"
	desc, err := cluster.Create(author, "Office", []string{seed})
	check(err)
	ca, caKey, err := enrollment.CreateAuthority("UI test")
	check(err)
	authority, err := enrollment.NewAuthority(ca, caKey)
	check(err)
	pub, key, err := ed25519.GenerateKey(nil)
	check(err)
	directory := cluster.WireGuardDirectory{PrimaryURL: "https://directory.example.com", AuthorityKey: base64.StdEncoding.EncodeToString(pub)}
	base, err := cluster.NewNetworkInvite(author, "https://10.77.0.10:8093", "private", ca, nil, time.Now().Add(time.Hour), cluster.InviteNetwork{WireGuard: true, Directory: directory})
	check(err)
	check(cluster.WritePrivate(filepath.Join(dir, "wireguard-authority.key"), key))
	issuer, err := enrollment.OpenIssuer(base, authority, dir)
	check(err)
	handler := EnrollmentAdmin(issuer, desc, "private", "/cluster", MemberDevices{}, author)
	network := httptest.NewRecorder()
	handler.ServeHTTP(network, httptest.NewRequest("GET", "/members/network", nil))
	if network.Code != 404 {
		t.Fatal("network health exposed without a WireGuard owner")
	}
	managed := EnrollmentAdmin(issuer, desc, "private", "/cluster", MemberDevices{
		WireGuard: true, Owner: MemberOwner{PeerID: "owner", Name: "Office Mac", Address: "10.77.0.10"},
	}, author)
	network = httptest.NewRecorder()
	managed.ServeHTTP(network, httptest.NewRequest("GET", "/members/network", nil))
	if network.Code != 200 || !strings.Contains(network.Body.String(), "Office Mac") ||
		!strings.Contains(network.Body.String(), "No peer report") || network.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing owner network page or legacy fallback: %d", network.Code)
	}
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest("GET", "/members", nil))
	body := page.Body.String()
	match := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(body)
	if len(match) != 2 || !strings.Contains(body, "Download WireGuard invite") || !strings.Contains(body, "Join requests") || !strings.Contains(body, "Refresh connection settings") || !strings.Contains(body, directory.PrimaryURL) || strings.Contains(body, "LAN only · WireGuard is off") {
		t.Fatal("missing controls")
	}
	if !strings.Contains(body, "iPhone requester links require a cluster running in LAN mode.") ||
		strings.Contains(body, "Create iPhone join link") {
		t.Fatal("expected a LAN mode explanation for the WireGuard owner")
	}
	post := func(params url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/members", strings.NewReader(params.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}
	if post(url.Values{"token": {match[1]}, "decision": {"requester-invite"}}).Code != 409 {
		t.Fatal("the WireGuard owner issued a LAN requester link")
	}
	form := url.Values{"decision": {"tunnel-invite"}, "address": {"10.77.0.12"}, "label": {"Test Laptop"}}
	if post(form).Code != 403 {
		t.Fatal("form token required")
	}
	form.Set("token", match[1])
	download := post(form)
	if download.Code != 200 || !strings.Contains(download.Header().Get("Content-Disposition"), "device-wireguard.mesh-invite") || download.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("download failed")
	}
	invite, _, err := cluster.ParseInvite(download.Body.Bytes(), desc.Body.ID, time.Now())
	check(err)
	if len(invite.Body.Bootstrap) == 0 || strings.Contains(download.Body.String(), base64.StdEncoding.EncodeToString(key)) {
		t.Fatal("invalid ticket or leaked key")
	}
	rows := issuer.Tunnels(t.Context(), false).Rows
	if len(rows) != 1 {
		t.Fatal("missing active invitation")
	}
	rows[0].Pending = true
	rows[0].Key = "device-key"
	var buf strings.Builder
	check(membersPage.ExecuteTemplate(&buf, "tunnel-rows", membersView{Tunnels: enrollment.TunnelView{Rows: rows}, Token: match[1]}))
	if strings.Count(buf.String(), "Approve Mesh and WireGuard") != 1 || !strings.Contains(buf.String(), "device-key") {
		t.Fatal("approval control missing")
	}
	form.Set("decision", "tunnel-cancel")
	form.Set("id", rows[0].ID)
	if post(form).Code != 303 || len(issuer.Tunnels(t.Context(), false).Rows) != 0 {
		t.Fatal("cancellation failed")
	}
}
