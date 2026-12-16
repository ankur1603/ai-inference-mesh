//go:build !darwin && !linux && !windows

package hostinfo

// PhysicalMemory returns zero when memory detection is unavailable.
func PhysicalMemory() uint64 { return 0 }
