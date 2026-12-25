package meshregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"ai-inference-mesh/internal/cluster"
)

const listingCollection = "public_mesh_listings_v1"
const serviceTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"

type Firestore struct {
	base, tokenURL string
	http           *http.Client
	mu             sync.Mutex
	token          string
	tokenExpiry    time.Time
}

func NewFirestore(project, database string) *Firestore {
	return &Firestore{
		base: "https://firestore.googleapis.com/v1/projects/" + url.PathEscape(project) +
			"/databases/" + url.PathEscape(database) + "/documents",
		tokenURL: serviceTokenURL,
		http: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

type firestoreDocument struct {
	UpdateTime string `json:"updateTime,omitempty"`
	Fields     struct {
		PurposeTags struct {
			Array struct {
				Values []map[string]string `json:"values,omitempty"`
			} `json:"arrayValue"`
		} `json:"purpose_tags"`
		Listing struct {
			String string `json:"stringValue"`
		} `json:"listing"`
		VisibleUntil struct {
			Time time.Time `json:"timestampValue"`
		} `json:"visible_until"`
		ExpiresAt struct {
			Time time.Time `json:"timestampValue"`
		} `json:"expires_at"`
	} `json:"fields"`
}

func (d firestoreDocument) listing() (cluster.PublicListing, error) {
	var item cluster.PublicListing
	err := json.Unmarshal([]byte(d.Fields.Listing.String), &item)
	return item, err
}

func (f *Firestore) Get(ctx context.Context, id string) (cluster.PublicListing, error) {
	var doc firestoreDocument
	err := f.request(ctx, http.MethodGet, "/"+listingCollection+"/"+id, nil, &doc)
	if err != nil {
		return cluster.PublicListing{}, err
	}
	return doc.listing()
}

func (f *Firestore) Put(ctx context.Context, item cluster.PublicListing) error {
	path := "/" + listingCollection + "/" + item.Body.ClusterID
	payload, err := json.Marshal(item)
	if err != nil {
		return err
	}
	var next firestoreDocument
	next.Fields.Listing.String = string(payload)
	for _, tag := range item.Body.PurposeTags() {
		next.Fields.PurposeTags.Array.Values = append(next.Fields.PurposeTags.Array.Values, map[string]string{"stringValue": tag})
	}
	next.Fields.VisibleUntil.Time = item.Body.ExpiresAt
	// Retain the withdrawal long enough to reject every superseded listing.
	next.Fields.ExpiresAt.Time = item.Body.ExpiresAt
	if item.Body.Withdrawn {
		next.Fields.VisibleUntil.Time = time.Unix(0, 0).UTC()
	}
	for attempt := 0; attempt < 3; attempt++ {
		var current firestoreDocument
		err := f.request(ctx, http.MethodGet, path, nil, &current)
		precondition := "?currentDocument.exists=false"
		if err == nil {
			prior, err := current.listing()
			if err != nil {
				return err
			}
			if bytes.Equal(prior.Signature, item.Signature) {
				return nil
			}
			if !item.Body.IssuedAt.After(prior.Body.IssuedAt) {
				return ErrNewerListing
			}
			precondition = "?currentDocument.updateTime=" + url.QueryEscape(current.UpdateTime)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		err = f.request(ctx, http.MethodPatch, path+precondition, next, nil)
		if !errors.Is(err, ErrNewerListing) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return ErrNewerListing
}

func (f *Firestore) List(ctx context.Context, now time.Time, purpose string) ([]cluster.PublicListing, error) {
	filter := map[string]any{"fieldFilter": map[string]any{
		"field": map[string]string{"fieldPath": "visible_until"}, "op": "GREATER_THAN",
		"value": map[string]time.Time{"timestampValue": now.UTC()},
	}}
	if purpose != "" {
		filter = map[string]any{"compositeFilter": map[string]any{
			"op": "AND",
			"filters": []map[string]any{filter, {"fieldFilter": map[string]any{
				"field": map[string]string{"fieldPath": "purpose_tags"}, "op": "ARRAY_CONTAINS",
				"value": map[string]string{"stringValue": purpose},
			}}},
		}}
	}
	query := map[string]any{"structuredQuery": map[string]any{
		"from":    []map[string]string{{"collectionId": listingCollection}},
		"where":   filter,
		"orderBy": []map[string]any{{"field": map[string]string{"fieldPath": "visible_until"}, "direction": "DESCENDING"}},
		"limit":   PageLimit,
	}}
	var rows []struct {
		Document *firestoreDocument `json:"document"`
	}
	if err := f.request(ctx, http.MethodPost, ":runQuery", query, &rows); err != nil {
		return nil, err
	}
	items := make([]cluster.PublicListing, 0, len(rows))
	for _, row := range rows {
		if row.Document != nil {
			item, err := row.Document.listing()
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
	}
	return items, nil
}

func (f *Firestore) request(ctx context.Context, method, path string, body, dst any) error {
	token, err := f.accessToken(ctx)
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, f.base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed ||
		(method == http.MethodPatch && resp.StatusCode == http.StatusBadRequest && preconditionFailure(resp.Body)) {
		return ErrNewerListing
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Firestore returned HTTP %d", resp.StatusCode)
	}
	if dst != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 2*maxListingBytes*PageLimit)).Decode(dst)
	}
	return nil
}

func preconditionFailure(body io.Reader) bool {
	var response struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	return json.NewDecoder(io.LimitReader(body, 4096)).Decode(&response) == nil && response.Error.Status == "FAILED_PRECONDITION"
}

func (f *Firestore) accessToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && time.Until(f.tokenExpiry) > time.Minute {
		return f.token, nil
	}
	now := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.tokenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := f.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Metadata-Flavor") != "Google" {
		return "", errors.New("could not obtain Cloud Run service identity")
	}
	var result struct {
		Token     string `json:"access_token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&result) != nil ||
		strings.TrimSpace(result.Token) == "" || result.ExpiresIn <= 0 {
		return "", errors.New("invalid Cloud Run service identity response")
	}
	f.token = result.Token
	f.tokenExpiry = now.Add(time.Duration(result.ExpiresIn) * time.Second)
	return f.token, nil
}
