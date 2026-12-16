package catalogui

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"ai-inference-mesh/internal/cluster"
)

func TestJoinPortalPersistsClusterSpecificName(t *testing.T) {
	root := t.TempDir()
	author, state := filepath.Join(root, "author"), filepath.Join(root, "joined")
	desc, err := cluster.Create(author, "Workshop", nil)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := os.ReadFile(filepath.Join(author, cluster.DescriptorFile))
	if err != nil {
		t.Fatal(err)
	}
	portal := JoinPortal(state)
	page := httptest.NewRecorder()
	portal.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/join", nil))
	re := regexp.MustCompile(`name="token" value="([^"]+)"`)
	match := re.FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(match) != 2 || !strings.Contains(page.Body.String(), cluster.LoginName()) {
		t.Fatal("join page did not present the default login name and form token")
	}

	post := func(fingerprint, name, token string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for key, value := range map[string]string{"cluster_id": fingerprint, "node_name": name, "token": token} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		file, err := form.CreateFormFile("descriptor", "cluster.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(descriptor); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/join", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())
		result := httptest.NewRecorder()
		portal.ServeHTTP(result, request)
		return result
	}

	if result := post(desc.Body.ID, "Middle Mac", "invalid"); result.Code != http.StatusForbidden {
		t.Fatalf("invalid form token returned %d", result.Code)
	}
	if result := post("wrong-cluster", "Middle Mac", match[1]); result.Code != http.StatusUnprocessableEntity {
		t.Fatalf("untrusted fingerprint returned %d", result.Code)
	}
	if result := post(desc.Body.ID, "Middle Mac", match[1]); result.Code != http.StatusOK {
		t.Fatalf("join returned %d %s", result.Code, result.Body)
	}
	if _, err := cluster.Join(state, filepath.Join(author, cluster.DescriptorFile), desc.Body.ID); err != nil {
		t.Fatal(err)
	}
	profile, err := cluster.ReadProfile(state)
	if err != nil || profile.Name != "Middle Mac" {
		t.Fatalf("rejoin changed the stored node name: %+v (%v)", profile, err)
	}
}
