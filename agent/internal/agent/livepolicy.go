package agent

// The owner's policy can change while the agent runs. What it governs from one piece of work
// to the next (how many VMs, how big, which images and repositories, which tasks, when) takes
// effect at once: running work keeps what it was started with, and the next start, capacity
// report and warm VM go by the new policy. What the agent sets up only when it starts, such as
// the job caches or the host's own runner, cannot change under it; config.KeepFixed keeps those
// as they were, and the agent switches to a fresh copy of itself once it is idle, as it does for
// an upgrade.

import (
	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// policies is what the agent runs under now. A change replaces it whole, so that a reader never
// sees half of one policy and half of another.
type policies struct {
	// machine is the machine's policy: what is true of it whichever cloud asks.
	machine config.Policy
	// clouds is each cloud's policy, by the cloud's name: the machine's with that cloud's say.
	clouds map[string]config.Policy
	// resources is what each VM is given.
	resources executor.Resources
}

// policy is the machine's policy now.
func (a *Agent) policy() config.Policy { return a.live.Load().machine }

// resources is what a VM started now is given.
func (a *Agent) resources() executor.Resources { return a.live.Load().resources }

// policy is this cloud's policy now.
func (c *cloud) policy() config.Policy { return c.a.live.Load().clouds[c.name] }

// PolicyChange is a policy the owner put in place of the one the agent runs under.
type PolicyChange struct {
	Machine config.Policy
	// Clouds holds every cloud's policy, by name.
	Clouds    map[string]config.Policy
	Resources executor.Resources
	// Fixed names what the owner changed that the agent can change only by starting again.
	// The policies above keep those as they were; with any, the agent switches to a fresh copy
	// of itself once it is idle.
	Fixed []string
}

// ApplyPolicy puts a changed policy in force. Running work keeps what it was started with.
// Each control plane is told the new policy and what the host will take under it, and warm VMs
// that a job would no longer be given, such as ones of the old size, are replaced.
func (a *Agent) ApplyPolicy(ch PolicyChange) {
	clouds := map[string]config.Policy{}
	for _, c := range a.clouds {
		p, ok := ch.Clouds[c.name]
		if !ok {
			// A cloud the change says nothing of keeps what it had.
			p = c.policy()
		}
		clouds[c.name] = p
	}
	a.live.Store(&policies{machine: ch.Machine, clouds: clouds, resources: ch.Resources})
	a.log.Info("policy changed; new work goes by it", "max_vms", ch.Machine.MaxVMs, "cpus", ch.Resources.CPUs, "memory_mb", ch.Resources.MemoryMB, "disk_gb", ch.Resources.DiskGB)
	for _, c := range a.clouds {
		c.sendPolicy()
		c.sendCapacity()
		c.wakeTailnet()
	}
	a.refillWarm()
	if len(ch.Fixed) == 0 {
		return
	}
	if err := a.RequestSwitch("", nil); err != nil {
		a.log.Warn("the policy changed what the agent sets up when it starts, and it cannot start again by itself: restart it to apply them", "fields", ch.Fixed, "err", err)
		return
	}
	a.log.Warn("the policy changed what the agent sets up when it starts; it starts again to apply them once it is idle", "fields", ch.Fixed)
}

// sendPolicy tells this cloud's control plane the policy the host runs under now.
func (c *cloud) sendPolicy() {
	c.policyTelling.Lock()
	defer c.policyTelling.Unlock()
	p := c.policyReport()
	if c.send(&protocol.Policy{Type: protocol.TypePolicy, Policy: p}) {
		c.tailnetKnown.Store(p.Tailnet.Routes != nil)
	}
}
