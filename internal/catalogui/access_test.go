package catalogui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-inference-mesh/internal/cluster"
)

func TestAccessListsConfiguredServicesAndTextAliases(t *testing.T) {
	pages := Pages(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		view := statusView{
			Access: accessInfo(r.Context(), r.Host),
			Chat: chatModels([]cluster.Model{{Alias: "qwen"}, {Alias: "speech-only", Capability: "speech"}},
				accessConfig(r.Context()).Grafana),
		}
		if err := statusPage.Execute(w, view); err != nil {
			t.Fatal(err)
		}
	}), AccessConfig{
		Grafana:    "http://127.0.0.1:3000/",
		Prometheus: "http://127.0.0.1:9090",
		Metrics:    "http://127.0.0.1:9091",
		Tempo:      "http://secret@example.test",
	})
	response := httptest.NewRecorder()
	pages.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8085/catalog/status", nil))
	body := response.Body.String()
	for _, value := range []string{"http://127.0.0.1:8085/v1", "/d/mlx-mesh/mlx-mesh",
		"http://127.0.0.1:9090/targets", "http://127.0.0.1:9091/metrics", `value="qwen"`, "/catalog/chat.js"} {
		if !strings.Contains(body, value) {
			t.Fatalf("page is missing %q", value)
		}
	}
	if strings.Contains(body, "secret") || strings.Contains(body, "speech-only") {
		t.Fatal("page included a credentialed URL or a speech-only model in the chat picker")
	}
}
