package catalogui

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/telemetry"
)

//go:embed status.html
var statusHTML string

var statusPage = template.Must(template.New("status").Funcs(template.FuncMap{"storageSize": storageSize, "summarizeProviders": summarizeProviders, "extraStageCopies": extraStageCopies, "coverageDashboard": coverageDashboard}).Parse(statusHTML + chatHTML + accessHTML + shellHTML))

type InspectModel func(context.Context, cluster.Model) peerstage.Availability

type lanOwnerKey struct{}
type membershipKey struct{}

func WithMembership(ctx context.Context) context.Context {
	return context.WithValue(ctx, membershipKey{}, true)
}

func WithLANOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, lanOwnerKey{}, true)
}

type statusView struct {
	LocalCache    *CacheReading            `json:"-"`
	View          string                   `json:"-"`
	Devices       []coverageDevice         `json:"-"`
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
	Members       bool                     `json:"-"`
	CanEdit       bool                     `json:"-"`
	Static        bool                     `json:"-"`
	Chat          chatView                 `json:"-"`
	Access        accessView               `json:"-"`
	Navigation    Navigation               `json:"-"`
}

type CacheReading struct {
	Used, Budget int64
	CheckedAt    string
}
type cacheReadingKey struct{}

func WithCacheReading(ctx context.Context, reading *CacheReading) context.Context {
	return context.WithValue(ctx, cacheReadingKey{}, reading)
}

type deviceStage struct {
	Model string
	Rank  int
	State string
}
type coverageDevice struct {
	Name    string
	Profile *peerstage.WorkerProfile
	Stages  []deviceStage
}

func coverageDashboard(base, model, requester string) string {
	if base == "" {
		return ""
	}
	params := url.Values{"var-model": {model}, "from": {"now-30m"}, "to": {"now"}, "viewPanel": {"31"}}
	if requester != "" {
		params.Set("var-requester", requester)
	}
	return base + "/d/mlx-mesh/mlx-mesh?" + params.Encode()
}

type providerSummary struct {
	Ready, Busy, Unreachable, Other int
}

func summarizeProviders(peers []peerstage.PeerAvailability) providerSummary {
	var summary providerSummary
	for _, peer := range peers {
		switch peer.State {
		case "Ready":
			summary.Ready++
		case "Busy":
			summary.Busy++
		case "Unreachable":
			summary.Unreachable++
		default:
			summary.Other++
		}
	}
	return summary
}

// extraStageCopies counts known devices with a loaded copy, including busy
// workers. Multiple processes or addresses on the same host count once.
func extraStageCopies(peers []peerstage.PeerAvailability) int {
	hosts := make(map[string]bool)
	for _, peer := range peers {
		if (peer.State == "Ready" || peer.State == "Busy") && peer.Identity != nil && peer.Identity.Host != "" {
			hosts[peer.Identity.Host] = true
		}
	}
	return max(0, len(hosts)-1)
}

func storageSize(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

func coverageDevices(models []peerstage.Availability) []coverageDevice {
	byID := make(map[string]*coverageDevice)
	for _, model := range models {
		for _, stage := range model.Stages {
			seen := make(map[string]bool)
			for _, peer := range stage.Peers {
				key, name := peer.Address, peer.Address
				var profile *peerstage.WorkerProfile
				if id := peer.Identity; id != nil {
					if id.ID != "" {
						key = id.ID
					}
					if id.Name != "" {
						name = id.Name
					} else if id.Host != "" {
						name = id.Host
					}
					profile = id.Worker
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				device := byID[key]
				if device == nil {
					device = &coverageDevice{Name: name}
					byID[key] = device
				}
				if profile != nil {
					device.Profile = profile
				}
				device.Stages = append(device.Stages, deviceStage{model.Model, stage.Rank, peer.State})
			}
		}
	}
	keys := make([]string, 0, len(byID))
	for key := range byID {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	devices := make([]coverageDevice, 0, len(keys))
	for _, key := range keys {
		devices = append(devices, *byID[key])
	}
	sort.SliceStable(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })
	return devices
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
		view.Members, _ = r.Context().Value(membershipKey{}).(bool)
		view.LAN, _ = r.Context().Value(lanOwnerKey{}).(bool)
		view.Access = accessInfo(r.Context(), r.Host)
		view.Navigation = ClusterNavigation(r.Context(), view.Name, "Mesh status", canEdit)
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
			Navigation: ClusterNavigation(r.Context(), name, "Mesh status", false)}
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
	config := accessConfig(r.Context())
	view.Chat = chatView{Grafana: config.Grafana, WebSearch: config.webSearch && localSearchRequest(r),
		Empty: "Refresh when a text model on this page has a ready route."}
	for _, model := range view.Models {
		if model.CanStart() && !model.Kind.IsSpeech() {
			view.Chat.Models = append(view.Chat.Models, model.Model)
		}
	}
	view.View = "overview"
	view.Chat.Selected = r.URL.Query().Get("model")
	switch r.URL.Query().Get("view") {
	case "chat":
		view.View = "chat"
		view.Navigation.Page = "Chat & API"
	case "devices":
		view.View = "devices"
		view.Navigation.Page = "Devices"
		view.Devices = coverageDevices(view.Models)
		view.LocalCache, _ = r.Context().Value(cacheReadingKey{}).(*CacheReading)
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
