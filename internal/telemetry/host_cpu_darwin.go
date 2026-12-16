//go:build darwin && cgo

package telemetry

/*
#include <mach/mach.h>
#include <mach/host_info.h>
#include <stdint.h>

static int read_cpu_ticks(uint64_t *total, uint64_t *idle) {
	host_cpu_load_info_data_t info;
	mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
	host_t current = mach_host_self();
	kern_return_t result = host_statistics(current, HOST_CPU_LOAD_INFO, (host_info_t)&info, &count);
	mach_port_deallocate(mach_task_self(), current);
	if (result != KERN_SUCCESS) return 0;
	*total = (uint64_t)info.cpu_ticks[CPU_STATE_USER] + info.cpu_ticks[CPU_STATE_SYSTEM] +
		info.cpu_ticks[CPU_STATE_NICE] + info.cpu_ticks[CPU_STATE_IDLE];
	*idle = info.cpu_ticks[CPU_STATE_IDLE];
	return 1;
}
*/
import "C"

func hostCPU() (cpuCounters, bool) {
	var total, idle C.uint64_t
	ok := C.read_cpu_ticks(&total, &idle) != 0
	return cpuCounters{total: uint64(total), idle: uint64(idle)}, ok
}
