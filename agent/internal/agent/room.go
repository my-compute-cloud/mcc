package agent

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sort"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// A host whose owner sets host_tasks.admit to "compute" takes work on the host itself by the CPU
// and memory the work needs and the machine has to give, not by counting it. Memory is a hard
// limit: work that does not fit swaps, and slows everything. CPU is a soft one: work that wants
// more than there is only takes longer. What a run is expected to use comes with its request, or
// from its task in the policy. Nothing already running is ever stopped for want of room.

const (
	// measureEvery is how often the agent looks at what work on the host uses, and at how busy
	// the machine is.
	measureEvery = 10 * time.Second
	// smoothOver is the time CPU use is averaged over. Work comes in bursts, and neither a burst
	// nor a quiet moment says what it will use next.
	smoothOver = 5 * time.Minute
	// tellRoomEvery is the most often the control plane is told that the room has drifted. What
	// starts, ends or is refused here is told at once.
	tellRoomEvery = time.Minute
)

// An urgent run is one someone waits for. A host that is full by its owner's limits still takes a
// few small ones: past its slots, a task's max_concurrent and its CPUs, and out of the memory its
// owner keeps free, but never past the memory there is. The control plane plans by the same
// figures (control-plane/src/scheduler/room.ts).
const (
	// urgentRuns is how many it may have at once for that. Every small urgent run here counts,
	// whether or not there was ordinary room for it.
	urgentRuns = 2
	// urgentCores and urgentMemoryMB are the most a small one may need.
	urgentCores    = 1
	urgentMemoryMB = 2048
)

// smooth moves an average towards what was seen over the last dt.
func smooth(average, seen float64, dt time.Duration) float64 {
	return average + (seen-average)*(1-math.Exp(-dt.Seconds()/smoothOver.Seconds()))
}

// machineNow is the machine as a decision about room sees it.
type machineNow struct {
	cpus             int
	total, available uint64
	pressure         string
	// busy is how many CPUs everything on the machine keeps busy, on average of late.
	busy float64
}

// holding is what one piece of work, or one VM, is expected to use and uses now.
type holding struct {
	needs  config.Needs
	cores  float64 // on average of late
	memory uint64
}

// growth is how much more memory it is expected to take than it has now.
func (h holding) growth() int64 {
	return max(0, int64(h.needs.MemoryMB)<<20-int64(h.memory))
}

// room is what the host has to give one more run.
type room struct {
	cores    float64
	memory   int64 // bytes; below 0 when more is promised than there is
	pressure string
	// reserve is how much memory the owner has kept out of the above.
	reserve int64
	// idle is true when the machine has no work at all. Then it takes one run however much that
	// is said to need: there is nothing to wait for that would make more room.
	idle bool
}

// roomFor works out the room left beside the work on the host itself and the VMs. A VM takes its
// memory from the host only as its guest touches it, so what one was given and has not taken yet
// is spoken for, whether it runs a job or is warm and waits for one. Where VMs go by compute too,
// a job's VM is expected to use CPUs as a run is; otherwise what its guest does with the CPU is in
// the machine's reading, as is everything else that is not the agent's.
func roomFor(m machineNow, h config.HostTasks, runs, vms []holding, idle bool) room {
	reserve := int64(h.MemoryReserve(m.total))
	memory := int64(m.available) - reserve
	cores, other := float64(m.cpus)*h.Overcommit(), m.busy
	for _, r := range runs {
		memory -= r.growth()
		cores -= max(r.needs.CPUCores, r.cores)
		other -= r.cores
	}
	for _, v := range vms {
		memory -= v.growth()
		if v.needs.CPUCores > 0 {
			cores -= max(v.needs.CPUCores, v.cores)
			other -= v.cores
		}
	}
	return room{cores: cores - max(0, other), memory: memory, reserve: reserve, pressure: m.pressure, idle: idle}
}

func (r room) short() bool { return r.pressure == "warning" || r.pressure == "critical" }

// refuses says why there is no room for a run, or "" if there is.
func (r room) refuses(n config.Needs) string {
	switch {
	case r.short():
		return fmt.Sprintf("the machine is short of memory (its memory pressure is %s)", r.pressure)
	case r.idle:
		return ""
	case int64(n.MemoryMB)<<20 > r.memory:
		return fmt.Sprintf("no room: it needs %d MB of memory, and the host has %d MB to give", n.MemoryMB, max(0, r.memory>>20))
	case n.CPUCores > r.cores+1e-9:
		return fmt.Sprintf("no room: it needs %.1f CPUs, and the host has %.1f to give", n.CPUCores, max(0, r.cores))
	}
	return ""
}

// fits is how many of a usual size there is room for now, for those who count slots.
func (r room) fits(n config.Needs) int {
	if r.short() {
		return 0
	}
	return max(btoi(r.idle), r.holds(n))
}

