package process

import (
	"os"
	"runtime"
	"syscall"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/procstat"
)

// Usage is what a piece of work's processes have used. While it runs, that is its process
// group, together; once its first process has exited, what the kernel counted for it and for
// everything it waited for, which is exact and outlives the processes.
func (p *Process) Usage(h executor.Handle) (executor.Usage, bool) {
	p.mu.Lock()
	j := p.jobs[h.AssignmentID]
	var ended *executor.Usage
	pid := 0
	if j != nil {
		ended = j.ended
		if j.cmd != nil && j.cmd.Process != nil {
			pid = j.cmd.Process.Pid
		}
	}
	p.mu.Unlock()
	switch {
	case ended != nil:
		return *ended, true
	case pid == 0:
		return executor.Usage{}, false
	}
	// The work leads a session of its own, and so a process group of the same id.
	u, ok := procstat.Group(pid)
	return executor.Usage{CPU: u.CPU, Memory: u.Memory}, ok
}

func endedUsage(st *os.ProcessState) (executor.Usage, bool) {
	if st == nil {
		return executor.Usage{}, false
	}
	u := executor.Usage{CPU: st.UserTime() + st.SystemTime()}
	if ru, ok := st.SysUsage().(*syscall.Rusage); ok && ru.Maxrss > 0 {
		// Bytes on macOS, kilobytes on Linux. It is the most any one process held, not all.
		u.MemoryPeak = uint64(ru.Maxrss)
		if runtime.GOOS == "linux" {
			u.MemoryPeak *= 1024
		}
	}
	return u, true
}

// Machine is the host, for work of this executor's that is running or has run.
func (p *Process) Machine(h executor.Handle) (executor.Machine, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jobs[h.AssignmentID] == nil || p.Host.CPUs == 0 {
		return executor.Machine{}, false
	}
	return p.Host, true
}
