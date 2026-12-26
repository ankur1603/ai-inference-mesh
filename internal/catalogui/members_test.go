package catalogui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/enrollment"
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
	renderEnrollmentPage(response, http.StatusOK, membersPage, view)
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
	}})
	response := httptest.NewRecorder()
	renderEnrollmentPage(response, http.StatusOK, membersPage, view)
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
		renderEnrollmentPage(response, 200, membersPage, view)
		body := response.Body.String()
		if !strings.Contains(body, "Refresh requests") || strings.Contains(body, "Approval appears") == pending || strings.Contains(body, `value="tunnel-approve"`) != pending {
			t.Fatal("wrong approval controls for", row.State)
		}
	}
}
