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

func ServeTerms(w http.ResponseWriter, _ *http.Request) {
	renderEnrollmentPage(w, http.StatusOK, termsPage, meshterms.Documents())
}
