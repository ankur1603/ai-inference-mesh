package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-inference-mesh/internal/localapi"
)

func TestAdminRequiresCredentialAndSameOriginForWrites(t *testing.T) {
	dir := t.TempDir()
	admin, err := loadLocalAdmin(dir)
	if err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	handler := localapi.LoopbackOnly(admin.protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	for _, test := range []struct {
		password string
		origin   string
		want     int
	}{
		{want: http.StatusUnauthorized},
		{password: strings.TrimSpace(string(token)), origin: "https://elsewhere.example", want: http.StatusForbidden},
		{password: strings.TrimSpace(string(token)), origin: "http://127.0.0.1:8086", want: http.StatusNoContent},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8086/members", nil)
		req.SetBasicAuth("mesh", test.password)
		req.Header.Set("Origin", test.origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != test.want {
			t.Fatalf("response code %d, want %d", response.Code, test.want)
		}
	}
}

func TestLocalPortalPasswordlessByDefault(t *testing.T) {
	t.Setenv("MESH_LOCAL_UI_NO_AUTH", "")
	dir := t.TempDir()
	admin, err := loadPortalAdmin(dir)
	if err != nil {
		t.Fatal(err)
	}
	handler := localapi.LoopbackOnly(admin.protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })))
	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"127.0.0.1:8086", "http://127.0.0.1:8086", 204},
		{"localhost:8086", "https://other.example", 403},
		{"remote.example", "", 403},
	} {
		r := httptest.NewRequest("POST", "http://"+tc.host+"/enroll", nil)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s %s got %d", tc.host, tc.origin, w.Code)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "admin.token")); !os.IsNotExist(err) {
		t.Fatal("created a password")
	}
	t.Setenv("MESH_LOCAL_UI_NO_AUTH", "0")
	if a, err := loadPortalAdmin(dir); err != nil || a.disabled {
		t.Fatal("explicit authentication unavailable")
	}
}
