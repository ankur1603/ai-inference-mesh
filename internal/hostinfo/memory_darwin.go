package hostinfo

import "golang.org/x/sys/unix"

// PhysicalMemory returns total memory in bytes, or zero when unavailable.
func PhysicalMemory() uint64 {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return total
}
