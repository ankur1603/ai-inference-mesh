package catalogui

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
)

func TestFullContextApprovalWaitsAndPublishesOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "author")
	desc, err := cluster.Create(dir, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pending-models.json")
	e := editor{dir: dir, store: store, pending: &pendingModelStore{path: path}}
	revision := strings.Repeat("a", 40)
	intent := modelIntent{Alias: "test-model", Repo: "org/test", Revision: revision, Context: 32768, Sessions: 2, ReferenceGiB: 16}
	if err := e.pending.save(intent); err != nil {
		t.Fatal(err)
	}
	// Reopen the owner store to check that the approval survives a restart.
	e.pending = &pendingModelStore{path: path}
	recorder := httptest.NewRecorder()
	e.show(recorder, httptest.NewRequest(http.MethodGet, "/catalog", nil))
	for _, part := range []string{"Approved · Waiting for capacity", "32768 tokens per session", "Cancel approval"} {
		if !strings.Contains(recorder.Body.String(), part) {
			t.Fatalf("pending catalog did not show %q", part)
		}
	}

	catalog, err := cluster.ReadCatalog(dir, desc)
	if err != nil || len(catalog.Body.Models) != 0 {
		t.Fatalf("waiting approval changed the serving catalog: %+v, %v", catalog.Body, err)
	}
	fit := artifact.FullContextFit{
		RoutePreview: artifact.RoutePreview{
			Model:    artifact.HubInspection{Repo: intent.Repo, Revision: intent.Revision, Context: intent.Context},
			Sessions: 2, Route: []artifact.RouteStage{{Rank: 0}, {Rank: 1}},
		},
		Plan: artifact.HubPlan{Repo: intent.Repo, Revision: intent.Revision, Version: artifact.HubRangeVersion,
			Layers: 2, Stages: []artifact.HubStage{{Rank: 0, Start: 0, End: 1}, {Rank: 1, Start: 1, End: 2}},
			FullContext: intent.Context, FullContextSessions: intent.Sessions},
		Cuts: []int{1},
	}
	if published, err := e.publishIntent(intent, fit); err != nil || !published {
		t.Fatalf("retry did not publish the approved model: %t, %v", published, err)
	}
	if published, err := e.publishIntent(intent, fit); err != nil || published {
		t.Fatalf("stale retry published twice: %t, %v", published, err)
	}
	catalog, err = cluster.ReadCatalog(dir, desc)
	if err != nil || catalog.Body.Revision != 2 || len(catalog.Body.Models) != 1 {
		t.Fatalf("unexpected signed revision: %+v, %v", catalog.Body, err)
	}
	model := catalog.Body.Models[0]
	if model.ContextTokens != 32768 || model.ContextSessions != 2 || model.HubRevision != intent.Revision {
		t.Fatalf("signed workload differs from owner approval: %+v", model)
	}
}

func TestCancelledModelApprovalCannotPublishFromAnInFlightPlan(t *testing.T) {
	e := editor{pending: &pendingModelStore{path: filepath.Join(t.TempDir(), "pending-models.json")}}
	intent := modelIntent{Alias: "test-model"}
	if err := e.pending.save(intent); err != nil {
		t.Fatal(err)
	}
	if err := e.pending.cancel(intent.Alias); err != nil {
		t.Fatal(err)
	}
	if published, err := e.publishIntent(intent, artifact.FullContextFit{}); err != nil || published {
		t.Fatalf("cancelled approval was published: %t, %v", published, err)
	}
}
