//go:build !linux && !windows

package hostinfo

// AvailableMemory reports zero when live memory pressure is unavailable.
func AvailableMemory() uint64 { return 0 }
