// Package catalogui serves the local cluster catalog editor.
package catalogui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"html/template"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/placement"
)

//go:embed catalog.html
var catalogPage string

var page = template.Must(template.New("catalog").Funcs(template.FuncMap{"gib": gib, "statusPage": func(index int) int { return 1 + index/modelsPerPage }}).Parse(catalogPage + chatHTML + accessHTML + shellHTML))

type editor struct {
	dir     string
	store   *cluster.Store
	token   string
	offers  func(context.Context) []placement.Offer
	pending *pendingModelStore
}

func (e editor) capacityOffers(ctx context.Context) []placement.Offer {
	if e.offers == nil {
		return nil
	}
	return e.offers(ctx)
}

func New(dir string, store *cluster.Store, offers ...func(context.Context) []placement.Offer) (http.Handler, error) {
	return newEditor(nil, dir, store, offers...)
}

func NewManaged(ctx context.Context, dir string, store *cluster.Store, offers func(context.Context) []placement.Offer) (http.Handler, error) {
	return newEditor(ctx, dir, store, offers)
}

func newEditor(ctx context.Context, dir string, store *cluster.Store, offers ...func(context.Context) []placement.Offer) (http.Handler, error) {
	if err := cluster.RequireAuthor(dir, store.Descriptor); err != nil {
		return nil, err
	}
	edit := editor{dir: dir, store: store, token: rand.Text(),
		pending: &pendingModelStore{path: filepath.Join(dir, "pending-models.json")}}
	if len(offers) != 0 {
		edit.offers = offers[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /catalog", edit.show)
	mux.HandleFunc("POST /catalog", edit.save)
	if ctx != nil {
		go edit.retryPending(ctx)
	}
	return mux, nil
}

type livePlacementKey struct{}

// LivePlacementModel is an observed catalog route for a pinned checkpoint.
type LivePlacementModel struct {
	Alias, Repo, Revision, State, Redundancy string
	Stages                                   int
}

type LivePlacementSnapshot struct {
	Revision uint64
	Models   []LivePlacementModel
}

// WithLivePlacement enables placement links and shares the current route snapshot.
func WithLivePlacement(ctx context.Context, snapshot LivePlacementSnapshot) context.Context {
	return context.WithValue(ctx, livePlacementKey{}, snapshot)
}

type catalogView struct {
	LivePlacement                          bool
	FitContext, FitSessions, ReferenceGiB  string
	FullFit                                *artifact.FullContextFit
	Pending                                []modelIntent
	Query                                  string
	Searched                               bool
	Variants                               []artifact.Variant
	Previews                               []comparison
	Name, ID, Token, Alias, Path, Error    string
	Kind, Source, RevisionName, StageCount string
	Revision                               uint64
	Models                                 []cluster.Model
	Saved, Removed, AddOpen                bool
	Navigation                             Navigation
}

func (e editor) show(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	view := catalogView{
		Saved: query.Get("saved") == "1", Removed: query.Get("removed") == "1",
		AddOpen: query.Get("add") == "1", RevisionName: "main",
	}
	if alias := query.Get("recheck"); alias != "" {
		catalog, err := cluster.ReadCatalog(e.dir, e.store.Descriptor)
		if err == nil {
			for _, model := range catalog.Body.Models {
				if model.Alias == alias && model.HubRepo != "" {
					view.AddOpen, view.Alias, view.Path, view.RevisionName = true, model.Alias, model.HubRepo, model.HubRevision
					break
				}
			}
		}
	}
	e.render(w, r, http.StatusOK, view)
}

func (e editor) save(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid catalog form", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(e.token)) != 1 {
		http.Error(w, "Catalog form expired or invalid. Reload the page and try again.", http.StatusForbidden)
		return
	}
	if r.PostForm.Get("action") == "cancel-pending" {
		if err := e.pending.cancel(r.PostForm.Get("alias")); err != nil {
			e.render(w, r, http.StatusInternalServerError, catalogView{Error: err.Error()})
			return
		}
		http.Redirect(w, r, "/catalog", http.StatusSeeOther)
		return
	}
	if r.PostForm.Get("action") == "remove" {
		if err := e.pending.cancel(r.PostForm.Get("alias")); err != nil {
			e.render(w, r, http.StatusInternalServerError, catalogView{Error: err.Error()})
			return
		}
		if _, err := cluster.RemoveModel(e.dir, r.PostForm.Get("alias")); err != nil {
			e.render(w, r, http.StatusUnprocessableEntity, catalogView{Error: err.Error(), RevisionName: "main"})
			return
		}
		e.store.Refresh()
		http.Redirect(w, r, "/catalog?removed=1", http.StatusSeeOther)
		return
	}
	if r.PostForm.Get("action") == "residency" {
		if _, err := cluster.SetScaleToZero(e.dir, r.PostForm.Get("alias"), r.PostForm.Get("scale_to_zero") == "on"); err != nil {
			e.render(w, r, http.StatusUnprocessableEntity, catalogView{Error: err.Error(), RevisionName: "main"})
			return
		}
		e.store.Refresh()
		http.Redirect(w, r, "/catalog", http.StatusSeeOther)
		return
	}
	view := catalogView{
		AddOpen:      true,
		FitContext:   strings.TrimSpace(r.PostForm.Get("fit_context")),
		FitSessions:  strings.TrimSpace(r.PostForm.Get("fit_sessions")),
		ReferenceGiB: strings.TrimSpace(r.PostForm.Get("reference_gib")),
		Alias:        strings.TrimSpace(r.PostForm.Get("alias")),
		Path:         strings.TrimSpace(r.PostForm.Get("manifest")),
		Kind:         r.PostForm.Get("type"),
		Source:       r.PostForm.Get("source"), RevisionName: strings.TrimSpace(r.PostForm.Get("revision")), StageCount: r.PostForm.Get("stages"),
	}
	switch r.PostForm.Get("action") {
	case "full-context-preview", "approve-full-context":
		e.fullContext(w, r, view, r.PostForm.Get("action") == "approve-full-context")
		return
	case "discover", "compare", "preview":
		status := http.StatusOK
		if err := e.variants(r, &view); err != nil {
			view.Error = err.Error()
			status = http.StatusUnprocessableEntity
		}
		e.render(w, r, status, view)
		return
	case "":
	default:
		http.Error(w, "Unknown catalog action", http.StatusBadRequest)
		return
	}
	if view.Kind == "" {
		view.Kind = "staged"
	}
	if view.Source == "" {
		view.Source = "published"
		if filepath.IsAbs(view.Path) {
			view.Source = "local"
		}
	}
	if view.Kind == "staged" && view.Source == "hub" {
		view.Path = hubRepository(view.Path)
		if view.Alias == "" {
			if _, name, ok := strings.Cut(view.Path, "/"); ok {
				view.Alias = strings.ToLower(name)
			}
		}
	}
	if view.Alias == "" || view.Path == "" {
		view.Error = "Enter a model ID and its source."
		e.render(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	var err error
	switch {
	case view.Kind == "staged" && view.Source == "hub":
		if view.StageCount == "" || strings.EqualFold(view.StageCount, "auto") {
			var offers []placement.Offer
			if e.offers != nil {
				offers = e.offers(r.Context())
			}
			_, err = cluster.AddAutoHubModel(r.Context(), e.dir, view.Alias, view.Path, view.RevisionName, offers)
			break
		}
		count, parseErr := strconv.Atoi(view.StageCount)
		if parseErr != nil {
			view.Error = "Enter the number of stages."
		} else {
			_, err = cluster.AddHubModel(r.Context(), e.dir, view.Alias, view.Path, view.RevisionName, count)
		}
	case view.Kind == "staged" && view.Source == "local" && filepath.IsAbs(view.Path):
		_, err = cluster.AddModel(e.dir, view.Alias, view.Path)
	case view.Kind == "staged" && view.Source == "published" && isURL(view.Path):
		_, err = cluster.AddRemoteModel(r.Context(), e.dir, view.Alias, view.Path)
	default:
		view.Error = "Mesh accepts staged Safetensors models."
	}
	if err != nil {
		view.Error = err.Error()
	}
	if view.Error != "" {
		e.render(w, r, http.StatusUnprocessableEntity, view)
		return
	}
	e.store.Refresh()
	http.Redirect(w, r, "/catalog?saved=1", http.StatusSeeOther)
}

func hubRepository(value string) string {
	u, err := url.Parse(value)
	if err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "huggingface.co") &&
		u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return strings.Trim(u.Path, "/")
	}
	return value
}

func isURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.IsAbs()
}

func (e editor) render(w http.ResponseWriter, r *http.Request, status int, view catalogView) {
	desc := e.store.Descriptor
	cat, err := cluster.ReadCatalog(e.dir, desc)
	if err != nil {
		http.Error(w, "Could not read the signed catalog", http.StatusInternalServerError)
		return
	}
	view.Name, view.ID, view.Token = desc.Body.Name, desc.Body.ID, e.token
	snapshot, hasPlacement := r.Context().Value(livePlacementKey{}).(LivePlacementSnapshot)
	view.LivePlacement = hasPlacement
	if hasPlacement && snapshot.Revision == cat.Body.Revision {
		for i := range view.Previews {
			view.Previews[i].Live = matchingPlacement(view.Previews[i].Model, snapshot.Models)
		}
	}
	view.Revision, view.Models = cat.Body.Revision, cluster.StagedModels(cat)
	view.Pending, err = e.pending.list()
	if err != nil && view.Error == "" {
		view.Error = err.Error()
	}
	view.Navigation = ClusterNavigation(r.Context(), desc.Body.Name, "Model catalog", true)
	var body bytes.Buffer
	if err := page.Execute(&body, view); err != nil {
		http.Error(w, "Could not render the catalog", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}
