package catalogui

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"html/template"
	"io"
	"net/http"

	"ai-inference-mesh/internal/cluster"
)

//go:embed join.html
var joinHTML string

var joinPage = template.Must(ParseDevicePage(template.New("join"), joinHTML))

type joinView struct {
	Navigation                 Navigation
	NodeName, ClusterID, Token string
	ClusterName, Error         string
}

func JoinPortal(state string) http.Handler {
	token := rand.Text()
	render := func(w http.ResponseWriter, r *http.Request, status int, view joinView) {
		view.Navigation = PortalNavigation(r.Context(), "Join cluster")
		view.Token = token
		var body bytes.Buffer
		if err := joinPage.Execute(&body, view); err != nil {
			http.Error(w, "Could not render cluster join", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", devicePageCSP)
		w.WriteHeader(status)
		_, _ = body.WriteTo(w)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /join", func(w http.ResponseWriter, r *http.Request) {
		profile, err := cluster.ReadProfile(state)
		if err != nil {
			render(w, r, http.StatusInternalServerError, joinView{Error: err.Error()})
			return
		}
		render(w, r, http.StatusOK, joinView{NodeName: profile.Name})
	})
	mux.HandleFunc("POST /join", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 80<<10)
		if err := r.ParseMultipartForm(80 << 10); err != nil {
			http.Error(w, "Expected a signed cluster descriptor and cluster ID", http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()
		if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(token)) != 1 {
			http.Error(w, "Join form expired or invalid. Reload the page and try again.", http.StatusForbidden)
			return
		}
		view := joinView{NodeName: r.PostForm.Get("node_name"), ClusterID: r.PostForm.Get("cluster_id")}
		file, _, err := r.FormFile("descriptor")
		if err != nil {
			view.Error = "Choose the cluster.json file you received."
			render(w, r, http.StatusBadRequest, view)
			return
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
		if err != nil {
			http.Error(w, "Could not read the signed cluster descriptor", http.StatusBadRequest)
			return
		}
		descriptor, err := cluster.JoinRecord(state, raw, view.ClusterID, view.NodeName)
		if err != nil {
			view.Error = err.Error()
			render(w, r, http.StatusUnprocessableEntity, view)
			return
		}
		profile, err := cluster.ReadProfile(state)
		if err != nil {
			http.Error(w, "Joined the cluster but could not read the node profile", http.StatusInternalServerError)
			return
		}
		view.NodeName, view.ClusterName = profile.Name, descriptor.Body.Name
		render(w, r, http.StatusOK, view)
	})
	return mux
}
