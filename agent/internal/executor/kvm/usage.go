package kvm

import (
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/procstat"
)

// Usage is what a VM's QEMU has used, which is what its guest has: its vCPUs are QEMU's
// threads, and its memory is QEMU's.
func (k *KVM) Usage(h executor.Handle) (executor.Usage, bool) {
	k.mu.Lock()
	m := k.running[h.Name]
	k.mu.Unlock()
	if m == nil || m.qemu == nil || m.qemu.Process == nil {
		return executor.Usage{}, false
	}
	u, ok := procstat.Process(m.qemu.Process.Pid)
	return executor.Usage{CPU: u.CPU, Memory: u.Memory}, ok
}

// Machine is what a VM's QEMU was given. Every guest of this executor is Linux.
func (k *KVM) Machine(h executor.Handle) (executor.Machine, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	m := k.running[h.Name]
	if m == nil || m.cpus == 0 {
		return executor.Machine{}, false
	}
	return executor.Machine{OS: "linux", CPUs: m.cpus, MemoryMB: m.memoryMB}, true
}
