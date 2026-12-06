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
