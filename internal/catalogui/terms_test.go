package catalogui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTermsPageShowsLicenseAndUsagePolicy(t *testing.T) {
	response := httptest.NewRecorder()
	ServeTerms(response, httptest.NewRequest(http.MethodGet, "/terms", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("expected terms page, got %d", response.Code)
	}
	page := response.Body.String()
	for _, expected := range []string{"Mesh personal-use license", "Uses that require written permission", "Mesh acceptable use policy", "Keep access authorized", "Models and bundled third-party software", "Stage workers process inference data", "without a license fee"} {
		if !strings.Contains(page, expected) {
			t.Errorf("terms page is missing %q", expected)
		}
	}
}
