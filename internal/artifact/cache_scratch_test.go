package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStageScratchSharesModelCacheBudget(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "model"), make([]byte, 800), 0600); err != nil {
		t.Fatal(err)
	}
	work, err := OpenStageScratch(t.Context(), root, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	if err := work.Write(200, func() error {
		return os.WriteFile(filepath.Join(work.Dir, "snapshot"), make([]byte, 200), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := work.Write(25, func() error {
		t.Fatal("over-budget write was started")
		return nil
	}); !errors.Is(err, ErrCacheFull) {
		t.Fatalf("got %v, want cache full", err)
	}
	orphan, err := os.MkdirTemp(root, scratchPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "snapshot"), make([]byte, 24), 0600); err != nil {
		t.Fatal(err)
	}
	used, temporary, orphaned, err := StageCacheDisk(root)
	if err != nil || used != 1000 || temporary != 200 || orphaned != 0 {
		t.Fatalf("disk sample: used=%d temporary=%d orphaned=%d error=%v", used, temporary, orphaned, err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan remains: %v", err)
	}
	work.Close()
	used, temporary, orphaned, err = StageCacheDisk(root)
	if err != nil || used != 800 || temporary != 0 || orphaned != 0 {
		t.Fatalf("scratch survived close: used=%d temporary=%d orphaned=%d error=%v", used, temporary, orphaned, err)
	}
}
