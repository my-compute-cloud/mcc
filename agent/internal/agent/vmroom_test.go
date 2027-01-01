package agent

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// vmComputeHost is an agent that takes VMs by compute, of 4 CPUs and 8 GB unless a pool says, on a
// machine of 16 CPUs and 64 GB with 48 GB available: 40 GB to give beside the 8 kept.
func vmComputeHost(t *testing.T, change func(*config.Policy), with ...func(*Options)) (*controlPlane, interface {
	Snapshot() ([]string, []string)
}) {
	t.Helper()
	p := scriptPolicy()
	p.VMAdmit, p.MaxVMs = "compute", config.NoLimit
	if change != nil {
		change(&p)
	}
	var mu sync.Mutex
	m := machineNow{cpus: 16, total: 64 * gib, available: 48 * gib, pressure: "normal"}
	cp, f, _ := startHostAgent(t, p, oneRunner(""), append([]func(*Options){func(o *Options) {
		o.MeasureEvery = 50 * time.Millisecond
		o.Resources = executor.Resources{CPUs: 4, MemoryMB: 8192}
		o.machine = func() machineNow {
			mu.Lock()
			defer mu.Unlock()
			return m
		}
	}}, with...)...)
	f.Block = true
	<-cp.hellos
	return cp, f
}

func linuxConfig(warm int) map[string]any {
	linux := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux", WarmVms: warm}
	return map[string]any{"type": "config", "images": []protocol.ImageSpec{linux},
		"pools": []protocol.PoolConfig{{Name: "ubuntu", Label: "mcc-ubuntu", Image: "ubuntu"}}}
}

func sized(id string, cpus, memoryMB, swapMB int) map[string]any {
	m := startMsg(id)
	m["image"] = protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux"}
	if cpus > 0 {
		m["size"] = protocol.VmSize{Cpus: cpus, MemoryMb: memoryMB, SwapMb: swapMB}
	}
	return m
}

func TestVMsOfDifferentSizesShareAHostByWhatTheyNeed(t *testing.T) {
	cp, f := vmComputeHost(t, nil)
	first := cp.next(isType("capacity"))
	r := first["vm_room"].(map[string]any)
	// The machine holds 7 VMs of 8 GB beside what is kept, and has room for 5 now.
	if r["memory_mb"] != float64(40*1024) || r["cpu_milli"] != float64(24000) || r["runs_free"] != float64(-1) ||
		first["slots_total"] != float64(7) || first["slots_free"] != float64(5) {
		t.Fatalf("capacity %v", first)
	}
	cp.send(linuxConfig(0))
	cp.next(isType("capacity"))
	for _, s := range []map[string]any{sized("large", 8, 16384, 8192), sized("usual", 0, 0, 0), sized("slim", 2, 4096, 0)} {
		cp.send(s)
		cp.next(status(s["assignment_id"].(string), "running"))
	}
	// 12 GB are left: not another large one, and a refusal for want of room, not by policy.
	cp.send(sized("second", 8, 16384, 0))
	if got := cp.next(status("second", "failed")); got["code"] != codeRefusedCapacity || !strings.Contains(got["reason"].(string), "needs 16384 MB of memory, and the host has 12288 MB") {
		t.Fatalf("the second large VM: %v", got)
	}
	cp.send(sized("slim2", 2, 4096, 0))
	cp.next(status("slim2", "running"))
	// One that could never fit is the owner's to refuse: waiting would not help.
	cp.send(sized("huge", 8, 60*1024, 0))
	if got := cp.next(status("huge", "failed")); got["code"] != codeRefusedPolicy {
		t.Fatalf("a VM larger than the machine: %v", got)
	}
	started, _ := f.Snapshot()
	if want := []string{"large", "usual", "slim", "slim2"}; !slices.Equal(started, want) {
		t.Fatalf("started %v, want %v", started, want)
	}
}

func TestAVMIsGivenItsPoolsSize(t *testing.T) {
	p := scriptPolicy()
	p.VMAdmit, p.MaxVMs = "compute", config.NoLimit
	cp, f, _ := startHostAgent(t, p, oneRunner(""), func(o *Options) {
		o.Resources = executor.Resources{CPUs: 4, MemoryMB: 8192, DiskGB: 60}
		o.machine = func() machineNow { return machineNow{cpus: 16, total: 64 * gib, available: 48 * gib} }
	})
	<-cp.hellos
	cp.send(linuxConfig(0))
	cp.send(sized("a", 8, 16384, 8192))
	cp.next(status("a", "finished"))
	if got, want := f.Options["a"].Resources, (executor.Resources{CPUs: 8, MemoryMB: 16384, DiskGB: 60, SwapMB: 8192}); got != want {
		t.Fatalf("given %+v, want %+v", got, want)
	}
}

func TestAHostThatCountsItsVMsGivesNoneLargerThanItsOwnSize(t *testing.T) {
	p := scriptPolicy()
	cp, _, _ := startHostAgent(t, p, oneRunner(""), func(o *Options) { o.Resources = executor.Resources{CPUs: 4, MemoryMB: 8192} })
	<-cp.hellos
	c := cp.next(isType("capacity"))
	if _, ok := c["vm_room"]; ok || c["vm_max"].(map[string]any)["memory_mb"] != float64(8192) {
		t.Fatalf("capacity %v", c)
	}
	cp.send(linuxConfig(0))
	cp.send(sized("large", 8, 16384, 0))
	if got := cp.next(status("large", "failed")); got["code"] != codeRefusedPolicy {
		t.Fatalf("a large VM: %v", got)
	}
	cp.send(sized("slim", 2, 4096, 0))
	cp.next(status("slim", "finished"))
}

func TestWorkOnTheHostItselfLeavesRoomForAVM(t *testing.T) {
	compute := func(keep *int) func(*config.Policy) {
		return func(p *config.Policy) {
			p.HostTasks = config.HostTasks{Enabled: true, AllowSameUser: true, Admit: "compute"}
			p.Tasks = map[string]config.Task{"build": {Command: []string{"/bin/sh"}}}
			p.KeepRoomForVMs = keep
		}
	}
	none := 0
	for _, c := range []struct {
		keep *int
		want float64
	}{{nil, 32 * 1024}, {&none, 40 * 1024}} {
		cp, _ := vmComputeHost(t, compute(c.keep))
		got := cp.next(isType("capacity"))
		if got["room"].(map[string]any)["memory_mb"] != c.want || got["vm_room"].(map[string]any)["memory_mb"] != float64(40*1024) {
			t.Fatalf("room %v, vm_room %v; want %v for work on the host", got["room"], got["vm_room"], c.want)
		}
	}
}
