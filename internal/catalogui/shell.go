package catalogui

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"
)

//go:embed shell.html
var shellTemplate string

var shellHTML = shellTemplate + `{{define "theme-picker"}}` + themePicker + `{{end}}`

//go:embed app.css
var appCSS string

//go:embed theme.js
var themeJS string

var themeSource = themeScriptSource()

func themeScriptSource() string {
	sum := sha256.Sum256([]byte(themeJS))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

const themePicker = `<label class="theme-picker">Theme<select aria-label="Theme" data-theme-picker><option value="system">System</option><option value="light">Light</option><option value="dark">Dark</option></select></label>`

const termsNote = `{{define "terms-note"}}
<p class="hint"><a href="/terms" target="_blank" rel="noopener">Read the license and acceptable use policy</a> (opens in a new tab).</p>
{{end}}`

// ParseDevicePage includes the styles inline for standalone enrollment and join listeners.
func ParseDevicePage(t *template.Template, html string) (*template.Template, error) {
	return t.Parse(html + shellHTML + termsNote + `{{define "device-styles"}}<style>` + appCSS + `</style><script>` + themeJS + `</script>{{end}}`)
}

// Navigation is shared by the device portal and its cluster pages.
type Navigation struct {
	Home, Cluster, ClusterURL, Page, Grafana string
	Connected, CanEdit                       bool
}

func (n Navigation) HomeURL() string {
	if n.Home != "" {
		return n.Home
	}
	return "/"
}

type portalNavigationKey struct{}

// WithPortalNavigation records which cluster destinations the device serves.
func WithPortalNavigation(ctx context.Context, connected, canEdit bool) context.Context {
	return context.WithValue(ctx, portalNavigationKey{}, Navigation{Connected: connected, CanEdit: canEdit})
}

func PortalNavigation(ctx context.Context, page string) Navigation {
	n, _ := ctx.Value(portalNavigationKey{}).(Navigation)
	n.Page = page
	return n
}

// ClusterNavigation builds navigation for pages served by a cluster catalog.
func ClusterNavigation(ctx context.Context, cluster, page string, canEdit bool) Navigation {
	config := accessConfig(ctx)
	home, clusterURL := "/", "/cluster"
	if config.Setup != "" {
		home = config.Setup + "/"
		clusterURL = config.ClusterURL
	}
	return Navigation{Home: home, Cluster: cluster, ClusterURL: clusterURL, Page: page,
		Connected: true, CanEdit: canEdit, Grafana: config.Grafana}
}

// ServeAppCSS serves the stylesheet also used by the local setup portal.
func ServeAppCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(appCSS))
}

var devicePageCSP = "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; script-src " + themeSource

// RenderDevicePage writes a portal page with the policy for its embedded theme assets.
func RenderDevicePage(w http.ResponseWriter, code int, page *template.Template, view any) {
	var body bytes.Buffer
	if err := page.Execute(&body, view); err != nil {
		http.Error(w, "Could not render Mesh page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if w.Header().Get("Content-Security-Policy") == "" {
		w.Header().Set("Content-Security-Policy", devicePageCSP)
	}
	w.WriteHeader(code)
	_, _ = w.Write(body.Bytes())
}
