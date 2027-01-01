package enrollment

import (
	"ai-inference-mesh/internal/cluster"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestMobilePlatform(t *testing.T) {
	author := filepath.Join(t.TempDir(), "owner")
	desc, err := cluster.Create(author, "Mobile", []string{"/ip4/127.0.0.1/tcp/41001/p2p/12D3KooWJ14LUPptyCsgQ8U55qAee5CLWqZFnBU3o96Cp3MvgoTA"})
	if err != nil {
		t.Fatal(err)
	}
	ca, _, err := CreateAuthority("mobile")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := cluster.NewInvite(author, "https://127.0.0.1:8093", "private", ca, nil, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(invite)
	for _, platform := range []string{"ios/arm64", "android/arm64"} {
		dir := t.TempDir()
		status, err := beginMobile(t.Context(), dir, raw, desc.Body.ID, "test", platform)
		if err != nil || status.Cluster != desc.Body.ID {
			t.Fatal(platform, err)
		}
		job, err := ReadJob(dir)
		if err != nil || job.Request.Platform != platform {
			t.Fatal("incorrect platform", platform, err)
		}
	}
}
