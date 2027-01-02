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
	e := editor{dir: dir, store: store, token: "local", pending: &pendingModelStore{path: filepath.Join(dir, "pending-models.json")}}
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
		if tc.action == "preview" && (!strings.Contains(w.Body.String(), "Model fit") || strings.Contains(w.Body.String(), "Approve this revision")) {
			t.Fatal("unexpected preview controls")
		}
	}
	cat, err := cluster.ReadCatalog(dir, desc)
	if err != nil || cat.Body.Revision != 1 || len(cat.Body.Models) != 0 {
		t.Fatal("preview changed catalog")
	}
}

func TestVariantTemplatePinsFullContextCheck(t *testing.T) {
	rev := strings.Repeat("a", 40)
	view := catalogView{Token: "secret", AddOpen: true, Searched: true, Variants: []artifact.Variant{{Repo: "org/test", Revision: rev}}, Previews: []comparison{{RoutePreview: artifact.RoutePreview{
		Model: artifact.HubInspection{Repo: "org/test", Revision: rev, Compatible: true}, Route: []artifact.RouteStage{{Runtime: "llama.cpp", OS: "windows", Download: 1 << 30}}, Excluded: []string{"<untrusted>"},
	}}}}
	var buf bytes.Buffer
	if err := page.Execute(&buf, view); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"windows llama.cpp", "1.00 GiB", "Check this revision at full context", `name="revision" value="` + rev + `"`, `name="pick" value="org/test@` + rev + `"`, "&lt;untrusted&gt;"} {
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

func TestFitPreviewSeparatesCurrentRouteFromFreshPlacement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "author")
	if _, err := cluster.Create(dir, "test", nil); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := editor{dir: dir, store: store, pending: &pendingModelStore{path: filepath.Join(dir, "pending-models.json")}}
	rev := strings.Repeat("a", 40)
	preview := artifact.RoutePreview{Model: artifact.HubInspection{Repo: "org/test", Revision: rev},
		Waiting: "no complete split fits"}
	for _, revision := range []uint64{1, 2} {
		snapshot := LivePlacementSnapshot{Revision: revision, Models: []LivePlacementModel{
			{Alias: "running-model", Repo: "org/test", Revision: rev, State: "Ready", Stages: 2, Redundancy: "Ready without backup"},
			{Alias: "other-revision", Repo: "org/test", Revision: strings.Repeat("b", 40)},
		}}
		req := httptest.NewRequest(http.MethodPost, "/catalog", nil)
		req = req.WithContext(WithLivePlacement(req.Context(), snapshot))
		w := httptest.NewRecorder()
		e.render(w, req, http.StatusOK, catalogView{AddOpen: true, Previews: []comparison{{RoutePreview: preview}}})
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, "Fresh placement") || !strings.Contains(body, "no complete split fits") ||
			strings.Contains(body, "running-model") != (revision == 1) || strings.Contains(body, "other-revision") {
			t.Fatalf("inconsistent placement comparison for report revision %d", revision)
		}
	}
}

func TestFitWorkloadAcceptsLargerContextAndRejectsInvalidInputs(t *testing.T) {
	workload, err := fitWorkload(&catalogView{FitContext: "131072", FitSessions: "2"})
	if err != nil || workload.Context != 131072 || workload.Sessions != 2 {
		t.Fatalf("got %+v, %v", workload, err)
	}
	for _, v := range []catalogView{
		{FitContext: "262145"}, {FitSessions: "9"}, {FitSessions: "0"}, {FitContext: "3.5"},
	} {
		if _, err := fitWorkload(&v); err == nil {
			t.Fatalf("accepted invalid context or session count: %+v", v)
		}
	}
}
