package process

import (
	"os"
	"runtime"
	"syscall"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/procstat"
)

// sampleFor is how long one look at the process table does for all work: what is asked for
// each piece of work in turn is answered from one.
const sampleFor = time.Second

// Usage is what a piece of work's processes have used: its first process and all that descend
// from it, in whatever session or process group (procstat.Tree). Its figures are as complete as
// how often it is asked for: memory is seen only then.
func (p *Process) Usage(h executor.Handle) (executor.Usage, bool) {
	p.sampling.Lock()
	defer p.sampling.Unlock()
	p.mu.Lock()
	j := p.jobs[h.AssignmentID]
	var running []*job
	for _, o := range p.jobs {
		if o.tree != nil && o.ended == nil {
			running = append(running, o)
		}
	}
	var ended *executor.Usage
	if j != nil {
		ended = j.ended
	}
	p.mu.Unlock()
	switch {
	case ended != nil:
		return *ended, true
	case j == nil || j.tree == nil:
		return executor.Usage{}, false
	}
	if time.Since(p.sampled) >= sampleFor {
		t, ok := procstat.ReadTable()
		if !ok {
			return executor.Usage{}, false
		}
		for _, o := range running {
			o.tree.Update(t)
		}
		p.sampled = time.Now()
	}
	u, peak, ok := j.tree.Usage()
	return executor.Usage{CPU: u.CPU, Memory: u.Memory, MemoryPeak: peak, Whole: ok, Ran: time.Since(j.began)}, ok
}

// end records what work used in all, once its first process has exited: what was seen of all
// its processes, with what the kernel counted for the first, which is exact for that one and
// everything it waited for.
func (p *Process) end(j *job, st *os.ProcessState) {
	p.sampling.Lock()
	defer p.sampling.Unlock()
	if t, ok := procstat.ReadTable(); ok {
		j.tree.Update(t)
	}
	if st == nil {
		return
	}
	j.tree.End(st.UserTime() + st.SystemTime())
	u, peak, whole := j.tree.Usage()
	if ru, ok := st.SysUsage().(*syscall.Rusage); ok && ru.Maxrss > 0 {
		// Bytes on macOS, kilobytes on Linux. It is the most any one process held, not all.
		most := uint64(ru.Maxrss)
		if runtime.GOOS == "linux" {
			most *= 1024
		}
		peak = max(peak, most)
	}
	p.mu.Lock()
	j.ended = &executor.Usage{CPU: u.CPU, MemoryPeak: peak, Whole: whole, Ran: time.Since(j.began)}
	p.mu.Unlock()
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
