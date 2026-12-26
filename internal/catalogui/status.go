package catalogui

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/telemetry"
)

//go:embed status.html
var statusHTML string

var statusPage = template.Must(template.New("status").Parse(statusHTML + chatHTML + accessHTML + shellHTML))

type InspectModel func(context.Context, cluster.Model) peerstage.Availability

type lanOwnerKey struct{}

func WithLANOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, lanOwnerKey{}, true)
}

type statusView struct {
	LAN           bool                     `json:"-"`
	Requester     peerstage.PeerIdentity   `json:"requester"`
	Name          string                   `json:"cluster"`
	Revision      uint64                   `json:"revision"`
	CheckedAt     string                   `json:"checked_at"`
	Models        []peerstage.Availability `json:"models"`
	CacheProblems map[string]string        `json:"local_cache_problems,omitempty"`
	Page          int                      `json:"page"`
	Pages         int                      `json:"pages"`
	Previous      int                      `json:"-"`
	Next          int                      `json:"-"`
	CanEdit       bool                     `json:"-"`
	Static        bool                     `json:"-"`
	Chat          chatView                 `json:"-"`
	Access        accessView               `json:"-"`
	Navigation    navigationView           `json:"-"`
}

const modelsPerPage = 8

// NewStatus exposes a bounded, on-demand check of signed catalog entries.
func NewStatus(store *cluster.Store, inspect InspectModel, canEdit bool, requester peerstage.PeerIdentity, workerCache ...func() map[string]string) http.Handler {
	return limitStatus(func(w http.ResponseWriter, r *http.Request) {
		catalog, _ := store.Current()
		view := statusView{Requester: requester, Name: store.Descriptor.Body.Name, Revision: catalog.Body.Revision, CanEdit: canEdit}
		if len(workerCache) != 0 && workerCache[0] != nil {
			view.CacheProblems = workerCache[0]()
		}
		view.LAN, _ = r.Context().Value(lanOwnerKey{}).(bool)
		view.Access = accessInfo(r.Context(), r.Host)
		view.Navigation = navigation(r.Context(), view.Name, "Cluster status", canEdit)
		modelsInCatalog := cluster.StagedModels(catalog)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		view.Pages = max(1, (len(modelsInCatalog)+modelsPerPage-1)/modelsPerPage)
		view.Page = min(max(1, page), view.Pages)
		if view.Page > 1 {
			view.Previous = view.Page - 1
		}
		if view.Page < view.Pages {
			view.Next = view.Page + 1
		}
		start := (view.Page - 1) * modelsPerPage
		models := modelsInCatalog[start:min(start+modelsPerPage, len(modelsInCatalog))]
		view.Models = make([]peerstage.Availability, len(models))
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		group := new(errgroup.Group)
		group.SetLimit(2)
		for index, model := range models {
			group.Go(func() error {
				view.Models[index] = inspect(ctx, model)
				return nil
			})
		}
		_ = group.Wait()
		if r.Context().Err() != nil {
			return
		}
		renderStatus(w, r, view)
	})
}

func NewStaticStatus(name string, requester peerstage.PeerIdentity, inspect func(context.Context) peerstage.Availability) http.Handler {
	return limitStatus(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		view := statusView{Requester: requester, Name: name, Static: true, Page: 1, Pages: 1,
			Models: []peerstage.Availability{inspect(ctx)}, Access: accessInfo(r.Context(), r.Host),
			Navigation: navigation(r.Context(), name, "Cluster status", false)}
		if r.Context().Err() == nil {
			renderStatus(w, r, view)
		}
	})
}

func limitStatus(handler http.HandlerFunc) http.Handler {
	active := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "A status check is already running. Try again shortly.", http.StatusServiceUnavailable)
			return
		}
		handler(w, r)
	})
}

func renderStatus(w http.ResponseWriter, r *http.Request, view statusView) {
	view.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	for _, model := range view.Models {
		stages := make([]telemetry.StageCoverage, len(model.Stages))
		for index, stage := range model.Stages {
			stages[index] = telemetry.StageCoverage{Rank: stage.Rank, State: stage.State}
		}
		telemetry.ObserveCoverage(r.Context(), model.Model, stages)
	}
	if r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view)
		return
	}
	view.Chat = chatView{Grafana: accessConfig(r.Context()).Grafana, Empty: "Refresh when a text model on this page has a ready route."}
	for _, model := range view.Models {
		if model.CanStart() {
			view.Chat.Models = append(view.Chat.Models, model.Model)
		}
	}
	var body bytes.Buffer
	if err := statusPage.Execute(&body, view); err != nil {
		http.Error(w, "Could not render cluster status", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	_, _ = body.WriteTo(w)
}
