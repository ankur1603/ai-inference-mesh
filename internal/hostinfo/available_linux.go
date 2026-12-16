package hostinfo

import (
	"os"
	"strconv"
	"strings"
)

func AvailableMemory() uint64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				kib, _ := strconv.ParseUint(fields[0], 10, 54)
				return kib << 10
			}
		}
	}
	return 0
}
