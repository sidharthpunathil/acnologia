//go:build !unix

package api

import "time"

// cpuTime is 0 where getrusage does not exist, so the benchmarks still
// build and report CPU per operation as 0.
func cpuTime() time.Duration { return 0 }
