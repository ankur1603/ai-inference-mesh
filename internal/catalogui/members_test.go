package catalogui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/wgservice"
)

func TestMembersPageSeparatesActionableRequestsFromMembershipHistory(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	entry := func(name, state string, age time.Duration) enrollment.Entry {
		return enrollment.Entry{ID: name, Request: enrollment.Request{Name: name, WeightsMiB: 1024, DiskMiB: 2048},
			Status: enrollment.Status{State: state, IP: "192.168.0.1"}, Created: now.Add(-age)}
	}
	view := membersView{Cluster: "Lab mesh", Mode: "private", Token: "member-token", ClusterID: strings.Repeat("a", 64)}
	view.group([]enrollment.Entry{
		entry("Awaiting review", enrollment.Pending, time.Hour),
		entry("Enrolled laptop", enrollment.Approved, 2*time.Hour),
		entry("Declined laptop", enrollment.Rejected, 3*time.Hour),
		entry("Expired laptop", enrollment.Pending, 25*time.Hour),
	}, now)
	response := httptest.NewRecorder()
	RenderDevicePage(response, http.StatusOK, membersPage, view)
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Count(body, `name="decision" value="approve"`) != 1 ||
		strings.Count(body, `name="decision" value="reject"`) != 1 || !strings.Contains(body, `name="id" value="Awaiting review"`) {
		t.Fatalf("expected approval and decline controls for the current pending request only: %d", response.Code)
	}
	for _, want := range []string{"Download invite · LAN only", "This invite cannot set up a tunnel", "Approved devices", "IP at enrollment", "Enrolled laptop", "Declined laptop", "Expired laptop", "1 GiB for inference"} {
		if !strings.Contains(body, want) {
			t.Errorf("members page does not contain %q", want)
		}
	}
}

func TestApprovedWireGuardDevicesLabelTunnelIP(t *testing.T) {
	view := membersView{}
	view.checkDevices(context.Background(), MemberDevices{WireGuard: true, Owner: MemberOwner{
		Name: "Owner Mac", PeerID: "owner", Address: "10.77.0.10",
	}}, 1, "")
	response := httptest.NewRecorder()
	RenderDevicePage(response, http.StatusOK, membersPage, view)
	body := response.Body.String()
	if response.Code != http.StatusOK || strings.Count(body, ">Tunnel IP</") != 2 ||
		!strings.Contains(body, "<code>10.77.0.10</code>") || strings.Contains(body, "IP at enrollment") {
		t.Fatal("expected the WireGuard column and narrow-screen label to identify the private tunnel address")
	}
}

func TestWireGuardApprovalRequiresDeviceKeys(t *testing.T) {
	row := enrollment.TunnelRow{State: "Waiting for device", Cancelable: true}
	for _, pending := range []bool{false, true} {
		if pending {
			row.Pending, row.State, row.Key, row.WireKey = true, "Verify signing key", "signing-key", "wire-key"
		}
		view := membersView{Tunnels: enrollment.TunnelView{Configured: true, Rows: []enrollment.TunnelRow{row}}}
		response := httptest.NewRecorder()
		RenderDevicePage(response, 200, membersPage, view)
		body := response.Body.String()
		if !strings.Contains(body, "Refresh requests") || strings.Contains(body, "Approval appears") == pending || strings.Contains(body, `value="tunnel-approve"`) != pending {
			t.Fatal("wrong approval controls for", row.State)
		}
	}
}

func TestRosterOnlyChecksDevicesOnSelectedPage(t *testing.T) {
	makeRoster := func() membersView {
		view := membersView{}
		for i := range 1000 {
			name := fmt.Sprintf("worker-%04d", i)
			view.Approved = append(view.Approved, memberDevice{PeerID: name, Entry: enrollment.Entry{Request: enrollment.Request{Name: name}}})
		}
		return view
	}
	var checked []string
	source := MemberDevices{Lookup: func(_ context.Context, ids []string) map[string]discovery.WorkerSnapshot {
		checked = ids
		return nil
	}}
	view := makeRoster()
	view.checkDevices(context.Background(), source, 2, "")
	if len(checked) != 20 || checked[0] != "worker-0020" || view.DeviceTotal != 1000 || view.DevicePages != 50 {
		t.Fatalf("unexpected second page: %v (total %d, %d pages)", checked, view.DeviceTotal, view.DevicePages)
	}
	view = makeRoster()
	view.checkDevices(context.Background(), source, 50, "WORKER-0789")
	if len(checked) != 1 || checked[0] != "worker-0789" || view.DevicePage != 1 {
		t.Fatalf("unexpected filtered page: %v (page %d)", checked, view.DevicePage)
	}
}

func TestNetworkHealthKeepsMeshAndWireGuardObservationsSeparate(t *testing.T) {
	now := time.Now()
	last := now.Add(-time.Minute)
	device := memberDevice{Entry: enrollment.Entry{
		Request: enrollment.Request{Name: "Ash <Mac>"},
		Status:  enrollment.Status{IP: "10.77.0.11", GrantExpires: now.Add(-time.Hour).Unix()},
	}, Checked: true}
	view := networkView{Now: now, Health: NetworkHealth{Peers: map[string]wgservice.PeerHealth{
		device.Status.IP: {Checked: now, Handshake: &last, Recovering: true},
	}}}
	view.Approved = []memberDevice{device}
	response := httptest.NewRecorder()
	RenderDevicePage(response, 200, networkPage, view)
	for _, want := range []string{"Ash &lt;Mac&gt;", "Unreachable", "Retrying endpoint", "Expired", last.Format("02 Jan 15:04:05 MST")} {
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("missing %q in network report", want)
		}
	}
	view.Now = now.Add(2 * time.Minute)
	if r := view.Reading(device); r.Recovery != "Report stale" || r.Handshake != "Unavailable" {
		t.Fatalf("stale service report shown as current: %+v", r)
	}
}
