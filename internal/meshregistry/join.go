package meshregistry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const maxJoinBytes = 256 << 10
const joinPath = "/v1/joins"

type JoinRecord struct {
	Request cluster.PublicJoinRequest `json:"request"`
	Reply   cluster.PublicJoinReply   `json:"reply"`
}

type JoinStore interface {
	SetJoinPolicy(context.Context, cluster.PublicJoinCommand, time.Time) error
	JoinPolicy(context.Context, string, time.Time) (bool, error)
	CreateJoin(context.Context, cluster.PublicJoinRequest, time.Time) error
	GetJoin(context.Context, string, string, time.Time) (JoinRecord, error)
	ListJoins(context.Context, string, time.Time) ([]JoinRecord, error)
	DecideJoin(context.Context, string, string, cluster.PublicJoinReply, time.Time) error
}

func registerJoinRoutes(mux *http.ServeMux, listings Store, joins JoinStore) {
	mux.HandleFunc("GET "+joinPath+"/{cluster}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("cluster")
		if !validID(id) {
			http.NotFound(w, r)
			return
		}
		enabled, err := joins.JoinPolicy(r.Context(), id, time.Now())
		if err != nil {
			storeError(w, err)
			return
		}
		writeJSON(w, enabled)
	})
	mux.HandleFunc("POST "+joinPath+"/{cluster}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("cluster")
		now := time.Now()
		var request cluster.PublicJoinRequest
		if !validID(id) || decodeJSON(http.MaxBytesReader(w, r.Body, 8192), &request) != nil ||
			request.ClusterID != id || request.Verify(now) != nil {
			http.Error(w, "Invalid public join request", http.StatusBadRequest)
			return
		}
		listing, err := listings.Get(r.Context(), id)
		if errors.Is(err, ErrNotFound) || (err == nil && (listing.Verify(now) != nil ||
			listing.Body.ClusterID != id || listing.Body.Withdrawn ||
			listing.Body.Details.InviteRequests != "accepting")) {
			http.Error(w, "This mesh is not accepting directory joins", http.StatusForbidden)
			return
		}
		if err != nil {
			storeError(w, err)
			return
		}
		enabled, err := joins.JoinPolicy(r.Context(), id, now)
		if err != nil {
			storeError(w, err)
			return
		}
		if !enabled {
			http.Error(w, "This mesh is not accepting directory joins", http.StatusForbidden)
			return
		}
		if !request.Matches(listing.Body.Details.MinimumWorker) {
			http.Error(w, "This device’s contribution does not meet the listed minimums", http.StatusUnprocessableEntity)
			return
		}
		writeJoinChange(w, joins.CreateJoin(r.Context(), request, now))
	})
	mux.HandleFunc("GET "+joinPath+"/{cluster}/{request}", func(w http.ResponseWriter, r *http.Request) {
		id, request := r.PathValue("cluster"), r.PathValue("request")
		if !validID(id) || !validID(request) {
			http.NotFound(w, r)
			return
		}
		row, err := joins.GetJoin(r.Context(), id, request, time.Now())
		if errors.Is(err, ErrNotFound) {
			http.NotFound(w, r)
		} else if err != nil {
			storeError(w, err)
		} else {
			writeJSON(w, row.Reply)
		}
	})
	mux.HandleFunc("POST "+joinPath+"/{cluster}/owner", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("cluster")
		now := time.Now()
		var command cluster.PublicJoinCommand
		if decodeJSON(http.MaxBytesReader(w, r.Body, maxJoinBytes), &command) != nil ||
			command.Body.ClusterID != id || command.Verify(now) != nil {
			http.Error(w, "Invalid directory owner authorization", http.StatusForbidden)
			return
		}
		if command.Body.Action == "policy" {
			writeJoinChange(w, joins.SetJoinPolicy(r.Context(), command, now))
			return
		}
		if command.Body.Action == "list" {
			rows, err := joins.ListJoins(r.Context(), id, now)
			if err != nil {
				storeError(w, err)
				return
			}
			writeJSON(w, rows)
			return
		}
		if !validID(command.Body.RequestID) {
			http.NotFound(w, r)
			return
		}
		writeJoinChange(w, joins.DecideJoin(r.Context(), id, command.Body.RequestID, command.Body.Reply, now))
	})
}

func writeJoinChange(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrNotFound):
		http.Error(w, "Join request expired or unavailable", http.StatusNotFound)
	case errors.Is(err, ErrNewerListing):
		http.Error(w, "Join request already decided or queue slot occupied", http.StatusConflict)
	default:
		storeError(w, err)
	}
}

func (c *Client) JoinEnabled(ctx context.Context, id string) (bool, error) {
	var allowed bool
	if !validID(id) {
		return false, ErrNotFound
	}
	err := c.joinRequest(ctx, http.MethodGet, joinPath+"/"+id, nil, &allowed)
	return allowed, err
}

func (c *Client) SubmitJoin(ctx context.Context, r cluster.PublicJoinRequest) error {
	return c.joinRequest(ctx, http.MethodPost, joinPath+"/"+r.ClusterID, r, nil)
}

func (c *Client) JoinReply(ctx context.Context, id, request string) (cluster.PublicJoinReply, error) {
	var reply cluster.PublicJoinReply
	if !validID(id) || !validID(request) {
		return reply, ErrNotFound
	}
	err := c.joinRequest(ctx, http.MethodGet, joinPath+"/"+id+"/"+request, nil, &reply)
	return reply, err
}

func (c *Client) OwnerJoins(ctx context.Context, cmd cluster.PublicJoinCommand) ([]JoinRecord, error) {
	var rows []JoinRecord
	err := c.joinRequest(ctx, http.MethodPost, joinPath+"/"+cmd.Body.ClusterID+"/owner", cmd, &rows)
	return rows, err
}

func (c *Client) OwnerJoinDecision(ctx context.Context, cmd cluster.PublicJoinCommand) error {
	return c.joinRequest(ctx, http.MethodPost, joinPath+"/"+cmd.Body.ClusterID+"/owner", cmd, nil)
}

func (c *Client) joinRequest(ctx context.Context, method, path string, value, dst any) error {
	var raw []byte
	if value != nil {
		var err error
		raw, err = json.Marshal(value)
		if err != nil {
			return err
		}
	}
	return c.request(ctx, method, path, raw, dst, maxJoinBytes)
}
