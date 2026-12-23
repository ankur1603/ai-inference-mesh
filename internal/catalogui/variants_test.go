package catalogui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
)

func TestVariantPreviewIsReadOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "author")
	desc, err := cluster.Create(dir, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := editor{dir: dir, store: store, token: "local"}
	for _, tc := range []struct {
		action, query string
		status        int
	}{
		{"compare", "", 422}, {"discover", "x", 422}, {"preview", "", 200}, {"not-an-action", "", 400},
	} {
		form := url.Values{"action": {tc.action}, "token": {"local"}, "query": {tc.query}, "manifest": {"invalid"}, "alias": {"stay-empty"}}
		req := httptest.NewRequest("POST", "/catalog", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		e.save(w, req)
		if w.Code != tc.status {
			t.Fatalf("action %s got %d", tc.action, w.Code)
		}
		if tc.action == "preview" && (!strings.Contains(w.Body.String(), "Placement preview") || strings.Contains(w.Body.String(), "Approve this revision")) {
			t.Fatal("unexpected preview controls")
		}
	}
	cat, err := cluster.ReadCatalog(dir, desc)
	if err != nil || cat.Body.Revision != 1 || len(cat.Body.Models) != 0 {
		t.Fatal("preview changed catalog")
	}
}

func TestVariantTemplatePinsApproval(t *testing.T) {
	rev := strings.Repeat("a", 40)
	view := catalogView{Token: "secret", Searched: true, Variants: []artifact.Variant{{Repo: "org/test", Revision: rev}}, Previews: []comparison{{RoutePreview: artifact.RoutePreview{
		Model: artifact.HubInspection{Repo: "org/test", Revision: rev}, Route: []artifact.RouteStage{{Runtime: "llama.cpp", OS: "windows", Download: 1 << 30}}, Excluded: []string{"<untrusted>"},
	}}}}
	var buf bytes.Buffer
	if err := page.ExecuteTemplate(&buf, "variants", view); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"windows llama.cpp", "1.00 GiB", `name="revision" value="` + rev + `"`, `name="pick" value="org/test@` + rev + `"`, "&lt;untrusted&gt;"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestVariantSelectionRejectsMutableRevision(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/catalog", nil)
	r.PostForm = url.Values{"action": {"compare"}, "pick": {"org/test@main"}}
	if err := (editor{}).variants(r, &catalogView{}); err == nil {
		t.Fatal("accepted mutable variant")
	}
}
