package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
)

func TestOwnerCanSaveResourcesWhileClusterIsStopped(t *testing.T) {
	d := &devicePortal{ctx: t.Context(), dir: t.TempDir(), token: "test-token", owner: &ownerSettings{
		Name: "Owner cluster", Mode: "private", IP: "127.0.0.1", DiskMiB: 32768, Stopped: true,
	}}
	form := url.Values{
		"token": {d.token}, "action": {"resources"}, "compute": {"on"}, "disk": {"8192"},
		"memory_preset": {"custom"}, "weights": {"512"}, "cpu_preset": {"custom"}, "cpu_threads": {"1"},
	}
	request := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	d.create(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/create?resources=saved#resources" {
		t.Fatalf("save returned %d: %s", response.Code, response.Body)
	}
	raw, err := os.ReadFile(filepath.Join(d.author(), ownerSettingsFile))
	if err != nil {
		t.Fatal(err)
	}
	var saved ownerSettings
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.WeightsMiB != 512 || saved.CPUThreads != 1 || saved.DiskMiB != 8192 || !saved.Stopped || d.done != nil {
		t.Fatalf("wrong limits or lifecycle after saving resources: %+v", saved)
	}
	if saved.IP != "127.0.0.1" || saved.Name != "Owner cluster" {
		t.Fatalf("resource edit changed the cluster profile: %+v", saved)
	}
}

func TestWireGuardNetworkRequiresAnExplicitPrivateTunnelAddress(t *testing.T) {
	for _, address := range []string{"", "127.0.0.1", "203.0.113.10", "2001:db8::10"} {
		view := catalogui.CreateView{WireGuard: true, WireGuardIP: address, IP: "127.0.0.1", DetectedIP: "127.0.0.1"}
		if ip, err := selectedNetworkIP(view); ip != "" || err != errWireGuardIP {
			t.Errorf("WireGuard address %q resolved to %q with %v", address, ip, err)
		}
	}
}

func TestRunningMLXOwnerUpdatesCPUWithoutRestarting(t *testing.T) {
	control := &stageControl{cpu: 3, change: make(chan struct{}, 1)}
	d := &devicePortal{
		ctx: t.Context(), dir: t.TempDir(), token: "test-token",
		owner: &ownerSettings{Name: "Owner", Mode: "private", IP: "127.0.0.1", DiskMiB: 8192, WeightsMiB: 512, CPUThreads: 3},
		pages: joinedCatalog{control: control}, members: http.NotFoundHandler(),
		stopOwner: func() { t.Fatal("CPU-only update restarted the owner") },
	}
	form := url.Values{
		"token": {d.token}, "action": {"resources"}, "compute": {"on"}, "disk": {"8192"},
		"memory_preset": {"custom"}, "weights": {"512"}, "cpu_preset": {"custom"}, "cpu_threads": {"2"},
	}
	request := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	d.create(response, request)
	if response.Code != http.StatusSeeOther || control.cpuLimit() != 2 || d.owner.CPUThreads != 2 {
		t.Fatalf("CPU update returned HTTP %d, stage limit %d, saved settings %+v", response.Code, control.cpuLimit(), d.owner)
	}
	select {
	case <-control.change:
	default:
		t.Fatal("CPU update did not wake the stage supervisor")
	}
}

func TestLowerStageLimitDrainsOnlyTheExcessStage(t *testing.T) {
	active := make(map[discovery.Stage]*managedStage)
	for rank := range 3 {
		id := discovery.Stage{Model: "qwen", Bundle: strings.Repeat("ab", 32), Rank: rank}
		active[id] = &managedStage{prepared: provisionedStage{stage: id}, retire: make(chan struct{}),
			reg: peerstage.Registration{Drain: func() <-chan struct{} { return make(chan struct{}) }}}
	}
	supervisor := stageSupervisor{limit: 2, plan: provisioner{node: &discovery.Node{}}, active: active}
	supervisor.enforceStageLimit(t.Context())
	supervisor.enforceStageLimit(t.Context()) // An in-progress drain must count toward the reduction.
	for id, stage := range active {
		if stage.draining != (id.Rank == 2) {
			t.Errorf("stage %d draining = %t", id.Rank, stage.draining)
		}
	}
}
