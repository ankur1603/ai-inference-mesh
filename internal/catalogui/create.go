package catalogui

import (
	_ "embed"
	"html/template"
	"net/http"
	"net/url"
	"runtime"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/hostinfo"
	"ai-inference-mesh/internal/ownerkey"
)

//go:embed create.html
var createHTML string

//go:embed create.js
var createJS string

var createPage = template.Must(ParseDevicePage(template.New("create").Funcs(template.FuncMap{"memorySize": memorySize}), createHTML+workerResourcesHTML))

type CreateView struct {
	Navigation                                                      Navigation
	ManagedTunnel, CanManageTunnel                                  bool
	TunnelBound, GrantExpired                                       bool
	GrantExpiry                                                     string
	GrantDays, MaxGrantDays, EnrollmentPort                         int
	GrantPolicySaved, EnrollmentPortSaved, PublicDirectorySaved     bool
	Token, Error, Name, Mode, IP, WireGuardIP                       string
	Saved, Starting, Joined, Managed, ResourceSaved, DirectorySaved bool
	DetectedIP                                                      string
	PeerIPError                                                     bool
	WireGuard                                                       bool
	PublicDirectoryURL                                              string
	Directory                                                       cluster.WireGuardDirectory
	Resources                                                       resourceView
}

func (v *CreateView) SetResources(resources enrollment.WorkerResources) {
	v.Resources = resourceView{WorkerResources: resources, OptionalCompute: true, Compute: resources.WeightsMiB > 0}
}

func (v *CreateView) ReadResources(form url.Values) (enrollment.WorkerResources, error) {
	v.Resources = resourceView{Runtimes: v.Resources.Runtimes, OptionalCompute: true, Compute: form.Get("compute") == "on",
		MemoryPreset: form.Get("memory_preset"), CPUPreset: form.Get("cpu_preset"), DiskInput: form.Get("disk"),
		WeightsInput: form.Get("weights"), CPUInput: form.Get("cpu_threads")}
	resources, err := parseWorkerResources(modelMemoryOptions(hostinfo.PhysicalMemory()), cpuOptions(runtime.NumCPU()), form, v.Resources.Compute, true)
	if err == nil && v.Resources.Compute {
		resources.Runtime, err = v.Resources.Runtimes.preference(form.Get("runtime"))
	}
	v.Resources.WorkerResources = resources
	return resources, err
}

func ServeCreateScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(createJS))
}

func RenderCreate(w http.ResponseWriter, status int, view CreateView) {
	view.CanManageTunnel = ownerkey.Available
	view.Resources.Memory = modelMemoryOptions(hostinfo.PhysicalMemory())
	view.Resources.CPU = cpuOptions(runtime.NumCPU())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", devicePageCSP+" 'self'")
	w.WriteHeader(status)
	_ = createPage.Execute(w, view)
}
