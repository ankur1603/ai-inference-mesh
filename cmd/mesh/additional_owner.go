package main

import (
	"net/http"

	"ai-inference-mesh/internal/catalogui"
)

func (d *devicePortal) serveNewOwner(w http.ResponseWriter, r *http.Request) {
	view := meshHomeView{Details: true, Cluster: "Create cluster", Token: d.token, ConfirmCreate: true}
	view.Navigation = catalogui.PortalNavigation(r.Context(), "Create cluster")
	renderMeshHome(w, view)
}
