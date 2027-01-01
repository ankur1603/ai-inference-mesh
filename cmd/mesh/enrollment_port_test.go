package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestChangeEnrollmentPortPreservesOwnerSettings(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "test", enrollPort: 8094, discoveryPort: 41002}
	initial := ownerSettings{Name: "Saved mesh", IP: "127.0.0.1", Mode: "private",
		EnrollmentPort: 8094, DiscoveryPort: 41002, DiskMiB: 32768, WeightsMiB: 8192, Stopped: true}
	if err := writeOwnerSettings(d.author(), initial); err != nil {
		t.Fatal(err)
	}
	d.owner = &initial

	post := func(port string) *httptest.ResponseRecorder {
		form := url.Values{"token": {d.token}, "action": {"enrollment-port"}, "enrollment_port": {port}}
		request := httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		d.create(response, request)
		return response
	}
	for _, invalid := range []string{"0", "65536", "invalid", "41002"} {
		if response := post(invalid); response.Code != http.StatusUnprocessableEntity {
			t.Errorf("Invalid port %q returned %d", invalid, response.Code)
		}
	}
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port
	if response := post(strconv.Itoa(port)); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Occupied port returned %d", response.Code)
	}
	if *d.owner != initial {
		t.Fatal("A rejected port changed the owner settings")
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}

	if response := post(strconv.Itoa(port)); response.Code != http.StatusSeeOther {
		t.Fatalf("Updating to a free port returned %d: %s", response.Code, response.Body.String())
	}
	want := initial
	want.EnrollmentPort = port
	saved, err := readOwnerSettings(d.author())
	if err != nil || saved == nil || *saved != want || *d.owner != want {
		t.Fatalf("Saved settings = %+v, current = %+v, error = %v", saved, d.owner, err)
	}
	if d.starting || d.members != nil {
		t.Fatal("Changing the port unexpectedly started a stopped mesh")
	}
}
