package localworker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckpointExpiresAfterInactivity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "session")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stage-000.safetensors"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	lease := newCheckpointLease(dir, 20*time.Millisecond)
	defer lease.close()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			if lease.touch() {
				t.Fatal("expired checkpoint was renewed")
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("idle checkpoint was not deleted")
}
