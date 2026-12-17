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
