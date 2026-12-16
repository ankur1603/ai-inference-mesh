package catalogui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/inference"
)

func TestCatalogFormSignsModel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "author")
	desc, err := cluster.Create(dir, "Demo <mesh>", nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(dir, store)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/catalog", nil))
	html := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(html, "Demo &lt;mesh&gt;") {
		t.Fatalf("catalog did not render safely: status %d", recorder.Code)
	}
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(html)
	if len(token) != 2 {
		t.Fatal("catalog form is missing its token")
	}
	manifest := filepath.Join(t.TempDir(), "bundle-manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"format":"safetensors","stage_count":3,"layer_count":12}`), 0600); err != nil {
		t.Fatal(err)
	}
	post := func(token string) int {
		form := url.Values{"alias": {"qwen"}, "manifest": {manifest}, "token": {token}}
		request := httptest.NewRequest(http.MethodPost, "/catalog", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	if code := post("forged"); code != http.StatusForbidden {
		t.Fatalf("forged form returned status %d", code)
	}
	if code := post(token[1]); code != http.StatusSeeOther {
		t.Fatalf("valid form returned status %d", code)
	}
	cat, err := cluster.ReadCatalog(dir, desc)
	if err != nil || cat.Body.Revision != 2 || len(cat.Body.Models) != 1 || cat.Body.Models[0].Alias != "qwen" {
		t.Fatalf("wrong signed catalog after save: %+v, error %v", cat.Body, err)
	}
	if _, err := cluster.AddModel(dir, "keep", manifest); err != nil {
		t.Fatal(err)
	}
	formPage := httptest.NewRecorder()
	handler.ServeHTTP(formPage, httptest.NewRequest(http.MethodGet, "/catalog", nil))
	if !strings.Contains(formPage.Body.String(), "Remove qwen") {
		t.Fatal("catalog entry has no remove control")
	}
	remove := func(token string) int {
		form := url.Values{"alias": {"qwen"}, "action": {"remove"}, "token": {token}}
		req := httptest.NewRequest(http.MethodPost, "/catalog", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		return reply.Code
	}
	if code := remove("forged"); code != http.StatusForbidden {
		t.Fatalf("forged removal returned %d", code)
	}
	for range 2 {
		if code := remove(token[1]); code != http.StatusSeeOther {
			t.Fatalf("removal returned %d", code)
		}
	}
	cat, err = cluster.ReadCatalog(dir, desc)
	if err != nil || cat.Body.Revision != 4 || len(cat.Body.Models) != 1 || cat.Body.Models[0].Alias != "keep" {
		t.Fatalf("wrong signed catalog after removal: %+v, error %v", cat.Body, err)
	}
}

func TestCatalogHidesLegacySpeechAndRejectsNewApproval(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "author")
	desc, err := cluster.Create(dir, "Audio mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(dir, store)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"config.json": `{"model_type":"whisper","n_audio_ctx":1500}`,
		"weights.npz": "test checkpoint bytes",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cluster.AddSpeechModel(dir, "legacy-whisper", root, inference.Transcription); err != nil {
		t.Fatal(err)
	}
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/catalog?type=transcription", nil))
	token := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(token) != 2 || !strings.Contains(page.Body.String(), "Hugging Face repository") ||
		strings.Contains(page.Body.String(), "Local Whisper checkpoint folder") || strings.Contains(page.Body.String(), "legacy-whisper") {
		t.Fatalf("catalog should show the Hugging Face form even for a legacy speech form URL, status %d", page.Code)
	}
	form := url.Values{"type": {"transcription"}, "alias": {"whisper"}, "manifest": {root}, "token": {token[1]}}
	request := httptest.NewRequest(http.MethodPost, "/catalog", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, request)
	if reply.Code != http.StatusUnprocessableEntity {
		t.Fatalf("speech approval returned status %d", reply.Code)
	}
	catalog, err := cluster.ReadCatalog(dir, desc)
	if err != nil || len(catalog.Body.Models) != 1 || catalog.Body.Models[0].Alias != "legacy-whisper" {
		t.Fatalf("wrong speech model in signed catalog: %+v, error %v", catalog.Body, err)
	}
}
