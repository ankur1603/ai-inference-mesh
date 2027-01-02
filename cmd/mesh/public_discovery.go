package main

import (
	"crypto/subtle"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshregistry"
)

//go:embed public_discovery.html
var publicDiscoveryHTML string

var publicDiscoveryPage = template.Must(catalogui.ParseDevicePage(template.New("public-discovery").Funcs(template.FuncMap{"hasPurpose": slices.Contains[[]string, string]}), publicDiscoveryHTML))

type publicDiscoveryView struct {
	DirectoryURL, DefaultDirectoryURL                                 string
	CanBrowseInvite, BrowseInvite                                     bool
	CanConfigure, DirectorySaved, DirectoryFromInvite, OwnsCluster    bool
	Navigation                                                        catalogui.Navigation
	Owner, Configured, AtLimit, Enabled, WithdrawPending, Running     bool
	CanPublicJoin, HasPublicJoin, ManagedTunnel, DirectoryUnavailable bool
	PublicJoinPool                                                    string
	PublicJoinLimit                                                   int
	Name, Token, Error, PublishedUntil, Purpose, Query, InviteURL     string
	Tags, Models                                                      []string
	Details                                                           cluster.PublicListingDetails
	Listings                                                          []cluster.PublicListing
}

func (v publicDiscoveryView) SearchURL(purpose string) string {
	query := url.Values{}
	if v.BrowseInvite {
		query.Set("source", "invite")
	}
	if v.Query != "" {
		query.Set("q", v.Query)
	}
	if purpose != "" {
		query.Set("purpose", purpose)
	}
	return (&url.URL{Path: "/discover", RawQuery: query.Encode()}).String()
}

const publicDirectorySettings = "public-directory-url"

// Supplied by the release build for first-run discovery.
var defaultPublicDirectoryURL string

