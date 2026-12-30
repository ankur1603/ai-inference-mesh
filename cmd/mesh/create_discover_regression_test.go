package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJoinedPortalCanOpenCreateFormAndSaveDiscoveryURL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	d := &devicePortal{ctx: ctx, dir: t.TempDir(), token: "form-token", admin: localAdmin{disabled: true}}
	defer func() { cancel(); d.additional.wait() }()
	d.pages.cluster = "First"
	d.pages.handler = http.NotFoundHandler()
	handler := d.routes(nil, nil)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1"+path, nil))
		return w
	}
	if body := get("/").Body.String(); !strings.Contains(body, `href="/create-another">Create cluster`) {
		t.Fatal("missing Create cluster action")
	}
	redirect := get("/create-another")
	if redirect.Code != 303 {
		t.Fatalf("create redirect returned %d", redirect.Code)
	}
	response, err := http.Get(redirect.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != 200 || !strings.Contains(string(body), `action="/create" method="post"`) {
		t.Fatal("could not open the independent creation form")
	}
	if cluster, ok := d.pages.connection(); !ok || cluster != "First" {
		t.Fatal("existing connection changed")
	}
	const endpoint = "https://directory.example.com"
	form := url.Values{"token": {d.token}, "url": {endpoint}}
	request := httptest.NewRequest("POST", "http://127.0.0.1/discover/settings", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	saved, err := os.ReadFile(filepath.Join(d.dir, publicDirectorySettings))
	if w.Code != 303 || err != nil || strings.TrimSpace(string(saved)) != endpoint {
		t.Fatalf("could not save directory URL: %d, %v", w.Code, err)
	}
}
