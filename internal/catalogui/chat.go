package catalogui

import (
	"context"
	_ "embed"
	"net/http"

	"ai-inference-mesh/internal/cluster"
)

//go:embed chat.html
var chatHTML string

//go:embed stages.js
var stagesJS string

//go:embed chat.js
var chatJS string

type chatView struct {
	Models  []string
	Grafana string
	Empty   string
}

func chatModels(models []cluster.Model, grafana string) chatView {
	view := chatView{Grafana: grafana, Empty: "The requester needs an approved text model before you can send a message."}
	for _, model := range models {
		if model.Capability == "" {
			view.Models = append(view.Models, model.Alias)
		}
	}
	return view
}

// Pages mounts the catalog, coverage page and shared chat client.
func Pages(editor, status http.Handler, config AccessConfig) http.Handler {
	mux := http.NewServeMux()
	if editor != nil {
		mux.Handle("/catalog", editor)
	}
	mux.Handle("GET /catalog/status", status)
	mux.HandleFunc("GET /catalog/app.css", ServeAppCSS)
	mux.HandleFunc("GET /catalog/stages.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(stagesJS))
	})
	config = config.Normalized()
	mux.HandleFunc("GET /catalog/chat.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(chatJS))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This setting is selected by the local daemon operator.
		r = r.WithContext(context.WithValue(r.Context(), accessKey{}, config))
		mux.ServeHTTP(w, r)
	})
}
