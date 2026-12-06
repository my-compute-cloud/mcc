// Package procstat reads what processes on this machine are using: CPU time and memory, of
// one process or of a process group. Executors use it to say what their work uses.
package procstat

import "time"

// Usage is what a process, or a group of them, has used.
type Usage struct {
	// CPU is the CPU time used, summed over all CPUs, including that of children the process
	// waited for.
	CPU time.Duration
	// Memory is what is resident now: on macOS the process's footprint, which counts
	// compressed memory too; on Linux its resident set.
	Memory uint64
}

func (u *Usage) add(v Usage) {
	u.CPU += v.CPU
	u.Memory += v.Memory
}
