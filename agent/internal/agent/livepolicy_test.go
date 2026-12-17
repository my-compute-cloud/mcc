package agent

import (
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

func TestAChangedPolicyGoesForTheNextJobAndRunningOnesKeepTheirs(t *testing.T) {
	f := fake.New()
	f.TakeJob, f.Block = true, true
	small := executor.Resources{CPUs: 4, MemoryMB: 8192}
	policy := config.DefaultPolicy()
	policy.MaxVMs = 3
	cp, _, _, a := startTheAgent(t, policy, f, func(o *Options) { o.Resources = small })
	<-cp.hellos
	cp.next(isType("capacity"))

	cp.send(startMsg("a1"))
	cp.next(status("a1", "running"))

	big := executor.Resources{CPUs: 8, MemoryMB: 20480}
	bigger := policy
	bigger.MaxVMs, bigger.CPUs, bigger.MemoryMB = 2, big.CPUs, big.MemoryMB
	a.ApplyPolicy(PolicyChange{Machine: bigger, Clouds: map[string]config.Policy{config.DefaultCloud: bigger}, Resources: big})

	told := cp.next(isType("policy"))
	if p := told["policy"].(map[string]any); p["max_vms"].(float64) != 2 || p["memory_mb"].(float64) != 20480 {
		t.Fatalf("the control plane was told %v", p)
	}
	c := cp.next(isType("capacity"))
	if c["slots_total"].(float64) != 2 || c["slots_free"].(float64) != 1 {
		t.Fatalf("capacity under the new policy: %v", c)
	}

	cp.send(startMsg("a2"))
	cp.next(status("a2", "running"))
	_, _, first := f.Given("a1")
	_, _, second := f.Given("a2")
	if first.Resources != small {
		t.Fatalf("the running job's VM was changed: %+v", first.Resources)
	}
	if second.Resources != big {
		t.Fatalf("the next job's VM has %+v, not the new size", second.Resources)
	}
	// Two VMs is all the new policy allows.
	cp.send(startMsg("a3"))
	if m := cp.next(status("a3", "failed")); m["code"] != "refused_capacity" {
		t.Fatalf("a third VM: %v", m)
	}
}
