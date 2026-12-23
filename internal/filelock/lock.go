package filelock

import (
	"context"
	"os"
	"time"
)

// TryAcquire holds a lock until file is closed, or returns false if busy.
func TryAcquire(file *os.File) (bool, error) {
	blocked, err := tryLock(file, false)
	return !blocked && err == nil, err
}

// AcquireShared holds a read lease until the caller closes the file.
func AcquireShared(ctx context.Context, file *os.File) error {
	return acquire(ctx, file, true)
}

// Acquire holds an exclusive lock until the caller closes the file.
func Acquire(ctx context.Context, file *os.File) error {
	return acquire(ctx, file, false)
}

func acquire(ctx context.Context, file *os.File, shared bool) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocked, err := tryLock(file, shared)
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
