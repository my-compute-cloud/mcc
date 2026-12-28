// Package procstat reads what processes on this machine are using: CPU time and memory, of
// one process or of one and everything that descends from it. Executors use it to say what
// their work uses.
package procstat

import "time"

// Usage is what a process, or several, has used.
type Usage struct {
	// CPU is the CPU time used, summed over all CPUs, including that of children the process
	// waited for.
	CPU time.Duration
	// Memory is what is resident now: on macOS the process's footprint, which counts
	// compressed memory too; on Linux its resident set.
	Memory uint64
}

// own is what one process has used: its own CPU time apart from that of the children it
// waited for, which the kernel adds to it as each is waited for.
type own struct {
	self, children time.Duration
	memory         uint64
}

func (o own) usage() Usage { return Usage{CPU: o.self + o.children, Memory: o.memory} }

// Process reads one process. ok is false if it has gone, or is another account's and this one
// may not read it (macOS).
func Process(pid int) (Usage, bool) {
	o, ok := readOwn(pid)
	return o.usage(), ok
}
