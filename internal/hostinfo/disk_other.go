//go:build !darwin && !linux && !windows

package hostinfo

import "errors"

func freeDisk(path string) (int64, error) {
	return 0, errors.New("disk capacity detection is unavailable")
}
