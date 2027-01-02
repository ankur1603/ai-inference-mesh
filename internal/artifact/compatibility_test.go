package artifact

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"ai-inference-mesh/internal/placement"
)

func TestInspectHubMetadataOnly(t *testing.T) {
	old := client.Transport
	defer func() { client.Transport = old }()
	sha := strings.Repeat("a", 40)
	denseHeader := `{"model.layers.0.weight":{"dtype":"U8","shape":[2],"data_offsets":[0,2]},"model.layers.1.weight":{"dtype":"U8","shape":[2],"data_offsets":[2,4]}}`

	for _, tc := range []struct {
		name, config string
		calls        int
	}{
		{"gguf", "", 1},
		{"hybrid", `{"model_type":"qwen3_5","quantization":{"bits":4,"group_size":64},"text_config":{"num_hidden_layers":64,"max_position_embeddings":262144}}`, 2},
		{"preview", `{"model_type":"qwen3_5","text_config":{"model_type":"qwen3_5_text","num_hidden_layers":2,"hidden_size":128,"max_position_embeddings":262144,"tie_word_embeddings":false,"layer_types":["linear_attention","full_attention"],"full_attention_interval":2,"num_key_value_heads":1,"head_dim":64,"linear_num_key_heads":1,"linear_num_value_heads":2,"linear_key_head_dim":32,"linear_value_head_dim":32,"linear_conv_kernel_dim":4}}`, 5},
		{"custom", `{"model_type":"qwen3","model_file":"code.py"}`, 2},
		{"dense", `{"model_type":"qwen3","num_hidden_layers":2,"max_position_embeddings":128,"num_attention_heads":2,"head_dim":64}`, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := denseHeader
			if tc.name == "preview" {
				header = strings.ReplaceAll(header, "model.layers.", "language_model.model.layers.")
				header = strings.TrimSuffix(header, "}") + `,"vision_tower.blocks.0.weight":{"dtype":"U8","shape":[1],"data_offsets":[4,5]}}`
			}
			payload := 4
			if tc.name == "preview" {
				payload++
			}
			size := len(header) + 8 + payload
			calls := 0
			client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				h := http.Header{}
				status := 200
				var body string
				switch req.URL.Path {
				case "/api/models/scope/test/revision/main", "/api/models/scope/test/revision/" + sha:
					file := "model.safetensors"
					if tc.name == "gguf" {
						file = "test.Q4_K_M.gguf"
					}
					body = fmt.Sprintf(`{"sha":%q,"siblings":[{"rfilename":"config.json"},{"rfilename":"tokenizer.json"},{"rfilename":%q,"size":%d,"lfs":{"sha256":%q}}]}`, sha, file, size, strings.Repeat("b", 64))
				case "/scope/test/resolve/" + sha + "/config.json":
					body = tc.config
				case "/scope/test/resolve/" + sha + "/tokenizer.json":
					body = "{}"
				case "/scope/test/resolve/" + sha + "/model.safetensors":
					status = 206
					span := req.Header.Get("Range")
					switch span {
					case "bytes=0-7":
						body = string(binary.LittleEndian.AppendUint64(nil, uint64(len(header))))
					case fmt.Sprintf("bytes=8-%d", size-payload-1):
						body = header
					default:
						t.Fatalf("unexpected payload request %s", span)
					}
					h.Set("Content-Range", fmt.Sprintf("bytes %s/%d", strings.TrimPrefix(span, "bytes="), size))
				default:
					t.Fatalf("unexpected request %s", req.URL)
				}
				return &http.Response{StatusCode: status, Header: h, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			r, err := InspectHub(context.Background(), "scope/test", "main", 2)
			if err != nil || calls != tc.calls || r.Revision != sha {
				t.Fatalf("calls=%d report=%+v err=%v", calls, r, err)
			}
			if tc.name == "dense" {
				fit, err := CheckFullContext(t.Context(), "scope/test", sha, nil, 2, 0, 16)
				if err != nil || !fit.Model.Compatible || fit.Model.WorkerContext != 128 || len(fit.Route) != 0 || fit.ReferenceWorkers != 2 {
					t.Fatalf("waiting model fit: %+v, %v", fit, err)
				}
				offers := make([]placement.Offer, 2)
				for i := range offers {
					offers[i] = placement.Offer{Host: fmt.Sprintf("%032x", i+1), Memory: 1 << 30, Weights: 1 << 30, Disk: 1 << 30,
						RuntimeProfile: placement.RuntimeProfile{Runtime: "mlx", Version: 1}, FullContextSessions: 2}
				}
				fit, err = CheckFullContext(t.Context(), "scope/test", sha, offers, 2, 2, 16)
				if err != nil || len(fit.Route) != 2 || fit.RouteWorkers != 2 || fit.ReferenceWorkers != 2 || len(fit.Cuts) != 1 {
					t.Fatalf("full-context model did not fit: %+v, %v", fit, err)
				}
				legacy, err := PlanHubLayout(t.Context(), "scope/test", sha, 2, HubRangeVersion, fit.Cuts)
				if err != nil {
					t.Fatal(err)
				}
				_, oldDigest, _ := legacy.Bundle()
				_, fullDigest, _ := fit.Plan.Bundle()
				_, reconstructed, _ := legacy.WithFullContext(128, 2).Bundle()
				if fullDigest == oldDigest || fullDigest != reconstructed {
					t.Fatal("the full-context route identity is not isolated from the legacy route")
				}
				offers[1].FullContextSessions = 1
				fit, err = CheckFullContext(t.Context(), "scope/test", sha, offers, 2, 0, 16)
				if err != nil || len(fit.Route) != 0 || fit.EligibleWorkers != 1 {
					t.Fatalf("worker unable to serve the workload was counted: %+v, %v", fit, err)
				}
			}

			if tc.name == "preview" {
				if !r.Compatible || r.Adapter != "hybrid_text_v1" || r.WorkerContext != 4096 || len(r.Stages) != 2 || r.Stages[0].KV != 0 || r.Stages[0].Recurrent != 9728 || r.Stages[1].Recurrent != 0 || r.Stages[1].KV != 2097152 || r.Stages[1].Memory == 0 || r.Stages[0].Weights+r.Stages[1].Weights != 4 {
					t.Fatalf("invalid text-only preview %+v", r)
				}
				calls = 0
				if _, err := PlanHub(context.Background(), "scope/test", "main", 2); err == nil || calls != 2 {
					t.Fatalf("inspection bypassed placement gate: %v calls=%d", err, calls)
				}
				large, err := InspectHubContext(t.Context(), "scope/test", sha, 2, 16384)
				if err != nil || large.WorkerContext != 16384 || large.Stages[0].Recurrent != r.Stages[0].Recurrent || large.Stages[1].KV != 4*r.Stages[1].KV {
					t.Fatalf("incorrect long context estimate: %+v, %v", large, err)
				}
				offers := []placement.Offer{
					{Host: strings.Repeat("01", 16), Memory: 1 << 30, Weights: 1 << 28, Disk: 1 << 30, HybridText: true},
					{Host: strings.Repeat("02", 16), Memory: 1 << 30, Weights: 1 << 28, Disk: 1 << 30},
				}
				if _, _, err := AutoHub(t.Context(), "scope/test", "main", offers); err == nil || !strings.Contains(err.Error(), "hybrid-capable") {
					t.Fatalf("legacy host counted: %v", err)
				}
				offers[1].HybridText = true
				planned, cuts, err := AutoHub(t.Context(), "scope/test", "main", offers)
				if err != nil {
					t.Fatal(err)
				}
				rebuilt, err := PlanHubLayout(t.Context(), "scope/test", sha, 2, HubRangeVersion, cuts)
				if err != nil {
					t.Fatal(err)
				}
				_, digest, _ := planned.Bundle()
				_, other, _ := rebuilt.Bundle()
				if digest != other || planned.StateBytes(0, 2) != 9728+2097152 {
					t.Fatal("worker plan or memory accounting differs")
				}
				for rank, stage := range planned.Stages {
					if err := planned.ValidateSelection(rank); err != nil {
						t.Fatal(err)
					}
					for name := range stage.Tensors {
						if !strings.HasPrefix(name, "language_model.model.layers.") {
							t.Fatalf("unexpected tensor %s", name)
						}
					}
				}
				planned.Adaptive = true
				if planned.ValidateSelection(0) == nil {
					t.Fatal("allowed mixed-shard fallback")
				}
				return
			}
			if tc.name == "dense" {
				if !r.Compatible || len(r.Stages) != 2 || r.Stages[1].Weights != 2 || r.Stages[1].KV == 0 {
					t.Fatalf("bad plan %+v", r)
				}
			} else if r.Compatible || r.Reason == "" {
				t.Fatalf("accepted unsupported model %+v", r)
			}
			if tc.name == "hybrid" && (r.Layers != 64 || r.Bits != 4 || r.Context != 262144) {
				t.Fatalf("bad hybrid metadata %+v", r)
			}
		})
	}
}
