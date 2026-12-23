package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
)

func TestStartupJobsPreserveExecutableAndArguments(t *testing.T) {
	job := startupJob{label: "org.ai-inference-mesh.startup.test", mesh: "/Applications/Mesh & Test/mesh",
		workdir: "/Users/mesh/Work Space", data: "/Users/mesh/Logs", args: []string{"portal", "-dir", "/Users/mesh/Model $ State"}}
	mac := string(job.launchAgent())
	if !strings.Contains(mac, "Mesh &amp; Test/mesh") || !strings.Contains(mac, "<string>/Users/mesh/Model $ State</string>") {
		t.Fatalf("lost native launch agent arguments: %s", mac)
	}
	linux := string(job.systemdUnit())
	if !strings.Contains(linux, `ExecStart=:"/Applications/Mesh & Test/mesh" "portal" "-dir" "/Users/mesh/Model $ State"`) {
		t.Fatalf("lost systemd command arguments: %s", linux)
	}
	if persistentStartupPath(os.TempDir()) {
		t.Fatal("accepted an OS temporary directory for persistent startup")
	}
}

func TestSavedOwnerWaitsForTheWireGuardAddress(t *testing.T) {
	const absent = "10.253.254.252"
	if ipCanBind(net.ParseIP(absent)) {
		t.Skip("test tunnel address is already present")
	}
	portal := &devicePortal{ctx: context.Background(), dir: t.TempDir(), owner: &ownerSettings{IP: absent, WireGuard: true}}
	portal.startOwner()
	if !portal.waitingForTunnel || portal.starting || portal.done != nil || portal.startError != "" {
		t.Fatal("the owner must wait for WireGuard before launching the worker")
	}
	if got := portal.homeView().State; got != "Waiting for WireGuard" {
		t.Fatalf("portal reported %q while waiting for the tunnel", got)
	}
}
