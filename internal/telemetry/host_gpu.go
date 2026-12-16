package telemetry

import (
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"time"
)

var gpuUsage = regexp.MustCompile(`"Device Utilization %"\s*=\s*([0-9]+(?:\.[0-9]+)?)\b`)

func hostGPU(ctx context.Context) (float64, bool) {
	if runtime.GOOS != "darwin" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-c", "IOAccelerator", "-d", "1", "-l").Output()
	if err != nil {
		return 0, false
	}
	return gpuRatio(output)
}

func gpuRatio(output []byte) (float64, bool) {
	peak, found := 0.0, false
	for _, match := range gpuUsage.FindAllSubmatch(output, -1) {
		value, err := strconv.ParseFloat(string(match[1]), 64)
		if err == nil && value >= 0 && value <= 100 {
			peak, found = max(peak, value), true
		}
	}
	return peak / 100, found
}
