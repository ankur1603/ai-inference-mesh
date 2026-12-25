package meshregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const joinCollection = "mesh_public_join_requests_v1"

type firestoreJoinDocument struct {
	UpdateTime string `json:"updateTime,omitempty"`
	Fields     struct {
		Record struct {
			String string `json:"stringValue"`
		} `json:"record"`
		PendingUntil struct {
			Time time.Time `json:"timestampValue"`
		} `json:"pending_until"`
		ExpiresAt struct {
			Time time.Time `json:"timestampValue"`
		} `json:"expires_at"`
	} `json:"fields"`
}

func joinParent(clusterID string) string {
	return "/" + listingCollection + "/" + clusterID
}

func joinDocument(clusterID, id string) string {
	// Bound writes to 4096 slots per listed mesh, even if someone submits many
	// requests. A live slot can be retried only by the same request.
	return joinParent(clusterID) + "/" + joinCollection + "/" + id[:3]
}

func (d firestoreJoinDocument) record() (JoinRecord, error) {
	var record JoinRecord
	err := json.Unmarshal([]byte(d.Fields.Record.String), &record)
	return record, err
}

func firestoreJoin(record JoinRecord) (firestoreJoinDocument, error) {
	var doc firestoreJoinDocument
	raw, err := json.Marshal(record)
	doc.Fields.Record.String = string(raw)
	doc.Fields.ExpiresAt.Time = record.Request.ExpiresAt
	doc.Fields.PendingUntil.Time = record.Request.ExpiresAt
	if record.Reply.Decision != "" {
		doc.Fields.PendingUntil.Time = time.Unix(0, 0).UTC()
	}
	return doc, err
}

func (f *Firestore) CreateJoin(ctx context.Context, request cluster.PublicJoinRequest, now time.Time) error {
	path := joinDocument(request.ClusterID, request.ID)
	next, err := firestoreJoin(JoinRecord{Request: request})
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 3; attempt++ {
		var current firestoreJoinDocument
		err := f.request(ctx, http.MethodGet, path, nil, &current)
		precondition := "?currentDocument.exists=false"
		if err == nil {
			prior, err := current.record()
			if err != nil {
				return err
			}
			if prior.Request.ExpiresAt.After(now) {
				if prior.Request == request {
					return nil
				}
				return ErrNewerListing
			}
			precondition = "?currentDocument.updateTime=" + url.QueryEscape(current.UpdateTime)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := f.request(ctx, http.MethodPatch, path+precondition, next, nil); !errors.Is(err, ErrNewerListing) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return ErrNewerListing
}

func (f *Firestore) GetJoin(ctx context.Context, clusterID, id string, now time.Time) (JoinRecord, error) {
	var doc firestoreJoinDocument
	if err := f.request(ctx, http.MethodGet, joinDocument(clusterID, id), nil, &doc); err != nil {
		return JoinRecord{}, err
	}
	row, err := doc.record()
	if err != nil {
		return row, err
	}
	if row.Request.ClusterID != clusterID || row.Request.ID != id || row.Request.Verify(now) != nil {
		return row, ErrNotFound
	}
	return row, nil
}

func (f *Firestore) ListJoins(ctx context.Context, clusterID string, now time.Time) ([]JoinRecord, error) {
	query := map[string]any{"structuredQuery": map[string]any{
		"from": []map[string]string{{"collectionId": joinCollection}},
		"where": map[string]any{"fieldFilter": map[string]any{
			"field": map[string]string{"fieldPath": "pending_until"}, "op": "GREATER_THAN",
			"value": map[string]time.Time{"timestampValue": now.UTC()},
		}},
		"limit": PageLimit,
	}}
	var response []struct {
		Document *firestoreJoinDocument `json:"document"`
	}
	if err := f.request(ctx, http.MethodPost, joinParent(clusterID)+":runQuery", query, &response); err != nil {
		return nil, err
	}
	rows := make([]JoinRecord, 0, len(response))
	for _, item := range response {
		if item.Document == nil {
			continue
		}
		row, err := item.Document.record()
		if err != nil {
			return nil, err
		}
		if row.Request.ClusterID == clusterID && row.Reply.Decision == "" && row.Request.Verify(now) == nil {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (f *Firestore) DecideJoin(ctx context.Context, clusterID, id string, reply cluster.PublicJoinReply, now time.Time) error {
	path := joinDocument(clusterID, id)
	for attempt := 0; attempt < 3; attempt++ {
		var doc firestoreJoinDocument
		if err := f.request(ctx, http.MethodGet, path, nil, &doc); err != nil {
			return err
		}
		row, err := doc.record()
		if err != nil {
			return err
		}
		if row.Request.ClusterID != clusterID || row.Request.ID != id || row.Request.Verify(now) != nil {
			return ErrNotFound
		}
		if row.Reply.Decision != "" {
			if row.Reply.Decision == reply.Decision && bytes.Equal(row.Reply.Sealed, reply.Sealed) {
				return nil
			}
			return ErrNewerListing
		}
		row.Reply = reply
		next, err := firestoreJoin(row)
		if err != nil {
			return err
		}
		if err := f.request(ctx, http.MethodPatch, path+"?currentDocument.updateTime="+url.QueryEscape(doc.UpdateTime), next, nil); !errors.Is(err, ErrNewerListing) {
			return err
		}
	}
	return ErrNewerListing
}

const joinPolicyCollection = "mesh_public_join_policy_v1"

type firestoreJoinPolicy struct {
	UpdateTime string `json:"updateTime,omitempty"`
	Fields     struct {
		Accepting struct {
			Bool bool `json:"booleanValue"`
		} `json:"accepting"`
		CommandUntil struct {
			Time time.Time `json:"timestampValue"`
		} `json:"command_until"`
		ExpiresAt struct {
			Time time.Time `json:"timestampValue"`
		} `json:"expires_at"`
	} `json:"fields"`
}

func (f *Firestore) JoinPolicy(ctx context.Context, id string, now time.Time) (bool, error) {
	var doc firestoreJoinPolicy
	err := f.request(ctx, http.MethodGet, "/"+joinPolicyCollection+"/"+id, nil, &doc)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return doc.Fields.Accepting.Bool && now.Before(doc.Fields.ExpiresAt.Time), nil
}

func (f *Firestore) SetJoinPolicy(ctx context.Context, cmd cluster.PublicJoinCommand, now time.Time) error {
	path := "/" + joinPolicyCollection + "/" + cmd.Body.ClusterID
	var next firestoreJoinPolicy
	next.Fields.Accepting.Bool = cmd.Body.Accepting
	next.Fields.CommandUntil.Time = cmd.Body.ExpiresAt
	next.Fields.ExpiresAt.Time = now.UTC().Add(cluster.PublicListingLifetime)
	for attempt := 0; attempt < 3; attempt++ {
		var current firestoreJoinPolicy
		err := f.request(ctx, http.MethodGet, path, nil, &current)
		precondition := "?currentDocument.exists=false"
		if err == nil {
			if current.Fields.Accepting.Bool == cmd.Body.Accepting && current.Fields.CommandUntil.Time.Equal(cmd.Body.ExpiresAt) {
				return nil
			}
			if !cmd.Body.ExpiresAt.After(current.Fields.CommandUntil.Time) {
				return ErrNewerListing
			}
			precondition = "?currentDocument.updateTime=" + url.QueryEscape(current.UpdateTime)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := f.request(ctx, http.MethodPatch, path+precondition, next, nil); !errors.Is(err, ErrNewerListing) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return ErrNewerListing
}
