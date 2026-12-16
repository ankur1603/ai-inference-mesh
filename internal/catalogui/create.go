package catalogui

import (
	_ "embed"
	"html/template"
	"net/http"
	"runtime"

	"ai-inference-mesh/internal/hostinfo"
)

//go:embed create.html
var createHTML string

var createPage = template.Must(ParseDevicePage(template.New("create"), createHTML))

type CreateView struct {
	Token, Error, Name, Mode, IP, Disk        string
	Saved, Starting, Joined, Compute, Managed bool
	DetectedIP                                string
	PeerIPError                               bool
	LightMemory                               string
	LightThreads                              int
}

func OwnerComputeBudgets() (memoryMiB int64, threads int) {
	return modelMemoryOptions(hostinfo.PhysicalMemory()).Light, cpuOptions(runtime.NumCPU()).Light
}

func RenderCreate(w http.ResponseWriter, status int, view CreateView) {
	weights, threads := OwnerComputeBudgets()
	if weights > 0 {
		view.LightMemory = memorySize(weights)
	}
	view.LightThreads = threads
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.WriteHeader(status)
	_ = createPage.Execute(w, view)
}
