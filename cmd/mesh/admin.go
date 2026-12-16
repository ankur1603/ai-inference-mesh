package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ai-inference-mesh/internal/cluster"
)

type localAdmin struct {
	password [sha256.Size]byte
	disabled bool
}

// loadPortalAdmin is for portals served by loopback-only listeners.
func loadPortalAdmin(dir string) (localAdmin, error) {
	if os.Getenv("MESH_LOCAL_UI_NO_AUTH") == "1" {
		return localAdmin{disabled: true}, nil
	}
	return loadLocalAdmin(dir)
}

func loadLocalAdmin(dir string) (localAdmin, error) {
	path := filepath.Join(dir, "admin.token")
	lock, err := portalLock(context.Background(), dir, ".admin-token.lock")
	if err != nil {
		return localAdmin{}, err
	}
	defer lock.Close()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := cluster.WritePrivate(path, []byte(rand.Text()+"\n")); err != nil {
			return localAdmin{}, err
		}
		info, err = os.Lstat(path)
	}
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return localAdmin{}, fmt.Errorf("%s must be a private regular file", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return localAdmin{}, err
	}
	password := strings.TrimSpace(string(raw))
	if len(password) < 24 {
		return localAdmin{}, errors.New("admin.token must contain a strong administrator password")
	}
	return localAdmin{password: sha256.Sum256([]byte(password))}, nil
}

func (a localAdmin) protect(next http.Handler) http.Handler {
	if a.disabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		provided := sha256.Sum256([]byte(password))
		if !ok || user != "mesh" || subtle.ConstantTimeCompare(provided[:], a.password[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Basic realm=\"Mesh administration\", charset=\"UTF-8\"")
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Mesh administrator credentials required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
