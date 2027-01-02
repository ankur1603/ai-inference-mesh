package catalogui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDevicePagePreservesThemeScriptForContentSecurityPolicy(t *testing.T) {
	page := httptest.NewRecorder()
	RenderCreate(page, http.StatusOK, CreateView{})
	_, after, found := strings.Cut(page.Body.String(), "<script>")
	script, _, closed := strings.Cut(after, "</script>")
	if !found || !closed || script != themeJS {
		t.Fatal("the inline theme script changed during template rendering")
	}
	if !strings.Contains(page.Header().Get("Content-Security-Policy"), themeSource) {
		t.Fatal("the page policy is missing the theme script hash")
	}
}
