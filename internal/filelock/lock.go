package filelock

import (
	"context"
	"os"
	"time"
)

// TryAcquire holds a lock until file is closed, or returns false if busy.
func TryAcquire(file *os.File) (bool, error) {
	blocked, err := tryLock(file)
	return !blocked && err == nil, err
}

// Acquire holds an exclusive lock until the caller closes the file.
func Acquire(ctx context.Context, file *os.File) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocked, err := tryLock(file)
		if !blocked || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
