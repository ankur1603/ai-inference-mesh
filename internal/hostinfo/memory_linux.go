package hostinfo

import "golang.org/x/sys/unix"

// PhysicalMemory returns total memory in bytes, or zero when unavailable.
func PhysicalMemory() uint64 {
	var info unix.Sysinfo_t
	if unix.Sysinfo(&info) != nil {
		return 0
	}
	return uint64(info.Totalram) * uint64(info.Unit)
}