func loadPublicDirectory(dir, configured string, override bool) (*meshregistry.Client, error) {
	if !override {
		path := filepath.Join(dir, publicDirectorySettings)
		data, err := os.ReadFile(path)
		if err == nil {
			configured = string(data)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if strings.TrimSpace(configured) == "" {
		return nil, nil
	}
	client, err := meshregistry.NewClient(configured)
	if err != nil && !override {
		return nil, fmt.Errorf("%s: %w", publicDirectorySettings, err)
	}
	return client, err
}

func (d *devicePortal) publicDiscoveryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /discover", d.discoverMeshes)
	if !d.joinOnly {
		mux.Handle("POST /discover/settings", d.admin.protect(http.HandlerFunc(d.saveDiscoveryURL)))
	}
	mux.Handle("GET /cluster/discovery", d.admin.protect(http.HandlerFunc(d.managePublicListing)))
	mux.Handle("POST /cluster/discovery", d.admin.protect(http.HandlerFunc(d.changePublicListing)))
}

// Older owners inherit the portal-wide setting until they save a choice.
func (d *devicePortal) ownerPublicDirectory(settings *ownerSettings) *meshregistry.Client {
	if settings == nil || !settings.PublicDirectorySet {
		return d.publicDirectory
	}
	client, _ := meshregistry.NewClient(settings.PublicDirectoryURL)
	return client
}

func (d *devicePortal) invitePublicDirectory(author string) (string, error) {
	settings, err := readOwnerSettings(author)
	if err != nil {
		return "", err
	}
	return d.ownerPublicDirectory(settings).ShareURL(), nil
}

func parseOwnerPublicDirectory(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if client, err := meshregistry.NewClient(raw); err == nil && len(raw) <= 2048 && client.ShareURL() != "" {
		return client.ShareURL(), nil
	}
	return "", errors.New("Enter a valid HTTPS discovery directory URL.")
}

// Keep location changes serialized with renewal and listing publication.
func (d *devicePortal) updateOwnerPublicDirectory(w http.ResponseWriter, r *http.Request) {
	d.publicListingMu.Lock()
	defer d.publicListingMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner == nil {
		http.NotFound(w, r)
		return
	}
	if d.starting || d.stopping || d.provisioning {
		http.Error(w, "Wait for the cluster to finish its current operation.", http.StatusConflict)
		return
	}
	settings := *d.owner
	view := d.ownerSettingsView(settings)
	view.PublicDirectoryURL = strings.TrimSpace(r.PostForm.Get("public_directory_url"))
	next, err := parseOwnerPublicDirectory(view.PublicDirectoryURL)
	status := http.StatusUnprocessableEntity
	current := d.ownerPublicDirectory(&settings)
	if err == nil && (current.ShareURL() != next || (current != nil) != (next != "")) {
		listing, readErr := cluster.ReadPublicListingSettings(d.author())
		switch {
		case readErr != nil:
			err, status = errors.New("Could not check the current public listing."), http.StatusInternalServerError
		case listing.Enabled || listing.WithdrawPending || listing.JoinPolicyLive:
			err, status = errors.New("Withdraw the current public listing before changing its directory."), http.StatusConflict
		}
	}
	if err != nil {
		view.Error = err.Error()
		renderCreatePage(w, r, status, view)
		return
	}
	settings.PublicDirectoryURL, settings.PublicDirectorySet = next, true
	if err := writeOwnerSettings(d.author(), settings); err != nil {
		http.Error(w, "Could not save the discovery directory.", http.StatusInternalServerError)
		return
	}
	d.owner = &settings
	d.wakePublicListing()
	http.Redirect(w, r, "/create?discovery=saved#invite-settings", http.StatusSeeOther)
}

// An invite supplies discovery for its joined profile. Device-wide settings,
// including an explicitly disabled directory, take precedence.
func (d *devicePortal) discoveryDirectory() (*meshregistry.Client, bool) {
	d.mu.Lock()
	owner := d.owner
	d.mu.Unlock()
	if owner != nil {
		return d.ownerPublicDirectory(owner), false
	}
	if d.publicDirectory != nil || d.discoveryURLOverride {
		return d.publicDirectory, false
	}
	if _, err := os.Stat(filepath.Join(d.root(), publicDirectorySettings)); !errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	client := d.inviteDiscoveryDirectory()
	return client, client != nil
}

func (d *devicePortal) inviteDiscoveryDirectory() *meshregistry.Client {
	job, err := enrollment.ReadJob(d.joinState())
	if err != nil || job.Status.State == enrollment.Rejected {
		return nil
	}
	raw, err := job.Invite.DiscoveryURL(job.ClusterID)
	if err != nil || raw == "" {
		return nil
	}
	client, _ := meshregistry.NewClient(raw)
	return client
}

func (d *devicePortal) discoverMeshes(w http.ResponseWriter, r *http.Request) {
	directory, fromInvite := d.discoveryDirectory()
	invite := d.inviteDiscoveryDirectory()
	canBrowseInvite := !d.discoveryURLOverride && directory != nil && invite != nil &&
		invite.ShareURL() != directory.ShareURL()
	browseInvite := canBrowseInvite && r.URL.Query().Get("source") == "invite"
	if browseInvite {
		directory, fromInvite = invite, true
	}
	view := publicDiscoveryView{
		Configured: directory != nil, DirectoryFromInvite: fromInvite, Tags: cluster.PublicPurposeTags(),
		CanBrowseInvite: canBrowseInvite, BrowseInvite: browseInvite, DefaultDirectoryURL: defaultPublicDirectoryURL,
		Purpose: r.URL.Query().Get("purpose"), Query: strings.TrimSpace(r.URL.Query().Get("q")),
	}
	view.CanConfigure = !d.joinOnly && !d.discoveryURLOverride
	if view.CanConfigure {
		view.Token = d.token
		view.DirectorySaved = r.URL.Query().Get("directory") == "saved"
		if raw, err := os.ReadFile(filepath.Join(d.root(), publicDirectorySettings)); err == nil {
			view.DirectoryURL = strings.TrimSpace(string(raw))
		}
	}
	d.mu.Lock()
	owner := d.owner != nil
	d.mu.Unlock()
	joined, joinErr := d.hasJoin()
	view.OwnsCluster = owner
	view.CanConfigure = view.CanConfigure && !owner && !joined
	switch {
	case !d.joinOnly && (owner || joined):
		view.InviteURL = "/join-worker"
	case !owner && joinErr == nil && !joined:
		view.InviteURL = "/enroll"
	}
	if !owner && d.canJoinPublic && joinErr == nil && !joined {
		view.CanPublicJoin = true
		_, err := os.Stat(filepath.Join(d.dir, "public-join-attempt.json"))
		view.HasPublicJoin = view.CanPublicJoin && err == nil
	}
	if directory != nil {
		if view.Purpose != "" && !cluster.ValidPublicPurpose(view.Purpose) {
			view.Error = "Choose a purpose from the list."
			renderPublicDiscovery(w, r, http.StatusBadRequest, view)
			return
		}
		items, err := directory.List(r.Context(), view.Purpose)
		if err != nil {
			view.DirectoryUnavailable = true
			view.Error = "Mesh couldn’t reach the public directory. Try again in a moment."
			renderPublicDiscovery(w, r, http.StatusBadGateway, view)
			return
		}
		view.AtLimit = len(items) == meshregistry.PageLimit
		if view.Query != "" {
			query := strings.ToLower(view.Query)
			items = slices.DeleteFunc(items, func(item cluster.PublicListing) bool {
				return !strings.Contains(strings.ToLower(item.Body.Name), query)
			})
		}
		view.Listings = items
	}
	renderPublicDiscovery(w, r, http.StatusOK, view)
}

func (d *devicePortal) saveDiscoveryURL(w http.ResponseWriter, r *http.Request) {
	if d.discoveryURLOverride {
		http.Error(w, "The launch configuration controls the directory URL.", http.StatusConflict)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if r.ParseForm() != nil || d.token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid directory settings form", http.StatusForbidden)
		return
	}
	if r.PostForm.Get("action") == "default" && defaultPublicDirectoryURL != "" {
		err := os.Remove(filepath.Join(d.root(), publicDirectorySettings))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			http.Error(w, "Could not reset the directory URL", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/discover?directory=saved", http.StatusSeeOther)
		return
	}
	url := strings.TrimSpace(r.PostForm.Get("url"))
	if url != "" {
		if _, err := meshregistry.NewClient(url); err != nil {
			renderPublicDiscovery(w, r, http.StatusUnprocessableEntity, publicDiscoveryView{Error: err.Error(), Token: d.token, CanConfigure: true, DirectoryURL: url})
			return
		}
	}
	if err := cluster.WritePrivate(filepath.Join(d.root(), publicDirectorySettings), []byte(url+"\n")); err != nil {
		http.Error(w, "Could not save the directory URL", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/discover?directory=saved", http.StatusSeeOther)
}

func (d *devicePortal) publicListingView() (publicDiscoveryView, *meshregistry.Client, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner == nil || d.owner.Mode != "public" {
		return publicDiscoveryView{}, nil, false
	}
	directory := d.ownerPublicDirectory(d.owner)
	return publicDiscoveryView{
		Owner: true, Name: d.owner.Name, Token: d.token, Configured: directory != nil,
		Tags: cluster.PublicPurposeTags(), ManagedTunnel: d.owner.ManagedTunnel,
	}, directory, true
}

func (d *devicePortal) managePublicListing(w http.ResponseWriter, r *http.Request) {
	view, directory, ok := d.publicListingView()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if directory == nil {
		renderPublicDiscovery(w, r, http.StatusOK, view)
		return
	}
	desc, err := cluster.ReadDescriptor(d.author())
	if err != nil {
		view.Error = "Could not read the local cluster identity."
		renderPublicDiscovery(w, r, http.StatusInternalServerError, view)
		return
	}
	catalog, err := cluster.ReadCatalog(d.author(), desc)
	if err != nil {
		view.Error = "Could not read the local model catalog."
		renderPublicDiscovery(w, r, http.StatusInternalServerError, view)
		return
	}
	for _, model := range catalog.Body.Models {
		view.Models = append(view.Models, model.Alias)
	}
	settings, err := cluster.ReadPublicListingSettings(d.author())
	if err != nil {
		view.Error = "Could not read the saved listing details."
		renderPublicDiscovery(w, r, http.StatusInternalServerError, view)
		return
	}
	view.PublicJoinPool, view.PublicJoinLimit = settings.PublicJoinPool, settings.PublicJoinLimit
	if view.PublicJoinLimit == 0 {
		view.PublicJoinLimit = enrollment.DefaultPublicJoinLimit
	}
	view.Details, view.Enabled, view.WithdrawPending = settings.PublicListingDetails, settings.Enabled, settings.WithdrawPending
	_, _, view.Running = d.publicListingEligibility()
	item, err := directory.Get(r.Context(), desc.Body.ID)
	if err == nil {
		view.PublishedUntil = item.Body.ExpiresAt.Local().Format("02 Jan 2006, 15:04 MST")
	} else if !errors.Is(err, meshregistry.ErrNotFound) {
		view.Error = "Could not check whether the listing is visible in the public directory."
	}
	renderPublicDiscovery(w, r, http.StatusOK, view)
}

func (d *devicePortal) changePublicListing(w http.ResponseWriter, r *http.Request) {
	d.publicListingMu.Lock()
	defer d.publicListingMu.Unlock()
	view, directory, ok := d.publicListingView()
	if !ok || directory == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.ParseForm() != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid discovery form", http.StatusForbidden)
		return
	}
	action := r.PostForm.Get("action")
	if action != "publish" && action != "withdraw" {
		http.Error(w, "Choose publish or withdraw", http.StatusBadRequest)
		return
	}
	details := cluster.PublicListingDetails{
		Description: r.PostForm.Get("description"), Tags: r.PostForm["tag"],
		ModelTags: make(map[string]string), InviteRequests: r.PostForm.Get("invite_requests"),
	}
	for field := range r.PostForm {
		alias, ok := strings.CutPrefix(field, "model-purpose:")
		if tag := r.PostForm.Get(field); ok && tag != "" {
			details.ModelTags[alias] = tag
		}
	}
	if action == "publish" {
		details.MinimumWorker.Runtime = r.PostForm.Get("minimum_runtime")
		for field, target := range map[string]*int64{
			"minimum_weights": &details.MinimumWorker.WeightsMiB,
			"minimum_disk":    &details.MinimumWorker.DiskMiB,
			"minimum_threads": &details.MinimumWorker.CPUThreads,
		} {
			if value := r.PostForm.Get(field); value != "" {
				number, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					http.Error(w, "Use whole numbers for minimum worker resources.", http.StatusBadRequest)
					return
				}
				*target = number
			}
		}
	}
	_, public, running := d.publicListingEligibility()
	if !public {
		http.NotFound(w, r)
		return
	}
	settings, err := cluster.ReadPublicListingSettings(d.author())
	if err != nil {
		http.Error(w, "Could not read the saved listing settings.", http.StatusInternalServerError)
		return
	}
	withdraw := action == "withdraw"
	if !withdraw {
		pool := strings.TrimSpace(r.PostForm.Get("public_join_pool"))
		if pool != "" {
			d.mu.Lock()
			ownerIP := d.owner.IP
			d.mu.Unlock()
			if _, err := enrollment.ParsePublicJoinPool(pool, ownerIP); !view.ManagedTunnel || err != nil {
				http.Error(w, "Directory joining requires managed WireGuard and a valid tunnel subnet containing the owner address.", http.StatusBadRequest)
				return
			}
		}
		limit := enrollment.DefaultPublicJoinLimit
		if input := r.PostForm.Get("public_join_limit"); input != "" && pool != "" {
			number, err := strconv.Atoi(input)
			if err != nil || number < 1 || number > enrollment.MaxPublicJoinLimit {
				http.Error(w, "Choose a public join limit between 1 and 64.", http.StatusBadRequest)
				return
			}
			limit = number
		}
		settings.PublicJoinPool, settings.PublicJoinLimit = pool, limit
		settings.DirectoryJoin = view.ManagedTunnel && pool != "" && details.InviteRequests == "accepting"
	}
	item, err := cluster.SignPublicListing(d.author(), time.Now(), withdraw, details)
	if err != nil {
		http.Error(w, "Could not prepare the listing. Check the cluster identity, description, tags, and worker requirements.", http.StatusUnprocessableEntity)
		return
	}
	settings.Enabled, settings.WithdrawPending = !withdraw, withdraw
	settings.RenewedAt = time.Time{}
	if !withdraw {
		settings.PublicListingDetails = item.Body.Details
	}
	if err := cluster.WritePublicListingSettings(d.author(), settings); err != nil {
		http.Error(w, "Could not save the listing settings.", http.StatusInternalServerError)
		return
	}
	if withdraw || running {
		if err := d.sendPublicListing(r.Context(), directory, settings, item); err != nil {
			log.Printf("public mesh listing: %v", err)
			d.wakePublicListing()
		}
	}
	http.Redirect(w, r, "/cluster/discovery", http.StatusSeeOther)
}

func renderPublicDiscovery(w http.ResponseWriter, r *http.Request, status int, view publicDiscoveryView) {
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Discover meshes")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = publicDiscoveryPage.Execute(w, view)
}
