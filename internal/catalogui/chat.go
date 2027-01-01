package catalogui

import (
	"context"
	_ "embed"
	"net/http"
	"os"
	"strings"
)

//go:embed chat.html
var chatHTML string

//go:embed stages.js
var stagesJS string

//go:embed chat.js
var chatJS string

type chatView struct {
	Selected  string
	Models    []string
	Grafana   string
	Empty     string
	WebSearch bool
}

// Pages mounts the catalog, coverage page and shared chat client.
func Pages(editor, status http.Handler, config AccessConfig) http.Handler {
	mux := http.NewServeMux()
	if editor != nil {
		mux.Handle("/catalog", editor)
		mux.Handle("GET /catalog/placement", editor)
	}
	mux.Handle("GET /catalog/status", status)
	mux.HandleFunc("GET /catalog/app.css", ServeAppCSS)
	mux.HandleFunc("GET /catalog/theme.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(themeJS))
	})
	mux.HandleFunc("GET /catalog/stages.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(stagesJS))
	})
	config = config.Normalized()
	if key := strings.TrimSpace(os.Getenv("BRAVE_SEARCH_API_KEY")); key != "" {
		config.webSearch = true
		mux.Handle("POST /catalog/chat/search", chatSearchHandler(newBraveSearch(key).search))
	}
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
