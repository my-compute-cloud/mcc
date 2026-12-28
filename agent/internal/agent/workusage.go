package agent

import (
	"sort"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// workMeter measures one piece of work through its executor: what its VM, or its processes on
// the host, use.
type workMeter struct {
	ex executor.Metered
	h  executor.Handle
	// base is what was used before the work was given the machine: a warm VM's boot, and its
	// wait. It is not the work's.
	base time.Duration
	// cpu is the most CPU time seen, and peak the most memory, as often as it was looked at.
	cpu    time.Duration
	memory uint64
	peak   uint64
	seen   bool
	// cores is how many CPUs it keeps busy, on average of late (smooth), as of coresAt, when it
	// had used coresCPU. It begins at none.
	cores    float64
	coresAt  time.Time
	coresCPU time.Duration
	// whole and ran are as the executor last said (executor.Usage).
	whole bool
	ran   time.Duration
}

// meter starts measuring an assignment's work, if its executor can, and notes the machine it
// was given, if its executor can say. A warm VM has been running before the work came, so only
// what it uses from now on is counted.
func (c *cloud) meter(as *assignment, ex executor.Executor, h executor.Handle, warm bool) {
	if sz, ok := ex.(executor.Sized); ok {
		if mc, ok := sz.Machine(h); ok {
			c.mu.Lock()
			as.machine = protocol.WorkMachine{OS: mc.OS, Cpus: mc.CPUs, MemoryMb: mc.MemoryMB}
			c.mu.Unlock()
		}
	}
	m, ok := ex.(executor.Metered)
	if !ok {
		return
	}
	wm := &workMeter{ex: m, h: h, coresAt: time.Now()}
	if warm {
		if u, ok := m.Usage(h); ok {
			wm.base = u.CPU
		}
	}
	c.mu.Lock()
	as.meter = wm
	c.mu.Unlock()
}

// measure looks at what an assignment's work uses now. It is called every few seconds for work
// on the host itself, about once a minute for a VM, and once more before the work's machine is stopped, so that its last figures are kept.
func (c *cloud) measure(as *assignment) {
	c.mu.Lock()
	wm := as.meter
	c.mu.Unlock()
	if wm == nil {
		return
	}
	u, ok := wm.ex.Usage(wm.h)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	wm.seen = true
	if cpu := u.CPU - wm.base; cpu > wm.cpu {
		wm.cpu = cpu
	}
	wm.memory = u.Memory
	wm.peak = max(wm.peak, u.Memory, u.MemoryPeak)
	wm.whole, wm.ran = u.Whole, u.Ran
	if now := time.Now(); now.Sub(wm.coresAt) >= time.Second {
		dt := now.Sub(wm.coresAt)
		wm.cores = smooth(wm.cores, (wm.cpu-wm.coresCPU).Seconds()/dt.Seconds(), dt)
		wm.coresAt, wm.coresCPU = now, wm.cpu
	}
}

// metered is this cloud's work that has not ended and can be measured.
func (c *cloud) metered() []*assignment {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*assignment
	for _, as := range c.assignments {
		if as.meter != nil && !isTerminal(as.state) {
			out = append(out, as)
		}
	}
	return out
}

// workSamples measures the work running for this cloud, for a heartbeat.
func (c *cloud) workSamples() []protocol.WorkSample {
	var out []protocol.WorkSample
	for _, as := range c.metered() {
		c.measure(as)
		c.mu.Lock()
		if wm := as.meter; wm.seen {
			out = append(out, protocol.WorkSample{AssignmentID: as.id, CpuMilliseconds: int(wm.cpu.Milliseconds()), MemoryBytes: int(wm.memory),
				MemoryPeakBytes: int(wm.peak), Whole: wm.whole, RunMilliseconds: int(wm.ran.Milliseconds())})
		}
		c.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssignmentID < out[j].AssignmentID })
	return out
}

// workUsage is what an assignment's work used in all, for its last status. c.mu is held.
func (as *assignment) workUsage() protocol.WorkUsage {
	wm := as.meter
	if wm == nil || !wm.seen {
		return protocol.WorkUsage{}
	}
	return protocol.WorkUsage{CpuMilliseconds: int(wm.cpu.Milliseconds()), MemoryPeakBytes: int(wm.peak),
		Whole: wm.whole, RunMilliseconds: int(wm.ran.Milliseconds())}
}
