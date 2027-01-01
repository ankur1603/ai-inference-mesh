package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/localapi"
	"ai-inference-mesh/internal/peerstage"
	"ai-inference-mesh/internal/telemetry"
)

func requesterPages(store *cluster.Store, node *discovery.Node, credentials peerstage.Credentials, identity peerstage.PeerIdentity,
	editor http.Handler, checkpoints string, ttl time.Duration, metricsURL string, scratch *artifact.StageScratch, workerCache ...func() map[string]string) http.Handler {
	lookup := stageLookup(node)
	api := catalogAPI{store, wakeStageLookup(node, lookup), freshStageLookup(node), credentials, checkpoints, ttl, scratch}
	status := catalogui.NewStatus(store, func(ctx context.Context, model cluster.Model) peerstage.Availability {
		return peerstage.Inspect(ctx, peerstage.StatusQuery{
			Model: model.Alias, Bundle: model.Bundle, Stages: model.Stages, Capability: model.Capability,
			Residency: func(ctx context.Context, rank int) peerstage.StageResidency {
				switch node.ColdStageState(ctx, discovery.Stage{Model: model.Alias, Bundle: model.Bundle, Rank: rank}) {
				case discovery.StageCached:
					return peerstage.StageResidencyCached
				case discovery.StageNeedsDownload:
					return peerstage.StageResidencyDownload
				default:
					return peerstage.StageResidencyUnknown
				}
			},
		}, lookup, credentials)
	}, editor != nil, identity, workerCache...)
	pages := catalogui.Pages(editor, status, portalAccessConfig(metricsURL))
	return localapi.NewCatalog(api, pages)
}

func portalAccessConfig(metricsURL string) catalogui.AccessConfig {
	return catalogui.AccessConfig{
		Setup: os.Getenv("MESH_SETUP_URL"), ClusterURL: os.Getenv("MESH_CLUSTER_URL"), Grafana: os.Getenv("MESH_GRAFANA_URL"), Prometheus: os.Getenv("MESH_PROMETHEUS_URL"),
		Tempo: os.Getenv("MESH_TEMPO_URL"), OTLP: os.Getenv("MESH_OTLP_URL"), Metrics: metricsURL,
	}
}

// joinedCatalog exposes the requester's API through the enrolled worker's discovery node.
type joinedCatalog struct {
	mu      sync.RWMutex
	handler http.Handler
	cluster string
	metrics string
	control *stageControl
}

func (c *joinedCatalog) connection() (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cluster, c.handler != nil
}

func (c *joinedCatalog) access(host string) clusterToolLinks {
	c.mu.RLock()
	metrics := c.metrics
	c.mu.RUnlock()
	base := url.URL{Scheme: "http", Host: host}
	config := portalAccessConfig(metrics).Normalized()
	tools := clusterToolLinks{API: base.String() + "/v1", Grafana: config.GrafanaDashboard()}
	if config.Metrics != "" {
		tools.Metrics = config.Metrics + "/metrics"
	}
	if config.Prometheus != "" {
		tools.Prometheus = config.Prometheus + "/targets"
	}
	if config.Tempo != "" {
		tools.Tempo = config.Tempo + "/ready"
	}
	if config.OTLP != "" {
		tools.OTLP = config.OTLP + "/v1/traces"
	}
	return tools
}

func (c *joinedCatalog) attach(service context.Context, worker workerNode, workerCache func() map[string]string) (func(), error) {
	return c.attachEditor(service, worker, nil, workerCache)
}

