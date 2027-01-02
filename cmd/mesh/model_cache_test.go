package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalCachePortal(t *testing.T) {
	d := &devicePortal{dir: t.TempDir(), token: "local", admin: localAdmin{disabled: true}}
	h := d.routes(nil, nil)
	home := httptest.NewRecorder()
	h.ServeHTTP(home, httptest.NewRequest("GET", "http://127.0.0.1/", nil))
	if home.Code != 200 {
		t.Fatalf("home status = %d", home.Code)
	}
	page := home.Body.String()
	_, settings, found := strings.Cut(page, "data-device-settings>")
	menu, _, closed := strings.Cut(settings, "</details>")
	if !found || !closed || !strings.Contains(menu, `href="/model-cache"`) ||
		strings.Count(page, `href="/model-cache"`) != 1 {
		t.Fatal("expected one model cache link in the Settings menu on the disconnected home page")
	}
	if strings.Contains(menu, "data-theme-picker") || strings.Count(page, "data-theme-picker>") != 1 {
		t.Fatal("expected one theme picker outside the Settings menu")
	}
	path := filepath.Join(d.joinState(), "stage-cache", strings.Repeat("a", 64)+"-stage-001")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "weights"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	request := func(method, form string, want int) string {
		r := httptest.NewRequest(method, "http://127.0.0.1/model-cache", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d: %.100s", w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	request("POST", "cache=joined&action=clear", 403)
	request("POST", "token=local&cache=../&action=clear", 400)
	request("POST", "token=local&cache=joined&action=enable", 400)
	body := request("GET", "", 200)
	for _, part := range []string{"Joined worker", "4 B", "Unused", "Confirm cleanup", "least recently used stages"} {
		if !strings.Contains(body, part) {
			t.Fatal("missing " + part)
		}
	}
	request("POST", "token=local&cache=joined&action=clear", 303)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unused stage still present")
	}
	if !strings.Contains(request("GET", "", 200), "No cached stages.") {
		t.Fatal("missing empty state")
	}
}
