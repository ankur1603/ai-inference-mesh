package main

import (
	"crypto/subtle"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/meshregistry"
)

//go:embed public_discovery.html
var publicDiscoveryHTML string

var publicDiscoveryPage = template.Must(catalogui.ParseDevicePage(template.New("public-discovery"), publicDiscoveryHTML))

type publicDiscoveryView struct {
	Owner, Configured, CanImport, AtLimit bool
	Name, Token, Error, PublishedUntil    string
	Listings                              []cluster.PublicListing
}

func (d *devicePortal) publicDiscoveryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /discover", d.discoverMeshes)
	mux.Handle("GET /cluster/discovery", d.admin.protect(http.HandlerFunc(d.managePublicListing)))
	mux.Handle("POST /cluster/discovery", d.admin.protect(http.HandlerFunc(d.changePublicListing)))
}

func (d *devicePortal) discoverMeshes(w http.ResponseWriter, r *http.Request) {
	view := publicDiscoveryView{Configured: d.publicDirectory != nil}
	d.mu.Lock()
	view.CanImport = d.owner == nil
	d.mu.Unlock()
	if d.publicDirectory != nil {
		items, err := d.publicDirectory.List(r.Context())
		if err != nil {
			view.Error = "The public mesh directory is temporarily unavailable."
			renderPublicDiscovery(w, http.StatusBadGateway, view)
			return
		}
		view.Listings = items
		view.AtLimit = len(items) == meshregistry.PageLimit
	}
	renderPublicDiscovery(w, http.StatusOK, view)
}

func (d *devicePortal) publicListingView() (publicDiscoveryView, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.owner == nil || d.owner.Mode != "public" {
		return publicDiscoveryView{}, false
	}
	return publicDiscoveryView{
		Owner: true, Name: d.owner.Name, Token: d.token, Configured: d.publicDirectory != nil,
	}, true
}

func (d *devicePortal) managePublicListing(w http.ResponseWriter, r *http.Request) {
	view, ok := d.publicListingView()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if d.publicDirectory == nil {
		renderPublicDiscovery(w, http.StatusOK, view)
		return
	}
	desc, err := cluster.ReadDescriptor(d.author())
	if err != nil {
		view.Error = "Could not read the local cluster identity."
		renderPublicDiscovery(w, http.StatusInternalServerError, view)
		return
	}
	item, err := d.publicDirectory.Get(r.Context(), desc.Body.ID)
	if err == nil {
		view.PublishedUntil = item.Body.ExpiresAt.Local().Format("02 Jan 2006, 15:04 MST")
	} else if !errors.Is(err, meshregistry.ErrNotFound) {
		view.Error = "Could not check the listing in the public directory."
		renderPublicDiscovery(w, http.StatusBadGateway, view)
		return
	}
	renderPublicDiscovery(w, http.StatusOK, view)
}

func (d *devicePortal) changePublicListing(w http.ResponseWriter, r *http.Request) {
	view, ok := d.publicListingView()
	if !ok || d.publicDirectory == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if r.ParseForm() != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
		http.Error(w, "Invalid discovery form", http.StatusForbidden)
		return
	}
	action := r.PostForm.Get("action")
	if action != "publish" && action != "withdraw" {
		http.Error(w, "Choose publish or withdraw", http.StatusBadRequest)
		return
	}
	item, err := cluster.SignPublicListing(d.author(), time.Now(), action == "withdraw")
	if err != nil {
		view.Error = "Could not prepare the listing. Check the cluster name and model aliases in the local catalog."
		renderPublicDiscovery(w, http.StatusUnprocessableEntity, view)
		return
	}
	if err := d.publicDirectory.Publish(r.Context(), item); err != nil {
		view.Error = "The directory could not apply this change. Reload the page and try again."
		renderPublicDiscovery(w, http.StatusBadGateway, view)
		return
	}
	http.Redirect(w, r, "/cluster/discovery", http.StatusSeeOther)
}

func renderPublicDiscovery(w http.ResponseWriter, status int, view publicDiscoveryView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = publicDiscoveryPage.Execute(w, view)
}