func (c *joinedCatalog) attachEditor(service context.Context, worker workerNode, editor http.Handler, workerCache func() map[string]string) (func(), error) {
	var checkpoints string
	var scratch *artifact.StageScratch
	if worker.stageCache != "" {
		scratch, _ = artifact.OpenStageScratch(service, worker.stageCache, worker.identity.Worker.DiskBudget)
		if scratch != nil {
			checkpoints = scratch.Dir
		}
	} else {
		var err error
		checkpoints, err = os.MkdirTemp("", "mlx-quic-checkpoints-")
		if err != nil {
			return nil, err
		}
	}
	session, stop := context.WithCancel(service)
	pages := requesterPages(worker.store, worker.node, worker.creds, worker.identity, editor, checkpoints, 5*time.Minute, worker.metrics, scratch, workerCache)
	c.mu.Lock()
	c.cluster = worker.store.Descriptor.Body.Name
	c.metrics = worker.metrics
	c.control = worker.control
	c.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		unlink := context.AfterFunc(session, cancel)
		defer cancel()
		defer unlink()
		if worker.cacheReading != nil && r.URL.Query().Get("view") == "devices" {
			ctx = catalogui.WithCacheReading(ctx, worker.cacheReading.Load())
		}
		pages.ServeHTTP(w, r.WithContext(telemetry.WithRuntimeFrom(ctx, session)))
	})
	c.mu.Unlock()
	return func() {
		stop()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.handler = nil
		c.cluster = ""
		c.metrics = ""
		c.control = nil
		if scratch != nil {
			scratch.Close()
		} else if checkpoints != "" {
			_ = os.RemoveAll(checkpoints)
		}
	}, nil
}

func (c *joinedCatalog) servingControl() *stageControl {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.control
}

func (c *joinedCatalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.handler == nil {
		if r.URL.Path == "/catalog/status" {
			http.Redirect(w, r, "/enroll", http.StatusSeeOther)
			return
		}
		http.Error(w, "Join a cluster before using inference.", http.StatusServiceUnavailable)
		return
	}
	c.handler.ServeHTTP(w, r)
}

//go:embed home.html
var meshHomeHTML string

var meshHome = template.Must(catalogui.ParseDevicePage(template.New("home"), meshHomeHTML))

type meshHomeView struct {
	Connection                                                                           string
	Memberships                                                                          []membershipRow
	Navigation                                                                           catalogui.Navigation
	Discover, PublicListing, ConfirmCreate, ShowLauncher                                 bool
	Cluster, State, Detail, Error, Role, CreateURL, JoinURL, Action, Token, ManagedError string
	Join, Members, Status, Editor, Network, Transitioning, Details                       bool
	Managed                                                                              managedClusterList
	Saved                                                                                *managedClusterDetails
	Tools                                                                                clusterToolLinks
	Serving                                                                              *workerServing
	WireGuardIP                                                                          string
	EnrollmentDetail                                                                     string
}

type clusterControl struct {
	Path, Label, Token, State string
	Details                   bool
}

func (v meshHomeView) Control() clusterControl {
	if v.Saved != nil {
		return v.Saved.Control()
	}
	switch v.Action {
	case "start":
		return clusterControl{Path: "/cluster/start", Label: "Start", Token: v.Token, Details: v.Details}
	case "stop":
		return clusterControl{Path: "/cluster/stop", Label: "Stop", Token: v.Token, Details: v.Details}
	default:
		return clusterControl{}
	}
}

func renderMeshHome(w http.ResponseWriter, view meshHomeView) {
	renderMeshHomeStatus(w, http.StatusOK, view)
}

