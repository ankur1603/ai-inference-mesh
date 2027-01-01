package meshregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
)

type Client struct {
	base string
	http *http.Client
}

func NewClient(raw string) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, fmt.Errorf("use an HTTPS directory URL, or a loopback HTTP URL for development")
	}
	return &Client{
		base: strings.TrimRight(u.String(), "/"),
		http: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// ShareURL omits local-development HTTP endpoints from portable invites.
func (c *Client) ShareURL() string {
	if c == nil || !strings.HasPrefix(c.base, "https://") {
		return ""
	}
	return c.base
}

func (c *Client) List(ctx context.Context, purpose string) ([]cluster.PublicListing, error) {
	var query string
	if purpose != "" {
		if !cluster.ValidPublicPurpose(purpose) {
			return nil, fmt.Errorf("unknown purpose tag")
		}
		query = "?purpose=" + url.QueryEscape(purpose)
	}
	var listings []cluster.PublicListing
	if err := c.request(ctx, http.MethodGet, "/v1/listings"+query, nil, &listings, maxListingBytes*PageLimit); err != nil {
		return nil, err
	}
	now := time.Now()
	active := make([]cluster.PublicListing, 0, len(listings))
	seen := make(map[string]bool)
	for _, item := range listings {
		if !item.Body.Withdrawn && item.Verify(now) == nil && !seen[item.Body.ClusterID] && len(active) < PageLimit &&
			(purpose == "" || slices.Contains(item.Body.PurposeTags(), purpose)) {
			active = append(active, item)
			seen[item.Body.ClusterID] = true
		}
	}
	return active, nil
}

func (c *Client) Get(ctx context.Context, id string) (cluster.PublicListing, error) {
	var item cluster.PublicListing
	if !validID(id) {
		return item, ErrNotFound
	}
	if err := c.request(ctx, http.MethodGet, "/v1/listings/"+id, nil, &item, maxListingBytes); err != nil {
		return item, err
	}
	if item.Body.ClusterID != id || item.Body.Withdrawn || item.Verify(time.Now()) != nil {
		return item, fmt.Errorf("directory returned an invalid listing")
	}
	return item, nil
}

func (c *Client) Publish(ctx context.Context, item cluster.PublicListing) error {
	if err := item.Verify(time.Now()); err != nil {
		return err
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodPut, "/v1/listings/"+item.Body.ClusterID, raw, nil, maxListingBytes)
}

func (c *Client) request(ctx context.Context, method, path string, body []byte, dst any, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK && dst != nil:
		reader := &io.LimitedReader{R: resp.Body, N: limit + 1}
		if err := decodeJSON(reader, dst); err != nil {
			return err
		}
		if reader.N == 0 {
			return fmt.Errorf("directory response too large")
		}
		return nil
	case resp.StatusCode == http.StatusNoContent && dst == nil:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode == http.StatusConflict:
		return ErrNewerListing
	default:
		return fmt.Errorf("directory returned HTTP %d", resp.StatusCode)
	}
}