// holds is how many of a size the room is enough for, whatever else there is to say.
func (r room) holds(n config.Needs) int {
	if r.memory < 0 || r.cores < 0 || n.MemoryMB <= 0 || n.CPUCores <= 0 {
		return 0
	}
	return int(min(float64(r.memory>>20)/float64(n.MemoryMB), (r.cores+1e-9)/n.CPUCores))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// holdings is what the work on the host itself and the jobs' VMs hold, whichever cloud they are
// for, and how many CPUs the machine keeps busy.
func (a *Agent) holdings() (runs, vms []holding, busy float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	byCompute := a.vmsByCompute()
	for _, c := range a.clouds {
		for _, as := range c.assignments {
			if isTerminal(as.state) {
				continue
			}
			h := holding{needs: as.needs}
			if as.meter != nil {
				h.cores, h.memory = as.meter.cores, as.meter.memory
			}
			if as.host {
				runs = append(runs, h)
				continue
			}
			h.needs = vmNeeds(as.vm)
			if as.machine.MemoryMb > 0 {
				h.needs.MemoryMB = as.machine.MemoryMb
			}
			if !byCompute {
				h.needs.CPUCores = 0
			}
			vms = append(vms, h)
		}
	}
	return runs, vms, a.busy
}

// machine is the machine as it is now.
func (a *Agent) machine(busy float64) machineNow {
	if a.o.machine != nil {
		return a.o.machine()
	}
	mem := memory()
	return machineNow{cpus: runtime.NumCPU(), total: mem.total, available: mem.available, pressure: mem.pressure, busy: busy}
}

// machineNow is the machine as it is now, for what does not depend on how busy it is.
func (a *Agent) machineNow() machineNow { return a.machine(0) }

// room is what the machine has to give one more run on the host itself, whichever cloud asks.
func (a *Agent) room() room {
	runs, vms, busy := a.holdings()
	idle := len(runs)+len(vms) == 0
	if a.warm != nil {
		vms = append(vms, a.warm.holdings()...)
	}
	r := roomFor(a.machine(busy), a.policy().HostTasks, runs, vms, idle)
	// VMs not there yet that such work leaves room for (vmroom.go).
	if n := a.policy().VMsKept() - len(vms); n > 0 {
		kept := vmNeeds(a.resources())
		r.memory -= int64(n) * int64(kept.MemoryMB) << 20
		r.cores -= float64(n) * kept.CPUCores
	}
	return r
}

// holdings are the warm VMs, each with the memory it was given.
func (w *warmPool) holdings() []holding {
	w.mu.Lock()
	vms := append([]*warmVM{}, w.vms...)
	w.mu.Unlock()
	return w.holdingsOf(vms)
}

func (w *warmPool) holdingsOf(vms []*warmVM) []holding {
	metered, _ := w.a.o.Executor.(executor.Metered)
	var out []holding
	for _, vm := range vms {
		h := holding{needs: config.Needs{MemoryMB: vm.spec.res.MemoryMB}}
		if metered != nil && vm.ready() {
			if u, ok := metered.Usage(vm.h); ok {
				h.memory = u.Memory
			}
		}
		out = append(out, h)
	}
	return out
}

// byCompute reports whether this machine takes work on the host itself by what it needs.
func (c *cloud) byCompute() bool {
	return c.hostSlots() > 0 && c.a.policy().HostTasks.ByCompute()
}

// needed is what a run on the host itself is expected to use: what its request says, or its
// task's owner, or what any run is taken to need.
func (c *cloud) needed(w protocol.Workload) config.Needs {
	if w.Needs.CpuMilli > 0 && w.Needs.MemoryMb > 0 {
		return config.Needs{CPUCores: float64(w.Needs.CpuMilli) / 1000, MemoryMB: w.Needs.MemoryMb}
	}
	return c.policy().Tasks[w.Task].Needed()
}

// noHostRoom says why this cloud may not start one more run on the host itself, or "".
func (c *cloud) noHostRoom(w protocol.Workload) string {
	if c.hostRoom() <= 0 {
		return "no free host slot"
	}
	if c.byCompute() {
		return c.a.room().refuses(c.needed(w))
	}
	return ""
}

// smallUrgent reports whether a run is urgent and needs little enough to go past a host's limits.
func (c *cloud) smallUrgent(w protocol.Workload) bool {
	n := c.needed(w)
	return w.Urgent && n.CPUCores <= urgentCores && n.MemoryMB <= urgentMemoryMB
}

// urgentLeft is how many more small urgent runs may be on this host for one to go past its
// limits, memory aside.
func (c *cloud) urgentLeft() int {
	if c.hostSlots() <= 0 || c.a.policy().HostTasks.Slots() <= 0 {
		return 0
	}
	return max(0, urgentRuns-c.a.count(func(as *assignment) bool { return as.urgent }))
}

// takesUrgent reports whether a run that finds no ordinary room is taken all the same.
func (c *cloud) takesUrgent(w protocol.Workload) bool {
	if !c.smallUrgent(w) || c.urgentLeft() == 0 {
		return false
	}
	r := c.a.room()
	return !r.short() && int64(c.needed(w).MemoryMB)<<20 <= r.memory+r.reserve
}

// urgentFree is how many small urgent runs of any size the host would take past its limits now.
func (c *cloud) urgentFree(r room) int {
	if r.short() || len(c.policy().Tasks) == 0 {
		return 0
	}
	return max(0, min(c.urgentLeft(), int((r.memory+r.reserve)/(urgentMemoryMB<<20))))
}

// roomReport is what the control plane is told of the room, with the work of its own that the
// figures already take account of: what it sent since, it subtracts itself.
func (c *cloud) roomReport(r room) protocol.HostRoom {
	free := -1
	if n := c.hostRoom(); c.hostSlots() != config.NoLimit || c.a.policy().HostTasks.Slots() != config.NoLimit {
		free = n
	}
	return c.reportOf(r, free)
}

// vmRoomReport is the same of the room for VMs.
func (c *cloud) vmRoomReport(r room) protocol.HostRoom {
	free := -1
	if c.slotsTotal() != config.NoLimit {
		free = c.freeSlots()
	}
	return c.reportOf(r, free)
}

func (c *cloud) reportOf(r room, free int) protocol.HostRoom {
	out := protocol.HostRoom{
		CpuMilli: int(max(0, r.cores) * 1000), MemoryMb: int(max(0, r.memory) >> 20),
		RunsFree: free, Idle: r.idle, Pressure: r.pressure, Counted: []string{},
	}
	c.mu.Lock()
	for id, as := range c.assignments {
		if !isTerminal(as.state) {
			out.Counted = append(out.Counted, id)
		}
	}
	c.mu.Unlock()
	sort.Strings(out.Counted)
	return out
}

// measureLoop looks at what work on the host uses, and at how busy the machine is, every
// measureEvery until ctx ends. Where room is made by compute it measures the VMs too, and tells
// each cloud when the room has changed.
func (a *Agent) measureLoop(ctx context.Context) {
	every := a.o.MeasureEvery
	if every == 0 {
		every = measureEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	a.readBusy()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.readBusy()
		for _, c := range a.clouds {
			byCompute := c.byCompute()
			for _, as := range c.metered() {
				if as.host || byCompute || a.vmsByCompute() {
					c.measure(as)
				}
			}
		}
		for _, c := range a.clouds {
			if (c.hostSlots() > 0 && c.roomDrifted(a.room())) || (a.vmsByCompute() && c.vmRoomDrifted(a.vmRoom())) {
				c.sendCapacity()
			}
		}
	}
}

// readBusy takes the machine's CPU counters into the average of how many CPUs are busy.
func (a *Agent) readBusy() {
	now, at := cpuTimes(), time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	before, dt := a.ticks, at.Sub(a.ticksAt)
	a.ticks, a.ticksAt = now, at
	share, ok := busyShare(before, now)
	if !ok {
		return
	}
	seen := share * float64(runtime.NumCPU())
	if !a.busyRead {
		a.busy, a.busyRead = seen, true
		return
	}
	a.busy = smooth(a.busy, seen, dt)
}

// busyShare is the share of the CPU time between two readings that was not idle. ok is false
// without two readings, and when a counter began again from zero.
func busyShare(before, after []protocol.CpuTime) (float64, bool) {
	if len(before) == 0 || len(before) != len(after) {
		return 0, false
	}
	total, idle := 0, 0
	for i, c := range after {
		d := c.Milliseconds - before[i].Milliseconds
		if d < 0 {
			return 0, false
		}
		total += d
		if c.Mode == "idle" || c.Mode == "iowait" {
			idle += d
		}
	}
	if total == 0 {
		return 0, false
	}
	return 1 - float64(idle)/float64(total), true
}

// roomDrifted reports whether the room differs from what this cloud was last told by enough to
// say so again.
func (c *cloud) roomDrifted(r room) bool {
	byCompute, urgent := c.byCompute(), c.urgentFree(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	was, since := c.roomTold, time.Since(c.roomToldAt)
	if urgent != c.urgentTold && since >= tellRoomEvery {
		return true
	}
	if !byCompute {
		return false
	}
	return r.drifted(was, since)
}

// vmRoomDrifted is the same of the room for VMs.
func (c *cloud) vmRoomDrifted(r room) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return r.drifted(c.vmRoomTold, time.Since(c.vmRoomToldAt))
}

func (r room) drifted(was room, since time.Duration) bool {
	if r.pressure != was.pressure || r.idle != was.idle {
		return true
	}
	return since >= tellRoomEvery &&
		(math.Abs(r.cores-was.cores) >= 0.25 || math.Abs(float64(r.memory-was.memory)) >= 512<<20)
}
