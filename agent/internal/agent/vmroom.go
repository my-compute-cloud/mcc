package agent

import (
	"fmt"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// A host whose owner sets vm_admit to "compute" takes VMs by what their size needs and the
// machine has to give, as room.go does for work on the host itself, and not by counting them. So
// VMs of different sizes share a machine: many small ones, or a few large. max_vms, where it is
// set, still caps them, and Apple still allows only two macOS guests.
//
// Both kinds of work draw on the one machine. A task on the host may wait for its own CI, which
// needs a VM: were tasks to fill the machine, neither would ever end. So such work always leaves
// room for keep_room_for_vms VMs.

// vmNeeds is what a VM is expected to use: all the memory it was given, since its guest keeps
// what it has touched, and half its CPUs, since a job is seldom busy on all of them for long. The
// control plane plans by the same (control-plane/src/scheduler/room.ts).
func vmNeeds(r executor.Resources) config.Needs {
	return config.Needs{CPUCores: float64(r.CPUs) / 2, MemoryMB: r.MemoryMB}
}

func (a *Agent) vmsByCompute() bool { return a.policy().VMsByCompute() }

// vmResources is what a VM is given: the size its pool asks for, or the host's own.
func (a *Agent) vmResources(s protocol.VmSize) executor.Resources {
	r := a.resources()
	if s.Cpus > 0 && s.MemoryMb > 0 {
		r.CPUs, r.MemoryMB, r.SwapMB = s.Cpus, s.MemoryMb, s.SwapMb
	}
	return r
}

// vmMax is the largest VM this host gives. One that counts its VMs gives none larger than its
// own size: that is the share of the machine each was counted for.
func (a *Agent) vmMax() protocol.VmSize {
	if !a.vmsByCompute() {
		r := a.resources()
		return protocol.VmSize{Cpus: r.CPUs, MemoryMb: r.MemoryMB}
	}
	m := a.machineNow()
	return protocol.VmSize{Cpus: m.cpus, MemoryMb: int((int64(m.total) - int64(a.policy().HostTasks.MemoryReserve(m.total))) >> 20)}
}

// tooLarge says why this host never gives a VM of a size, or "".
func (a *Agent) tooLarge(r executor.Resources) string {
	if r == a.resources() {
		return ""
	}
	if m := a.vmMax(); r.CPUs > m.Cpus || r.MemoryMB > m.MemoryMb {
		return fmt.Sprintf("a VM of %d CPUs and %d MB is more than this host gives one (%d CPUs and %d MB)", r.CPUs, r.MemoryMB, m.Cpus, m.MemoryMb)
	}
	return ""
}

// usualVMs is how many VMs of the host's own size the machine holds with nothing else on it: for
// a host that goes by compute, what stands where others have max_vms.
func (a *Agent) usualVMs() int {
	most := a.policy().MaxVMs
	if !a.vmsByCompute() {
		return most
	}
	m := a.machineNow()
	h := a.policy().HostTasks
	empty := room{cores: float64(m.cpus) * h.Overcommit(), memory: int64(m.total) - int64(h.MemoryReserve(m.total))}
	return min(most, max(1, empty.holds(vmNeeds(a.resources()))))
}

// vmRoom is what the machine has to give one more VM. Warm VMs are stopped to make room for a
// job's, so what they hold counts as there to give.
func (a *Agent) vmRoom() room {
	runs, vms, busy := a.holdings()
	m := a.machine(busy)
	idle := len(runs)+len(vms) == 0
	r := roomFor(m, a.policy().HostTasks, runs, vms, idle)
	if a.warm != nil {
		for _, h := range a.warm.holdings() {
			r.memory += int64(h.memory)
		}
	}
	return r
}

// noVMRoom says why there is no room for a VM of a size now, or "".
func (a *Agent) noVMRoom(r executor.Resources) string {
	if !a.vmsByCompute() {
		return ""
	}
	return a.vmRoom().refuses(vmNeeds(r))
}

// besideWarm is whether the machine has room for the jobs' VMs, the warm ones and extra more of a
// size. w.mu is held.
func (w *warmPool) besideWarm(res executor.Resources, extra int) bool {
	if !w.a.vmsByCompute() {
		return true
	}
	runs, vms, busy := w.a.holdings()
	vms = append(vms, w.holdingsOf(w.vms)...)
	r := roomFor(w.a.machine(busy), w.a.policy().HostTasks, runs, vms, false)
	if extra > 0 && r.short() {
		return false
	}
	return r.memory >= int64(extra)*int64(res.MemoryMB)<<20
}
