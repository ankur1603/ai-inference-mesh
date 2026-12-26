package catalogui

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"
)

//go:embed shell.html
var shellHTML string

//go:embed app.css
var appCSS string

const deviceShell = `{{define "device-shell"}}
<a class="skip-link" href="#main">Skip to content</a>
<header class="app-shell"><div class="shell-inner">
  <a class="brand" href="/"><span class="brand-mark" aria-hidden="true">M</span>AI Inference Mesh</a>
  <a href="/terms">Terms and usage</a>
</div></header>
{{end}}
{{define "terms-note"}}
<p class="hint"><a href="/terms" target="_blank" rel="noopener">Read the license and acceptable use policy</a> (opens in a new tab).</p>
{{end}}`

// ParseDevicePage includes the styles inline for standalone enrollment and join listeners.
func ParseDevicePage(t *template.Template, html string) (*template.Template, error) {
	return t.Parse(html + deviceShell + `{{define "device-styles"}}<style>` + appCSS + `</style>{{end}}`)
}

type navigationView struct {
	Home, Cluster, ClusterURL, Page, Grafana string
	CanEdit                                  bool
}

func navigation(ctx context.Context, cluster, page string, canEdit bool) navigationView {
	config := accessConfig(ctx)
	home, clusterURL := "/", "/cluster"
	if config.Setup != "" {
		home = config.Setup + "/"
		clusterURL = config.ClusterURL
	}
	return navigationView{Home: home, Cluster: cluster, ClusterURL: clusterURL, Page: page, CanEdit: canEdit, Grafana: config.Grafana}
}

// ServeAppCSS serves the stylesheet also used by the local setup portal.
func ServeAppCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(appCSS))
}
