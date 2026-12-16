package hostinfo

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var globalMemoryStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

type memoryStatus struct {
	length, load                                                       uint32
	totalPhysical, availablePhysical, totalPageFile, availablePageFile uint64
	totalVirtual, availableVirtual, availableExtendedVirtual           uint64
}

// PhysicalMemory returns total memory in bytes, or zero when unavailable.
func PhysicalMemory() uint64 { return readMemoryStatus().totalPhysical }

func AvailableMemory() uint64 { return readMemoryStatus().availablePhysical }

func readMemoryStatus() memoryStatus {
	if globalMemoryStatus.Find() != nil {
		return memoryStatus{}
	}
	var status memoryStatus
	status.length = uint32(unsafe.Sizeof(status))
	ok, _, _ := globalMemoryStatus.Call(uintptr(unsafe.Pointer(&status)))
	if ok == 0 {
		return memoryStatus{}
	}
	return status
}
