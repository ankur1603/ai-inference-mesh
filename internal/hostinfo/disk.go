package hostinfo

import (
	"errors"
	"io/fs"
	"path/filepath"
)

// FreeDisk uses an existing ancestor when the artifact cache has not been created.
func FreeDisk(path string) (int64, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	for {
		bytes, err := freeDisk(path)
		parent := filepath.Dir(path)
		if !errors.Is(err, fs.ErrNotExist) || parent == path {
			return bytes, err
		}
		path = parent
	}
}
