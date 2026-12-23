//go:build unix

package api

import (
	"syscall"
	"time"
)

// cpuTime is the process's user and system CPU time so far, for the
// benchmarks' CPU per operation.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
