package tart

import (
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/procstat"
)

// vmProcess is the process of Apple's Virtualization framework that a guest runs in. It is not
// `tart run`, nor its child, but a service of the framework's own, so it is found by what it
// has open: the VM's disk.
const vmProcess = "com.apple.Virtualization.VirtualMachine"

// Usage is what the guest of a VM this agent is running has used: its CPU time, and the
// memory the host has given it.
func (t *Tart) Usage(h executor.Handle) (executor.Usage, bool) {
	t.mu.Lock()
	_, running := t.running[h.Name]
	pid := t.vmPID[h.Name]
	t.mu.Unlock()
	if !running {
		return executor.Usage{}, false
	}
	if pid != 0 {
		if u, ok := procstat.Process(pid); ok {
			return executor.Usage{CPU: u.CPU, Memory: u.Memory}, true
		}
	}
	pid, ok := procstat.WithOpenFile(vmProcess, "/vms/"+h.Name+"/disk.img")
	if !ok {
		return executor.Usage{}, false
	}
	t.mu.Lock()
	if t.vmPID == nil {
		t.vmPID = map[string]int{}
	}
	t.vmPID[h.Name] = pid
	t.mu.Unlock()
	u, ok := procstat.Process(pid)
	return executor.Usage{CPU: u.CPU, Memory: u.Memory}, ok
}
