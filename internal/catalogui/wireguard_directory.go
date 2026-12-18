package catalogui

import (
	"encoding/json"
	"net/http"
	"net/url"

	"ai-inference-mesh/internal/cluster"
)

func DirectoryForm(form url.Values) cluster.WireGuardDirectory {
	return cluster.WireGuardDirectory{
		PrimaryURL:   form.Get("directory_primary"),
		BackupURL:    form.Get("directory_backup"),
		AuthorityKey: form.Get("directory_authority"),
	}
}

func DownloadWireGuardDirectory(w http.ResponseWriter, r *http.Request, directory cluster.WireGuardDirectory) {
	if !directory.Configured() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="mesh-wireguard-directory.json"`)
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(directory)
}
