package catalogui

import (
	_ "embed"
	"html/template"
	"net/http"

	"ai-inference-mesh/internal/meshterms"
)

//go:embed terms.html
var termsHTML string

var termsPage = template.Must(ParseDevicePage(template.New("terms"), termsHTML))

func ServeTerms(w http.ResponseWriter, r *http.Request) {
	view := struct {
		Navigation Navigation
		Documents  []meshterms.Document
	}{PortalNavigation(r.Context(), "Terms and usage"), meshterms.Documents()}
	RenderDevicePage(w, http.StatusOK, termsPage, view)
}
