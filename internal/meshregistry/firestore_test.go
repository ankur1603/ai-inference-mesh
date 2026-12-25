package meshregistry

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestDirectoryFirestoreLifecycle(t *testing.T) {
	var stored *firestoreDocument
	now := time.Now()
	dir := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(dir, "Phone and Mac mesh", nil)
	if err != nil {
		t.Fatal(err)
	}

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.Header.Get("Metadata-Flavor") != "Google" {
				t.Error("missing service identity header")
			}
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":3600}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing Firestore authorization")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/documents:runQuery":
			var query map[string]json.RawMessage
			if json.NewDecoder(r.Body).Decode(&query) != nil || !bytes.Contains(query["structuredQuery"], []byte(listingCollection)) {
				t.Error("missing structured query for the listing collection")
			}
			rows := []map[string]any{{"readTime": now}}
			if stored != nil && stored.Fields.VisibleUntil.Time.After(now) {
				raw := query["structuredQuery"]
				if !bytes.Contains(raw, []byte("ARRAY_CONTAINS")) ||
					(bytes.Contains(raw, []byte("Coding")) && len(stored.Fields.PurposeTags.Array.Values) == 1 &&
						stored.Fields.PurposeTags.Array.Values[0]["stringValue"] == "Coding") {
					rows[0]["document"] = stored
				}
			}
			_ = json.NewEncoder(w).Encode(rows)
		case r.URL.Path == "/documents/"+listingCollection+"/"+desc.Body.ID && r.Method == http.MethodGet:
			if stored == nil {
				w.WriteHeader(http.StatusNotFound)
			} else {
				_ = json.NewEncoder(w).Encode(stored)
			}
		case r.URL.Path == "/documents/"+listingCollection+"/"+desc.Body.ID && r.Method == http.MethodPatch:
			var incoming firestoreDocument
			if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			q := r.URL.Query()
			if (stored == nil && q.Get("currentDocument.exists") != "false") ||
				(stored != nil && q.Get("currentDocument.updateTime") != stored.UpdateTime) {
				t.Error("write missing the required Firestore precondition")
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			incoming.UpdateTime = now.Format(time.RFC3339Nano)
			stored = &incoming
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected Firestore request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()
	db := NewFirestore("test", "(default)")
	db.base, db.tokenURL = fake.URL+"/documents", fake.URL+"/token"
	server := httptest.NewServer(Handler(db))
	defer server.Close()
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	emptyDetails := cluster.PublicListingDetails{ModelTags: map[string]string{}, Tags: []string{}}
	untagged, err := cluster.SignPublicListing(dir, now.Add(-time.Millisecond), false, emptyDetails)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Publish(ctx, untagged); err != nil {
		t.Fatalf("publish untagged listing: %v", err)
	}
	listing, err := cluster.SignPublicListing(dir, now, false, cluster.PublicListingDetails{Tags: []string{"Coding"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Publish(ctx, listing); err != nil {
		t.Fatal(err)
	}
	got, err := client.List(ctx, "")
	if err != nil || len(got) != 1 || got[0].Body.Name != "Phone and Mac mesh" {
		t.Fatalf("listing = %+v, %v", got, err)
	}
	if got, err := client.List(ctx, "Coding"); err != nil || len(got) != 1 {
		t.Fatalf("coding listings = %+v, %v", got, err)
	}
	if got, err := client.List(ctx, "Translation"); err != nil || len(got) != 0 {
		t.Fatalf("translation listings = %+v, %v", got, err)
	}
	tampered := listing
	tampered.Body.Details.Tags = []string{"Translation"}
	if err := client.Publish(ctx, tampered); err == nil {
		t.Fatal("accepted tampered listing")
	}
	raw, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/v1/listings/"+desc.Body.ID, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("directory accepted tampered listing: HTTP %d", resp.StatusCode)
	}
	withdraw, err := cluster.SignPublicListing(dir, now.Add(time.Millisecond), true, cluster.PublicListingDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Publish(ctx, withdraw); err != nil {
		t.Fatal(err)
	}
	if err := client.Publish(ctx, withdraw); err != nil {
		t.Fatalf("repeating withdrawal: %v", err)
	}
	if err := client.Publish(ctx, listing); err != ErrNewerListing {
		t.Fatalf("replaying published listing after withdrawal: %v", err)
	}
	if _, err := client.Get(ctx, desc.Body.ID); err != ErrNotFound {
		t.Fatalf("reading withdrawn listing: %v", err)
	}
	if got, err := client.List(ctx, ""); err != nil || len(got) != 0 {
		t.Fatalf("listings after withdrawal = %+v, %v", got, err)
	}
	if err := listing.Verify(now.Add(cluster.PublicListingLifetime)); err == nil {
		t.Fatal("expired listing was accepted")
	}
}
