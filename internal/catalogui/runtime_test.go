package catalogui

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ai-inference-mesh/internal/enrollment"
)

func TestLocalRuntimeForms(t *testing.T) {
	options := RuntimeOptions{{Label: "Automatic"}, {Name: "mlx", Label: "MLX"}, {Name: "strata", Label: "Strata", Reason: "Missing adapter"}}
	handler, stop, err := EnrollmentJoinWithRuntimes(t.Context(), t.TempDir(), "", nil, nil, options)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	join := httptest.NewRecorder()
	handler.ServeHTTP(join, httptest.NewRequest("GET", "/enroll", nil))
	owner := httptest.NewRecorder()
	view := CreateView{Saved: true}
	view.SetResources(enrollment.WorkerResources{DiskMiB: 100, WeightsMiB: 10, Runtime: "mlx"})
	view.Resources.Runtimes = options
	RenderCreate(owner, 200, view)
	for _, page := range []*httptest.ResponseRecorder{owner, join} {
		body := page.Body.String()
		if !strings.Contains(body, `name="runtime" value="strata" disabled`) || !strings.Contains(body, "Missing adapter") {
			t.Fatal("missing disabled runtime or explanation")
		}
	}
	if !strings.Contains(owner.Body.String(), `name="runtime" value="mlx" checked`) || !strings.Contains(join.Body.String(), `name="runtime" value="" checked`) {
		t.Fatal("incorrect saved or default runtime")
	}
	j := joining{runtimes: options, memory: modelMemoryOptions(16 << 30)}
	form := url.Values{"compute": {"on"}, "disk": {"100"}, "memory_preset": {"custom"}, "weights": {"10"}, "cpu_preset": {"light"}}
	for _, name := range []string{"mlx", "auto", "strata", "made-up"} {
		form.Set("runtime", name)
		for _, parse := range []func(url.Values) (enrollment.WorkerResources, error){j.workerResources, view.ReadResources} {
			resources, err := parse(form)
			if (err == nil) != (name == "mlx" || name == "auto") || (name == "mlx" && resources.Runtime != name) {
				t.Fatalf("%s: %+v %v", name, resources, err)
			}
		}
	}
}
