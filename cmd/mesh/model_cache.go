package main

import (
	"crypto/subtle"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"path/filepath"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/catalogui"
)

//go:embed model_cache.html
var modelCacheHTML string
var modelCachePage = template.Must(catalogui.ParseDevicePage(template.New("model-cache").Funcs(template.FuncMap{"size": cacheSize}), modelCacheHTML))

func cacheSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

type localCacheView struct {
	Name, ID, Problem string
	artifact.CacheReport
}

func (d *devicePortal) modelCache(w http.ResponseWriter, r *http.Request) {
	view := struct {
		Navigation catalogui.Navigation
		Token      string
		Caches     []localCacheView
	}{Navigation: catalogui.PortalNavigation(r.Context(), "Model cache"), Token: d.token}
	roots := map[string]string{"owner": filepath.Join(d.author(), "stage-cache"), "joined": filepath.Join(d.joinState(), "stage-cache")}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil || d.token == "" || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(d.token)) != 1 {
			http.Error(w, "Invalid cache form", http.StatusForbidden)
			return
		}
		root, ok := roots[r.PostForm.Get("cache")]
		action := r.PostForm.Get("action")
		if !ok || (action != "clear" && action != "enable" && action != "disable") {
			http.Error(w, "Invalid cache action", 400)
			return
		}
		if _, err := artifact.ManageStageCache(root, action); err != nil {
			if errors.Is(err, artifact.ErrCacheBusy) {
				http.Error(w, err.Error(), 409)
			} else {
				http.Error(w, "Could not update the cache. Refresh to check the remaining files.", 500)
			}
			return
		}
		http.Redirect(w, r, "/model-cache", http.StatusSeeOther)
		return
	}
	for _, c := range []localCacheView{{Name: "Owner", ID: "owner"}, {Name: "Joined worker", ID: "joined"}} {
		root := roots[c.ID]
		if _, err := os.Lstat(root); os.IsNotExist(err) {
			continue
		}
		report, err := artifact.ManageStageCache(root, "")
		if errors.Is(err, artifact.ErrCacheBusy) {
			c.Problem = "Cache busy. Refresh after the current operation finishes."
		} else if err != nil {
			c.Problem = "Could not read the cache on this device."
		} else {
			c.CacheReport = report
		}
		view.Caches = append(view.Caches, c)
	}
	catalogui.RenderDevicePage(w, 200, modelCachePage, view)
}
