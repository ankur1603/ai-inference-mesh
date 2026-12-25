// Package meshregistry implements discovery for opt-in public Mesh listings.
package meshregistry

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const (
	maxListingBytes = 128 << 10
	PageLimit       = 100
)

var ErrNewerListing = errors.New("directory already has a newer listing")
var ErrNotFound = errors.New("public listing not found")

type Store interface {
	Put(context.Context, cluster.PublicListing) error
	Get(context.Context, string) (cluster.PublicListing, error)
	List(context.Context, time.Time, string) ([]cluster.PublicListing, error)
}

func Handler(store Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/listings", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		purpose := r.URL.Query().Get("purpose")
		if purpose != "" && !cluster.ValidPublicPurpose(purpose) {
			http.Error(w, "Unknown purpose tag", http.StatusBadRequest)
			return
		}
		items, err := store.List(r.Context(), now, purpose)
		if err != nil {
			storeError(w, err)
			return
		}
		active := make([]cluster.PublicListing, 0, len(items))
		for _, item := range items {
			if !item.Body.Withdrawn && item.Verify(now) == nil && (purpose == "" || slices.Contains(item.Body.PurposeTags(), purpose)) {
				active = append(active, item)
			}
		}
		writeJSON(w, active)
	})
	mux.HandleFunc("GET /v1/listings/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !validID(id) {
			http.NotFound(w, r)
			return
		}
		item, err := store.Get(r.Context(), id)
		if errors.Is(err, ErrNotFound) || (err == nil && (item.Body.ClusterID != id ||
			item.Body.Withdrawn || item.Verify(time.Now()) != nil)) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			storeError(w, err)
			return
		}
		writeJSON(w, item)
	})
	mux.HandleFunc("PUT /v1/listings/{id}", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxListingBytes)
		var item cluster.PublicListing
		now := time.Now()
		if decodeJSON(r.Body, &item) != nil || item.Body.ClusterID != r.PathValue("id") ||
			item.Body.IssuedAt.Before(now.Add(-2*time.Minute)) || item.Verify(now) != nil {
			http.Error(w, "Invalid, stale, or unsigned listing", http.StatusBadRequest)
			return
		}
		if err := store.Put(r.Context(), item); errors.Is(err, ErrNewerListing) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		} else if err != nil {
			storeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if joins, ok := store.(JoinStore); ok {
		registerJoinRoutes(mux, store, joins)
	}
	return mux
}

func validID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 64 && err == nil && id == strings.ToLower(id)
}

func decodeJSON(r io.Reader, dst any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("unexpected data after JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(value)
}

func storeError(w http.ResponseWriter, err error) {
	log.Printf("public mesh directory storage: %v", err)
	http.Error(w, "Directory storage unavailable", http.StatusServiceUnavailable)
}
