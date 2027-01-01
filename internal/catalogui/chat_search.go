package catalogui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	braveContextURL  = "https://api.search.brave.com/res/v1/llm/context"
	maxSearchSources = 3
)

type chatSource struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Excerpt string `json:"excerpt"`
}

type braveSearch struct {
	key    string
	client *http.Client
}

func newBraveSearch(key string) braveSearch {
	return braveSearch{key: key, client: &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (b braveSearch) search(ctx context.Context, query string) ([]chatSource, error) {
	params := url.Values{
		"q": {query}, "maximum_number_of_urls": {"3"}, "maximum_number_of_tokens": {"1024"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, braveContextURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", b.key)
	req.Header.Set("Cache-Control", "no-cache")
	res, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("search provider rejected the request")
	}
	var data struct {
		Grounding struct {
			Generic []struct {
				Title, URL string
				Snippets   []string
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&data); err != nil {
		return nil, err
	}
	sources := make([]chatSource, 0, maxSearchSources)
	seen := make(map[string]bool)
	for _, item := range data.Grounding.Generic {
		link, err := url.Parse(item.URL)
		if err != nil || (link.Scheme != "https" && link.Scheme != "http") ||
			link.Hostname() == "" || link.User != nil || seen[link.String()] {
			continue
		}
		excerpt := capSearchText(strings.Join(item.Snippets, " "), 850)
		if excerpt == "" {
			continue
		}
		seen[link.String()] = true
		sources = append(sources, chatSource{Title: capSearchText(item.Title, 160), URL: link.String(), Excerpt: excerpt})
		if len(sources) == maxSearchSources {
			break
		}
	}
	return sources, nil
}

func capSearchText(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= limit {
		return text
	}
	for !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func localSearchRequest(r *http.Request) bool {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(remote).IsLoopback() {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = strings.Trim(r.Host, "[]")
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func chatSearchHandler(search func(context.Context, string) ([]chatSource, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if !localSearchRequest(r) || r.Header.Get("Origin") != scheme+"://"+r.Host {
			http.Error(w, "Web search requires the local Mesh chat page.", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		var input struct {
			Query string `json:"query"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if mediaType != "application/json" || decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			http.Error(w, "Provide a JSON search query.", http.StatusBadRequest)
			return
		}
		query := strings.TrimSpace(input.Query)
		if query == "" || utf8.RuneCountInString(query) > 600 || len(strings.Fields(query)) > 75 {
			http.Error(w, "Enter a search query within 600 characters and 75 words.", http.StatusBadRequest)
			return
		}
		sources, err := search(r.Context(), query)
		if err != nil {
			http.Error(w, "Web search is unavailable. Check the provider configuration or try again.", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_ = json.NewEncoder(w).Encode(sources)
	}
}
