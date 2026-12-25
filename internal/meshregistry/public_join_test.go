package meshregistry

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestDirectoryPublicJoin(t *testing.T) {
	var recordsMu sync.Mutex
	records := make(map[string]json.RawMessage)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Metadata-Flavor", "Google")
			_, _ = w.Write([]byte(`{"access_token":"fixture","expires_in":3600}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing Firestore credentials")
		}
		recordsMu.Lock()
		defer recordsMu.Unlock()
		path := r.URL.Path
		switch r.Method {
		case http.MethodGet:
			doc, ok := records[path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(doc)
		case http.MethodPatch:
			var doc map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			q := r.URL.Query()
			_, exists := records[path]
			if (!exists && q.Get("currentDocument.exists") != "false") ||
				(exists && q.Get("currentDocument.updateTime") != "2026-12-01T00:00:00Z") {
				t.Error("Firestore update missing document precondition")
			}
			doc["updateTime"] = json.RawMessage(`"2026-12-01T00:00:00Z"`)
			records[path], _ = json.Marshal(doc)
			_, _ = w.Write(records[path])
		case http.MethodPost:
			var query json.RawMessage
			if !strings.HasSuffix(path, ":runQuery") || json.NewDecoder(r.Body).Decode(&query) != nil ||
				!bytes.Contains(query, []byte(joinCollection)) || !bytes.Contains(query, []byte("pending_until")) {
				t.Error("expected scoped join queue query")
			}
			prefix := strings.TrimSuffix(path, ":runQuery") + "/" + joinCollection + "/"
			rows := make([]map[string]json.RawMessage, 0)
			for key, doc := range records {
				if strings.HasPrefix(key, prefix) {
					rows = append(rows, map[string]json.RawMessage{"document": doc})
				}
			}
			_ = json.NewEncoder(w).Encode(rows)
		default:
			t.Errorf("unexpected Firestore method %s", r.Method)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	db := NewFirestore("fixture", "(default)")
	db.base, db.tokenURL = fake.URL+"/documents", fake.URL+"/token"
	directory := httptest.NewServer(Handler(db))
	defer directory.Close()
	client, err := NewClient(directory.URL)
	if err != nil {
		t.Fatal(err)
	}
	ownerDir := filepath.Join(t.TempDir(), "owner")
	owner, err := cluster.Create(ownerDir, "Public mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	minimum := cluster.PublicWorkerRequirements{Runtime: "mlx", WeightsMiB: 4096, DiskMiB: 8192, CPUThreads: 2}
	listing, err := cluster.SignPublicListing(ownerDir, now, false, cluster.PublicListingDetails{InviteRequests: "accepting", MinimumWorker: minimum})
	if err != nil || client.Publish(t.Context(), listing) != nil {
		t.Fatalf("publish fixture: %v", err)
	}
	request, _, err := cluster.NewPublicJoinRequest(owner.Body.ID, "Test Mac", minimum, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SubmitJoin(t.Context(), request); err == nil {
		t.Fatal("legacy invite-only listing accepted a directory join")
	}
	sign := func(action, id string, reply cluster.PublicJoinReply, accepting bool, at time.Time) cluster.PublicJoinCommand {
		t.Helper()
		command, err := cluster.SignPublicJoinCommand(ownerDir, action, id, reply, accepting, at)
		if err != nil {
			t.Fatal(err)
		}
		return command
	}
	policy := sign("policy", "", cluster.PublicJoinReply{}, true, now)
	if err := client.OwnerJoinDecision(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	insufficient := request
	insufficient.Resources.WeightsMiB = 512
	if err := client.SubmitJoin(t.Context(), insufficient); err == nil {
		t.Fatal("directory accepted a request below minimum resources")
	}
	for range 2 {
		if err := client.SubmitJoin(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	list := sign("list", "", cluster.PublicJoinReply{}, false, now)
	tampered := list
	tampered.Body.Accepting = true
	if _, err := client.OwnerJoins(t.Context(), tampered); err == nil {
		t.Fatal("accepted a tampered owner command")
	}
	rows, err := client.OwnerJoins(t.Context(), list)
	if err != nil || len(rows) != 1 || rows[0].Request.ID != request.ID {
		t.Fatalf("unexpected queue: %+v, %v", rows, err)
	}
	pending, err := client.JoinReply(t.Context(), request.ClusterID, request.ID)
	if err != nil || pending.Decision != "" {
		t.Fatalf("unexpected pending status: %+v, %v", pending, err)
	}
	secret := []byte("example single-device invite")
	sealed, err := request.SealInvite(secret)
	if err != nil {
		t.Fatal(err)
	}
	approve := sign("decide", request.ID, sealed, false, now)
	for range 2 {
		if err := client.OwnerJoinDecision(t.Context(), approve); err != nil {
			t.Fatal(err)
		}
	}
	reply, err := client.JoinReply(t.Context(), request.ClusterID, request.ID)
	if err != nil || reply.Decision != "approved" || !bytes.Equal(reply.Sealed, sealed.Sealed) || bytes.Contains(reply.Sealed, secret) {
		t.Fatalf("unexpected encrypted status: %+v, %v", reply, err)
	}
	decline := sign("decide", request.ID, cluster.PublicJoinReply{Decision: "declined"}, false, now)
	if err := client.OwnerJoinDecision(t.Context(), decline); err == nil {
		t.Fatal("second decision overwrote the first")
	}
	if err := client.OwnerJoinDecision(t.Context(), sign("policy", "", cluster.PublicJoinReply{}, false, now.Add(time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	if err := client.OwnerJoinDecision(t.Context(), policy); err == nil {
		t.Fatal("replaying old policy re-enabled intake")
	}
	enabled, err := client.JoinEnabled(t.Context(), request.ClusterID)
	if err != nil || enabled {
		t.Fatalf("paused intake = %v, %v", enabled, err)
	}
}