func renderMeshHomeStatus(w http.ResponseWriter, code int, view meshHomeView) {
	if view.Join && view.JoinURL == "" {
		view.JoinURL = "/enroll"
	}
	if view.Saved == nil && view.Status {
		view.Tools.Coverage = "/catalog/status"
		if view.Editor {
			view.Tools.Catalog = "/catalog"
		}
		if view.Members {
			view.Tools.Members = "/members"
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = meshHome.Execute(w, view)
}

func meshPages(requester, join, manualJoin, members http.Handler, clusterName string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /terms", catalogui.ServeTerms)
	mux.Handle("/", requester)
	home := func(w http.ResponseWriter, r *http.Request) {
		details := r.URL.Path == "/cluster"
		page := "Clusters"
		if details {
			page = "Cluster details"
		}
		view := meshHomeView{Cluster: clusterName, Join: join != nil, Members: members != nil, Status: true,
			Details: details, Navigation: catalogui.PortalNavigation(r.Context(), page)}
		if pages, ok := requester.(*joinedCatalog); ok {
			view.Cluster, view.Status = pages.connection()
			if view.Status {
				view.Tools = pages.access(r.Host)
			}
		}
		if view.Status {
			view.State = "Connected"
		} else if view.Details {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		renderMeshHome(w, view)
	}
	mux.HandleFunc("GET /{$}", home)
	mux.HandleFunc("GET /cluster", home)
	if join != nil {
		mux.Handle("/enroll", join)
	}
	if manualJoin != nil {
		mux.Handle("/join", manualJoin)
	}
	if members != nil {
		mux.Handle("/members", members)
		mux.Handle("/members/", members)
	}
	return localapi.LoopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connected := true
		if pages, ok := requester.(*joinedCatalog); ok {
			_, connected = pages.connection()
		}
		ctx := catalogui.WithPortalNavigation(r.Context(), connected, connected && members != nil)
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
}

type portalOptions struct {
	joinState, author, enrollmentListen, enrollmentURL, admission, caKey string
}

func (p *portalOptions) flags(flags *flag.FlagSet) {
	flags.StringVar(&p.joinState, "join-state", "", "separate state for a worker enrolled through this daemon")
	flags.String("llama-server", "", "deprecated compatibility option")
	flags.StringVar(&p.author, "enrollment-author", "", "cluster author state for issuing peer credentials (defaults to -cluster-state)")
	flags.StringVar(&p.enrollmentListen, "enroll-listen", "127.0.0.1:8093", "peer-facing HTTPS enrollment bind address")
	flags.StringVar(&p.enrollmentURL, "enroll-url", "", "reachable peer enrollment HTTPS origin; enables Members")
	flags.StringVar(&p.admission, "enroll-mode", "private", "private approval or public automatic enrollment")
	flags.StringVar(&p.caKey, "peer-ca-key", "", "private key for the current cluster's peer CA")
}

func (p portalOptions) serve(ctx context.Context, address, state, ca string, seeds []string, desc cluster.Descriptor, node *discovery.Node, requester http.Handler) error {
	var join, members http.Handler
	if p.joinState != "" {
		joinState, err := filepath.Abs(p.joinState)
		if err != nil {
			return err
		}
		currentState, err := filepath.Abs(state)
		if err != nil {
			return err
		}
		currentInfo, err := os.Stat(currentState)
		if err != nil {
			return err
		}
		joinInfo, err := os.Stat(joinState)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if joinState == currentState || (joinInfo != nil && os.SameFile(currentInfo, joinInfo)) {
			return fmt.Errorf("-join-state must be separate from -cluster-state")
		}
		var closeJoin func()
		runtimes, runtimeErr := readRuntimes()
		if runtimeErr != nil {
			return runtimeErr
		}
		join, closeJoin, err = openJoin(ctx, joinOptions{dir: joinState, clusterID: desc.Body.ID, legacyDirect: true, stageRuntime: runtimes.automatic()})
		if err != nil {
			return err
		}
		defer closeJoin()
		auth, err := loadPortalAdmin(joinState)
		if err != nil {
			return err
		}
		join = auth.protect(join)
	}
	if p.enrollmentURL != "" {
		author := p.author
		if author == "" {
			author = state
		}
		owner, err := cluster.ReadDescriptor(author)
		if err != nil {
			return err
		}
		if owner.Body.ID != desc.Body.ID {
			return fmt.Errorf("-enrollment-author must match the requester's cluster")
		}
		var closeIssuer func()
		members, closeIssuer, err = openIssuer(ctx, enrollmentConfig{
			author: author, listen: p.enrollmentListen, endpoint: p.enrollmentURL, mode: p.admission,
			caPath: ca, keyPath: p.caKey, seeds: seeds, devices: catalogui.MemberDevices{Lookup: node.WorkerSnapshots},
		}, "/cluster")
		if err != nil {
			return err
		}
		defer closeIssuer()
		auth, err := loadPortalAdmin(author)
		if err != nil {
			return err
		}
		members = auth.protect(members)
	}
	return serveHTTP(ctx, address, "cluster "+desc.Body.Name, meshPages(requester, join, nil, members, desc.Body.Name), nil)
}
