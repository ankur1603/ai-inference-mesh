package artifact

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"ai-inference-mesh/internal/placement"
)

func modelHost(id, runtime string) placement.Offer {
	o := placement.Offer{Host: strings.Repeat(id, 16), Memory: 8 << 30, Disk: 16 << 30, Weights: 185 << 20}
	o.RuntimeProfile = placement.RuntimeProfile{Version: 1, Runtime: runtime, OS: "darwin"}
	if o.MiddleOnly() {
		o.OS = "windows"
		o.Weights = 4 << 30
	}
	return o
}

func TestVariantRelations(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	sha := strings.Repeat("a", 40)
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/models" || req.URL.Query().Get("filter") != "base_model:quantized:org/base" {
			t.Fatalf("bad request %v", req.URL)
		}
		raw := fmt.Sprintf(`[
 {"id":"org/unrelated","sha":%[1]q,"tags":["base_model:finetune:org/base"]},
 {"id":"third/gguf","sha":%[1]q,"tags":["base_model:quantized:org/base"],"siblings":[{"rfilename":"weights.gguf"}]},
 {"id":"bad/sha","sha":"main","tags":["base_model:quantized:org/base"]},
 {"id":"publisher/native","sha":%[1]q,"tags":["mlx","base_model:quantized:org/base"],"siblings":[{"rfilename":"model.safetensors"}]}
 ]`, sha)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})
	result, err := PublishedVariants(t.Context(), "org/base")
	if err != nil || len(result) != 2 || result[0].Repo != "publisher/native" || result[1].Format != "GGUF" {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestRuntimeRoutes(t *testing.T) {
	p := HubPlan{native: true, Version: HubRangeVersion, KVBytesPerLayer: 1 << 20, Layers: 6, Stages: []HubStage{
		{Rank: 0, Start: 0, End: 3, Role: "ingress", Tensors: map[string]string{}},
		{Rank: 1, Start: 3, End: 6, Role: "egress", Tensors: map[string]string{}},
	}}
	const size = 80 << 20
	p.Shards = []File{{Name: "model.safetensors", Size: 6*size + 4096}}
	for i := range 6 {
		start := int64(4096 + i*size)
		p.addTensor(i/3, fmt.Sprintf("model.layers.%d.weight", i), p.Shards[0].Name, hubTensor{DType: "U8", Shape: []int64{size}, Offsets: []int64{start, start + size}})
	}
	mac := modelHost("01", "mlx")
	win := modelHost("02", "llama.cpp")
	other := modelHost("03", "mlx")
	offers := []placement.Offer{mac, win, other}
	a, cuts, err := placeHub(p, offers)
	if err != nil || len(a.hosts) != 3 || !a.hosts[1].MiddleOnly() || a.hosts[0].MiddleOnly() || a.hosts[2].MiddleOnly() {
		t.Fatalf("route %+v %v", a.hosts, err)
	}
	slices.Reverse(offers)
	b, again, err := placeHub(p, offers)
	if err != nil || !slices.Equal(cuts, again) || !slices.Equal(a.hosts, b.hosts) {
		t.Fatal("order changed placement")
	}
	if _, _, err := placeHub(p, []placement.Offer{mac, win}); err == nil {
		t.Fatal("single slot double booked")
	}
	mac.DualEndpoint = true
	mac.Weights *= 2
	if _, _, err := placeHub(p, []placement.Offer{mac, win}); err != nil {
		t.Fatal(err)
	}
	win.Memory = 1 << 30
	if _, _, err := placeHub(p, []placement.Offer{mac, win}); err == nil {
		t.Fatal("native expansion ignored")
	}
	win.Memory = 8 << 30
	win.Download = 1
	if _, _, err := placeHub(p, []placement.Offer{mac, win}); err == nil {
		t.Fatal("network limit ignored")
	}
	win.Download = 0
	p.native = false
	if _, _, err := placeHub(p, []placement.Offer{mac, win}); err == nil {
		t.Fatal("unsupported architecture accepted")
	}

	mac, other = modelHost("01", "mlx"), modelHost("03", "mlx")
	mac.Memory, other.Memory = 650<<20, 650<<20
	mac.Weights, other.Weights = 300<<20, 300<<20
	p.native = true
	model := HubInspection{WorkerContext: placement.ContextTokens, Context: 32768}
	workload := FitWorkload{Context: 32768, Sessions: 8}
	sized, err := workload.apply(p, &model)
	if err != nil || sized.StateBytes(0, 3) != 192<<20 || p.StateBytes(0, 3) != 3<<20 {
		t.Fatalf("unexpected workload sizing: %v", err)
	}
	if _, _, err := placeHub(p, []placement.Offer{mac, other}); err != nil {
		t.Fatalf("baseline does not fit: %v", err)
	}
	if _, _, err := placeHub(sized, []placement.Offer{mac, other}); err == nil {
		t.Fatal("preview exceeded a worker memory budget")
	}
	third := other
	third.Host = strings.Repeat("04", 16)
	if _, cuts, err := placeHub(sized, []placement.Offer{mac, other, third}); err != nil || len(cuts) != 2 {
		t.Fatalf("expected three stages for preview workload, got %v: %v", cuts, err)
	}
}

func TestNativeEndpointRoutes(t *testing.T) {
	p := HubPlan{native: true, nativeEndpoints: true, Version: HubRangeVersion, KVBytesPerLayer: 1 << 20,
		Layers: 6, Stages: []HubStage{
			{Rank: 0, Start: 0, End: 3, Role: "ingress", Tensors: map[string]string{}},
			{Rank: 1, Start: 3, End: 6, Role: "egress", Tensors: map[string]string{}},
		}}
	const size = 60 << 20
	p.Shards = []File{{Name: "model.safetensors", Size: 6*size + 4096}}
	for i := range 6 {
		start := int64(4096 + i*size)
		p.addTensor(i/3, fmt.Sprintf("model.layers.%d.weight", i), p.Shards[0].Name,
			hubTensor{DType: "U8", Shape: []int64{size}, Offsets: []int64{start, start + size}})
	}
	first, last := modelHost("11", "llama.cpp"), modelHost("12", "llama.cpp")
	first.NativeEndpoints, last.NativeEndpoints = true, true
	route, _, err := placeHub(p, []placement.Offer{first, last})
	if err != nil || len(route.hosts) != 2 || route.hosts[0].MiddleOnly() || route.hosts[1].MiddleOnly() {
		t.Fatalf("two Windows endpoints: %v, %v", route.hosts, err)
	}
	route, _, err = placeHub(p, []placement.Offer{first, modelHost("13", "mlx")})
	if err != nil || len(route.hosts) != 2 {
		t.Fatalf("mixed endpoints: %v, %v", route.hosts, err)
	}
	weak := modelHost("13", "mlx")
	weak.Weights = 1
	route, _, err = placeHub(p, []placement.Offer{weak, first, last})
	if err != nil || len(route.hosts) != 2 || route.hosts[0].Host == weak.Host || route.hosts[1].Host == weak.Host {
		t.Fatalf("native endpoints must remain eligible when an undersized MLX worker is present: %v, %v", route.hosts, err)
	}
	middle := modelHost("14", "llama.cpp")
	first.Disk, last.Disk, middle.Disk = 2250<<20, 2250<<20, 2250<<20
	route, _, err = placeHub(p, []placement.Offer{middle, first, last})
	if err != nil || len(route.hosts) != 3 || route.hosts[1].Host != middle.Host {
		t.Fatalf("three Windows ranks with a legacy middle worker: %v, %v", route.hosts, err)
	}
	p.nativeEndpoints = false
	if _, _, err := placeHub(p, []placement.Offer{first, middle, last}); err == nil {
		t.Fatal("unsupported checkpoint was assigned to native endpoints")
	}
}

func TestPublishedMixedLive(t *testing.T) {
	if os.Getenv("MESH_TEST_VARIANT_METADATA") != "1" {
		t.Skip("requires Hub metadata")
	}
	variants, err := PublishedVariants(t.Context(), "Qwen/Qwen3-0.6B")
	if err != nil || len(variants) == 0 {
		t.Fatalf("empty discovery: %v", err)
	}
	t.Logf("found %d published variants, first %+v", len(variants), variants[0])
	report, err := PreviewHub(t.Context(), "mlx-community/Qwen3-0.6B-4bit", "73e3e38d981303bc594367cd910ea6eb48349da8", []placement.Offer{modelHost("01", "mlx"), modelHost("02", "llama.cpp"), modelHost("03", "mlx")})
	if err != nil || len(report.Route) != 3 || report.Route[1].Runtime != "llama.cpp" {
		t.Fatalf("%+v err %v", report, err)
	}
	t.Logf("route %+v", report.Route)
}

func TestPublishedQuantization(t *testing.T) {
	for _, invalid := range []string{
		`{"quantization_config":{"quant_method":"awq"}}`,
		`{"quantization":{"bits":4,"group_size":64,"mode":"unknown"}}`,
		`{"quantization":{"bits":4,"group_size":9}}`,
	} {
		if publishedQuantization([]byte(invalid)) == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	for _, valid := range []string{`{}`, `{"quantization":{"bits":4,"group_size":64}}`, `{"quantization":{"bits":4,"group_size":32,"mode":"mxfp4"}}`} {
		if err := publishedQuantization([]byte(valid)); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
}

func TestVersionedNativeExclusions(t *testing.T) {
	win := modelHost("02", "llama.cpp")
	if !win.Valid() {
		t.Fatal("valid native capability rejected")
	}
	hybrid := HubPlan{Hybrid: &HybridLayout{Interval: 4}}
	if hybrid.exclusion(win) != "Requires hybrid MLX attention" {
		t.Fatal("Windows allowed on hybrid route")
	}
	win.HybridText = true
	if win.Valid() {
		t.Fatal("native profile unexpectedly allowed hybrid support")
	}
	win.HybridText = false
	win.Version = 99
	if win.Valid() {
		t.Fatal("unknown profile treated as legacy MLX")
	}
}

func TestFitWorkloadHybridCountsEachSession(t *testing.T) {
	plan := HubPlan{Hybrid: &HybridLayout{Interval: 4, Context: 262144, KVPerToken: 4096, Recurrent: 2 << 20}}
	model := HubInspection{WorkerContext: 4096, Context: 262144}
	workload := FitWorkload{Context: 131072, Sessions: 2}
	sized, err := workload.apply(plan, &model)
	if err != nil {
		t.Fatal(err)
	}
	want := int64(2) * (int64(2)*4096*131072 + int64(6)*(2<<20))
	if got := sized.StateBytes(0, 8); got != want {
		t.Fatalf("got %d hybrid state bytes, want %d", got, want)
	}
	if _, err := (FitWorkload{Context: 32768}).apply(plan, &HubInspection{Context: 16384, WorkerContext: 4096}); err == nil {
		t.Fatal("accepted a context beyond the checkpoint")
	}
}
