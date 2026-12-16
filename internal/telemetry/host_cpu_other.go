//go:build !windows && (!darwin || !cgo)

package telemetry

func hostCPU() (cpuCounters, bool) { return cpuCounters{}, false }
