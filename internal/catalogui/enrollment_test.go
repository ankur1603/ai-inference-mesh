package catalogui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestWorkerComputeDefaultsToHalfOfHost(t *testing.T) {
	resources, err := parseWorkerResources(modelMemoryOptions(16<<30), cpuOptions(11), url.Values{"disk": {"32768"}}, true)
	if err != nil || resources.WeightsMiB != 8192 || resources.CPUThreads != 5 || resources.DiskMiB != 32768 {
		t.Fatalf("unexpected default worker resources: %+v, %v", resources, err)
	}
}

func TestModelMemoryOptions(t *testing.T) {
	for _, test := range []struct {
		name           string
		totalGiB       uint64
		preset, custom string
		want           int64
		wantError      bool
	}{
		{name: "budget required", totalGiB: 16, wantError: true},
		{name: "storage-only mode cannot enroll", totalGiB: 16, preset: "storage", wantError: true},
		{name: "light", totalGiB: 18, preset: "light", want: 4608},
		{name: "more", totalGiB: 18, preset: "more", want: 9216},
		{name: "custom", totalGiB: 16, preset: "custom", custom: "850", want: 850},
		{name: "custom over detected memory", totalGiB: 16, preset: "custom", custom: "16385", wantError: true},
		{name: "unavailable memory detection", preset: "light", wantError: true},
		{name: "custom with unknown RAM", preset: "custom", custom: "850", want: 850},
		{name: "legacy weight input", totalGiB: 16, custom: "700", want: 700},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := modelMemoryOptions(test.totalGiB<<30).weightsMiB(test.preset, test.custom)
			if (err != nil) != test.wantError || got != test.want {
				t.Fatalf("weights = %d, err = %v; want %d, error = %t", got, err, test.want, test.wantError)
			}
		})
	}
}

func TestCPUThreadOptions(t *testing.T) {
	for _, test := range []struct {
		name           string
		available      int
		preset, custom string
		want           int
		wantError      bool
	}{
		{name: "default is half", available: 11, want: 5},
		{name: "explicit light", available: 11, preset: "light", want: 2},
		{name: "more compute", available: 11, preset: "more", want: 5},
		{name: "minimum of one", available: 1, preset: "light", want: 1},
		{name: "custom capacity", available: 11, preset: "custom", custom: "11", want: 11},
		{name: "preset ignores inactive custom field", available: 11, preset: "light", custom: "obsolete", want: 2},
		{name: "custom is required", available: 11, preset: "custom", wantError: true},
		{name: "custom cannot be zero", available: 11, preset: "custom", custom: "0", wantError: true},
		{name: "custom upper bound", available: 11, preset: "custom", custom: "12", wantError: true},
		{name: "legacy automatic", available: 11, custom: "0", want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := cpuOptions(test.available).threads(test.preset, test.custom)
			if (err != nil) != test.wantError || got != test.want {
				t.Fatalf("threads = %d, err = %v; want %d, error = %t", got, err, test.want, test.wantError)
			}
		})
	}
}

func TestEnrollmentJoinLinkFillsTrustedClusterID(t *testing.T) {
	id := strings.Repeat("a1", 32)
	for _, test := range []struct {
		name, query, configured, want string
	}{
		{name: "join link", query: id, want: id},
		{name: "manual entry"},
		{name: "invalid link", query: "<bad>"},
		{name: "configured cluster", query: strings.Repeat("b1", 32), configured: id, want: id},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler, stop, err := EnrollmentJoin(context.Background(), t.TempDir(), test.configured, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)
			request := httptest.NewRequest(http.MethodGet, "/enroll", nil)
			query := request.URL.Query()
			query.Set("cluster_id", test.query)
			request.URL.RawQuery = query.Encode()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("join link returned %d", response.Code)
			}
			if test.want == "" {
				if !strings.Contains(body, `id="cluster-id" name="cluster_id"`) {
					t.Fatal("manual trusted cluster ID entry is missing")
				}
			} else {
				if !strings.Contains(body, `type="hidden" name="cluster_id" value="`+test.want+`"`) {
					t.Fatal("the join form did not carry the trusted cluster ID")
				}
				if strings.Contains(body, `id="cluster-id" name="cluster_id"`) {
					t.Fatal("the join link still requires entering the ID")
				}
			}
		})
	}
}

func TestEnrollmentShowsBudgetsAndRequiresComputeChoice(t *testing.T) {
	handler, stop, err := EnrollmentJoin(context.Background(), t.TempDir(), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/enroll", nil))
	body := response.Body.String()
	for _, want := range []string{
		`<h2 id="resource-heading">Share compute and disk</h2>`,
		`name="memory_preset" value="custom"`,
		`name="disk"`,
		`name="cpu_preset"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("join form is missing %q", want)
		}
	}
	if strings.Contains(body, `<summary>Share compute and disk</summary>`) ||
		strings.Contains(body, `name="memory_preset" value="storage"`) {
		t.Fatal("the form hides the budgets or offers requester-only mode")
	}
}

func TestInstalledGrantExplainsWaitingForOwner(t *testing.T) {
	for _, opts := range []struct {
		name                                            string
		waiting, running, addressMissing, expired, want bool
	}{
		{"owner unavailable after grant install", true, true, false, false, true},
		{"missing tunnel address", true, true, true, false, false},
		{"stopped tunnel", true, false, false, false, false},
		{"expired invite", true, true, false, true, false},
		{"other error", false, true, false, false, false},
	} {
		t.Run(opts.name, func(t *testing.T) {
			v := enrollmentView{Status: "Connecting to the mesh", Error: "original error", CanJoin: opts.expired,
				Tunnel: tunnelSetupView{Bootstrap: true, Running: opts.running, AddressMissing: opts.addressMissing}}
			describeInstalledGrant(&v, opts.waiting)
			if opts.want {
				if v.Status != "WireGuard grant installed" || v.ActionBy != "Mesh owner" || !strings.Contains(v.NextStep, "Waiting for the mesh owner") || !v.Waiting || v.Error != "" {
					t.Fatalf("incorrect waiting state: %+v", v)
				}
			} else if v.Status != "Connecting to the mesh" || v.Error != "original error" {
				t.Fatalf("unexpected grant status: %+v", v)
			}
		})
	}
}
