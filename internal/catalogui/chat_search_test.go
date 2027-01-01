package catalogui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type searchTransport func(*http.Request) (*http.Response, error)

func (f searchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChatSearch(t *testing.T) {
	provider := newBraveSearch("test-key")
	calls := 0
	provider.client.Transport = searchTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host != "api.search.brave.com" || req.URL.Path != "/res/v1/llm/context" ||
			req.URL.Query().Get("q") != "Go release & notes" || req.Header.Get("X-Subscription-Token") != "test-key" {
			t.Fatalf("unexpected provider request %s", req.URL)
		}
		payload := `{"grounding":{"generic":[
			{"title":"Go release notes","url":"https://go.dev/doc/devel/release","snippets":["Go release history."]},
			{"title":"Duplicate","url":"https://go.dev/doc/devel/release","snippets":["Duplicate"]},
			{"title":"Invalid","url":"javascript:alert(1)","snippets":["Invalid"]},
			{"title":"Empty","url":"https://go.dev/empty","snippets":[]},
			{"title":"Go blog","url":"https://go.dev/blog/","snippets":["More information."]}
		]}}`
		status := http.StatusOK
		if calls == 2 {
			status, payload = http.StatusTooManyRequests, "test-key"
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})
	handler := chatSearchHandler(provider.search)
	for _, tc := range []struct {
		name, url, origin, remote, body string
		status                          int
	}{
		{"cross-origin", "http://localhost:8086", "https://example.org", "127.0.0.1:33333", `{"query":"Go release & notes"}`, 403},
		{"missing origin", "http://localhost:8086", "", "127.0.0.1:33333", `{"query":"Go release & notes"}`, 403},
		{"external host", "http://example.org", "http://example.org", "127.0.0.1:33333", `{"query":"Go release & notes"}`, 403},
		{"nonlocal remote", "http://localhost:8086", "http://localhost:8086", "192.0.2.1:33333", `{"query":"Go release & notes"}`, 403},
		{"extra payload", "http://localhost:8086", "http://localhost:8086", "127.0.0.1:33333", `{"query":"Go release & notes","message":"private"}`, 400},
		{"oversize query", "http://localhost:8086", "http://localhost:8086", "127.0.0.1:33333", `{"query":"` + strings.Repeat("a", 601) + `"}`, 400},
		{"search", "http://localhost:8086", "http://localhost:8086", "127.0.0.1:33333", `{"query":" Go release & notes "}`, 200},
		{"provider error", "http://[::1]:8086", "http://[::1]:8086", "[::1]:33333", `{"query":"Go release & notes"}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.url+"/catalog/chat/search", strings.NewReader(tc.body))
			req.RemoteAddr = tc.remote
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			handler(res, req)
			body := res.Body.String()
			if res.Code != tc.status || strings.Contains(body, "test-key") {
				t.Fatalf("search response %d %s", res.Code, body)
			}
			if res.Code == 200 {
				want := `[{"title":"Go release notes","url":"https://go.dev/doc/devel/release","excerpt":"Go release history."},{"title":"Go blog","url":"https://go.dev/blog/","excerpt":"More information."}]`
				if strings.TrimSpace(body) != want || res.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("unexpected sources %s", body)
				}
			}
		})
	}
	if calls != 2 {
		t.Fatalf("provider received %d requests, want 2", calls)
	}
}
