package placement

import (
	"errors"
	"os"
	"sync"
	"testing"
)

func TestCompetingWorkersShareHostBudget(t *testing.T) {
	const gib = 1 << 30
	host := Host{dir: t.TempDir(), limit: gib}
	type attempt struct {
		file *os.File
		err  error
	}
	results := make(chan attempt, 2)
	var start sync.WaitGroup
	start.Add(1)
	for range 2 {
		go func() {
			start.Wait()
			// A distinct Host object simulates a separate worker process.
			worker := Host{dir: host.dir, limit: host.limit}
			file, err := worker.Reserve(t.Context(), 700<<20)
			results <- attempt{file, err}
		}()
	}
	start.Done()
	var winner *os.File
	for range 2 {
		result := <-results
		if result.err == nil {
			if winner != nil {
				result.file.Close()
				winner.Close()
				t.Fatal("both workers reserved the same headroom")
			}
			winner = result.file
		} else if !errors.Is(result.err, ErrCapacity) {
			t.Fatal(result.err)
		}
	}
	if winner == nil {
		t.Fatal("no worker won the reservation")
	}
	if err := winner.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := host.Reserve(t.Context(), 700<<20)
	if err != nil {
		t.Fatalf("closed worker reservation was not reclaimed: %v", err)
	}
	file.Close()
}
