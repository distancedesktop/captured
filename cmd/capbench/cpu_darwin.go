//go:build darwin

package main

/*
#include <libproc.h>
#include <sys/resource.h>
#include <stdint.h>
#include <mach/mach_time.h>

static int cap_cpu_time(int pid, uint64_t *user, uint64_t *sys) {
	struct rusage_info_v4 ru;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V4, (rusage_info_t)&ru) < 0)
		return -1;
	mach_timebase_info_data_t tb;
	mach_timebase_info(&tb);
	*user = ru.ri_user_time * tb.numer / tb.denom;
	*sys = ru.ri_system_time * tb.numer / tb.denom;
	return 0;
}
*/
import "C"

import "time"

// cpuTime is user+system time for pid from proc_pid_rusage, or -1.
func cpuTime(pid int) time.Duration {
	var user, sys C.uint64_t
	if C.cap_cpu_time(C.int(pid), &user, &sys) < 0 {
		return -1
	}
	return time.Duration(user+sys) * time.Nanosecond
}
