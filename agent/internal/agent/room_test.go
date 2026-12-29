package agent

import (
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

const gib = uint64(1) << 30

func run(cores float64, memoryGB int, now float64, memoryNow uint64) holding {
	return holding{needs: config.Needs{CPUCores: cores, MemoryMB: memoryGB * 1024}, cores: now, memory: memoryNow * gib}
}

func TestRoomForAnotherRun(t *testing.T) {
	compute := config.HostTasks{Enabled: true, Admit: "compute"}
	big := machineNow{cpus: 10, total: 64 * gib, available: 40 * gib}
	small := config.Needs{CPUCores: 2, MemoryMB: 4096}
	for _, c := range []struct {
		name      string
		m         machineNow
		policy    config.HostTasks
		runs, vms []holding
		idle      bool
		needs     config.Needs
		cores     float64
		memoryGB  float64
		refused   string // "" for admitted
	}{
		{name: "beside nothing of ours", m: big, policy: compute, needs: small, cores: 15, memoryGB: 32},
		{name: "a run that has only begun is still to grow", m: big, policy: compute, needs: small,
			runs: []holding{run(3, 30, 0, 1)}, cores: 12, memoryGB: 3, refused: "needs 4096 MB of memory, and the host has 3072 MB"},
		{name: "one that has what it was expected to have is in what is available", m: big, policy: compute, needs: small,
			runs: []holding{run(3, 30, 0, 30)}, cores: 12, memoryGB: 32},
		{name: "and one that has more", m: big, policy: compute, needs: small,
			runs: []holding{run(3, 2, 0, 30)}, cores: 12, memoryGB: 32},
		{name: "CPU goes by what a run is expected to use while it uses less", m: big, policy: compute, needs: small,
			runs: []holding{run(14, 1, 1, 1)}, cores: 1, memoryGB: 32, refused: "needs 2.0 CPUs, and the host has 1.0"},
		{name: "and by what it does use while that is more", m: machineNow{cpus: 10, total: 64 * gib, available: 40 * gib, busy: 9}, policy: compute, needs: small,
			runs: []holding{run(1, 1, 9, 1)}, cores: 6, memoryGB: 32},
		{name: "what else the machine does counts once", m: machineNow{cpus: 10, total: 64 * gib, available: 40 * gib, busy: 9}, policy: compute, needs: small,
			runs: []holding{run(6, 1, 4, 1)}, cores: 4, memoryGB: 32},
		{name: "a VM may take all it was given", m: big, policy: compute, needs: small,
			vms: []holding{run(0, 16, 0, 2), run(0, 16, 0, 0)}, cores: 15, memoryGB: 2, refused: "no room: it needs 4096 MB"},
		{name: "the owner's reserve and overcommit", m: big, policy: config.HostTasks{Enabled: true, Admit: "compute", CPUOvercommit: 1, MemoryReserveMB: 20 * 1024}, needs: small, cores: 10, memoryGB: 20},
		{name: "a tenth of a large machine is kept", m: machineNow{cpus: 10, total: 200 * gib, available: 100 * gib}, policy: compute, needs: small, cores: 15, memoryGB: 80},
		{name: "short of memory", m: machineNow{cpus: 10, total: 64 * gib, available: 40 * gib, pressure: "warning"}, policy: compute, needs: small, cores: 15, memoryGB: 32, refused: "pressure is warning"},
		{name: "short of memory, and idle", m: machineNow{cpus: 10, total: 64 * gib, available: 40 * gib, pressure: "critical"}, policy: compute, needs: small, idle: true, cores: 15, memoryGB: 32, refused: "pressure is critical"},
		{name: "an idle host takes one of any size", m: machineNow{cpus: 2, total: 8 * gib, available: 4 * gib}, policy: compute, idle: true, needs: config.Needs{CPUCores: 100, MemoryMB: 1 << 20}, cores: 3, memoryGB: -4},
	} {
		r := roomFor(c.m, c.policy, c.runs, c.vms, c.idle)
		if math.Abs(r.cores-c.cores) > 1e-6 || math.Abs(float64(r.memory)/float64(gib)-c.memoryGB) > 1e-6 {
			t.Errorf("%s: room for %.2f cores and %.2f GB, want %.2f and %.2f", c.name, r.cores, float64(r.memory)/float64(gib), c.cores, c.memoryGB)
		}
		why := r.refuses(c.needs)
		if (why == "") != (c.refused == "") || !strings.Contains(why, c.refused) {
			t.Errorf("%s: refused with %q, want %q", c.name, why, c.refused)
		}
	}
}

func TestABurstDoesNotDecideByItself(t *testing.T) {
	// 13 CPUs for 40 seconds, in a run that otherwise uses 1.
	average := 1.0
	for range 4 {
		average = smooth(average, 13, 10*time.Second)
	}
	if average < 1.5 || average > 3 {
		t.Errorf("after the burst: %.2f", average)
	}
	for range 120 {
		average = smooth(average, 13, 10*time.Second)
	}
	if average < 12 {
		t.Errorf("after 20 minutes of it: %.2f", average)
	}
}

func TestACounterThatBeganAgainGivesNoReading(t *testing.T) {
	at := func(user, idle int) []protocol.CpuTime {
		return []protocol.CpuTime{{Mode: "user", Milliseconds: user}, {Mode: "idle", Milliseconds: idle}}
	}
	if s, ok := busyShare(at(100, 100), at(130, 110)); !ok || s != 0.75 {
		t.Errorf("share %v, %v", s, ok)
	}
	if _, ok := busyShare(at(100, 100), at(130, 10)); ok {
		t.Error("a counter that fell was read")
	}
}

// computeAgent is an agent that takes work by compute on a machine the test sets.
func computeAgent(t *testing.T, change func(*config.Policy)) (*controlPlane, func(func(*machineNow))) {
	t.Helper()
	p := taskPolicy(t, filepath.Join(t.TempDir(), "record"), "sleep 30")
	p.HostTasks.Admit = "compute"
	if change != nil {
		change(&p)
	}
	var mu sync.Mutex
	m := machineNow{cpus: 8, total: 64 * gib, available: 28 * gib, pressure: "normal"}
	cp, _, _ := startHostAgent(t, p, oneRunner(""), func(o *Options) {
		o.MeasureEvery = 50 * time.Millisecond
		o.machine = func() machineNow {
			mu.Lock()
			defer mu.Unlock()
			return m
		}
	})
	return cp, func(f func(*machineNow)) {
		mu.Lock()
		defer mu.Unlock()
		f(&m)
	}
}

func needing(m map[string]any, milli, memoryMB int) map[string]any {
	m["workload"].(map[string]any)["needs"] = map[string]any{"cpu_milli": milli, "memory_mb": memoryMB}
	return m
}

func roomOf(m map[string]any) map[string]any {
	r, _ := m["room"].(map[string]any)
	return r
}

func TestAHostTakesWorkByComputeWithNoLimitOnItsNumber(t *testing.T) {
	cp, _ := computeAgent(t, nil)
	<-cp.hellos
	first := cp.next(isType("capacity"))
	r := roomOf(first)
	// 28 GB less 8 kept, and 8 CPUs half as many again.
	if r["memory_mb"] != float64(20*1024) || r["cpu_milli"] != float64(12000) || r["runs_free"] != float64(-1) || r["idle"] != true || r["pressure"] != "normal" {
		t.Fatalf("room %v", r)
	}
	// What a control plane from before room is told: three of the usual 6 GB fit.
	if first["host_slots_total"] != float64(3) || first["host_slots_free"] != float64(3) {
		t.Errorf("slots %v of %v", first["host_slots_free"], first["host_slots_total"])
	}
	task := first["tasks"].([]any)[0].(map[string]any)
	if n, _ := task["needs"].(map[string]any); n["cpu_milli"] != float64(3000) || n["memory_mb"] != float64(6144) {
		t.Errorf("a task is taken to need %v", task["needs"])
	}

	// Two of the same task at once, one that says what it needs and one that does not.
	cp.send(needing(taskStart("t1", "build", nil, 0), 500, 10*1024))
	counted := func(ids ...string) func(map[string]any) bool {
		return func(m map[string]any) bool {
			got, _ := roomOf(m)["counted"].([]any)
			return m["type"] == "capacity" && len(got) == len(ids) && got[0] == ids[0]
		}
	}
	m := cp.next(counted("t1"))
	if r := roomOf(m); r["cpu_milli"] != float64(11500) || r["idle"] != false || r["memory_mb"].(float64) < 10*1024 || r["memory_mb"].(float64) > 10*1024+200 {
		t.Errorf("beside the first: %v", r)
	}
	cp.next(status("t1", "running"))
	cp.send(taskStart("t2", "build", nil, 0))
	m = cp.next(counted("t1", "t2"))
	if r := roomOf(m); r["cpu_milli"] != float64(8500) {
		t.Errorf("beside both: %v", r)
	}
	cp.next(status("t2", "running"))

	// The third does not fit. The room goes first, so that it is not sent here again at once.
	cp.send(taskStart("t3", "build", nil, 0))
	seen := false
	refused := cp.next(func(m map[string]any) bool {
		seen = seen || m["type"] == "capacity"
		return status("t3", "failed")(m)
	})
	if refused["code"] != "refused_capacity" || !strings.Contains(refused["reason"].(string), "needs 6144 MB") || !seen {
		t.Errorf("refused with %v, told of the room first: %v", refused, seen)
	}
}

func TestPressureStopsNewWorkAndNotWhatRuns(t *testing.T) {
	cp, set := computeAgent(t, nil)
	<-cp.hellos
	cp.next(isType("capacity"))
	cp.send(taskStart("t1", "build", nil, 0))
	cp.next(status("t1", "running"))
	set(func(m *machineNow) { m.pressure = "critical" })
	m := cp.next(func(m map[string]any) bool { return m["type"] == "capacity" && roomOf(m)["pressure"] == "critical" })
	if m["host_slots_free"] != nil && m["host_slots_free"] != float64(0) {
		t.Errorf("slots free under pressure: %v", m["host_slots_free"])
	}
	cp.send(needing(taskStart("t2", "build", nil, 0), 100, 100))
	if f := cp.next(status("t2", "failed")); f["code"] != "refused_capacity" {
		t.Errorf("%v", f)
	}
	set(func(m *machineNow) { m.pressure = "normal" })
	cp.next(func(m map[string]any) bool { return m["type"] == "capacity" && roomOf(m)["pressure"] == "normal" })
	cp.send(needing(taskStart("t3", "build", nil, 0), 100, 100))
	cp.next(status("t3", "running"))
	// The first is where it was.
	cp.send(taskStart("t1", "build", nil, 0))
	cp.next(status("t1", "running"))
}

func TestAnOwnersLimitsHoldBesideCompute(t *testing.T) {
	cp, _ := computeAgent(t, func(p *config.Policy) {
		p.HostTasks.Max = 2
		b := p.Tasks["build"]
		b.MaxConcurrent = 1
		b.Needs = &config.Needs{CPUCores: 0.5, MemoryMB: 64}
		p.Tasks["build"] = b
		b.MaxConcurrent = 0
		p.Tasks["other"] = b
	})
	<-cp.hellos
	if r := roomOf(cp.next(isType("capacity"))); r["runs_free"] != float64(2) {
		t.Fatalf("room %v", r)
	}
	cp.send(taskStart("t1", "build", nil, 0))
	cp.next(status("t1", "running"))
	cp.send(taskStart("t2", "build", nil, 0))
	if f := cp.next(status("t2", "failed")); !strings.Contains(f["reason"].(string), "already has 1 runs") {
		t.Errorf("%v", f)
	}
	cp.send(taskStart("t3", "other", nil, 0))
	cp.next(status("t3", "running"))
	cp.send(taskStart("t4", "other", nil, 0))
	if f := cp.next(status("t4", "failed")); f["reason"] != "refused: no free host slot" {
		t.Errorf("%v", f)
	}
}

func TestWithoutComputeSlotsAreCountedAsBefore(t *testing.T) {
	cp, _ := computeAgent(t, func(p *config.Policy) { p.HostTasks.Admit, p.HostTasks.Max = "", 2 })
	<-cp.hellos
	m := cp.next(isType("capacity"))
	if m["host_slots_total"] != float64(2) || m["host_slots_free"] != float64(2) || m["room"] != nil {
		t.Fatalf("capacity %v", m)
	}
	if task := m["tasks"].([]any)[0].(map[string]any); task["needs"] != nil {
		t.Errorf("task %v", task)
	}
	// Far more than the machine has, which nobody looks at.
	for _, id := range []string{"t1", "t2"} {
		cp.send(needing(taskStart(id, "build", nil, 0), 1000000, 1<<20))
		cp.next(status(id, "running"))
	}
	cp.send(taskStart("t3", "build", nil, 0))
	if f := cp.next(status("t3", "failed")); f["reason"] != "refused: no free host slot" {
		t.Errorf("%v", f)
	}
}

func urgent(m map[string]any, milli, memoryMB int) map[string]any {
	needing(m, milli, memoryMB)["workload"].(map[string]any)["urgent"] = true
	return m
}

func urgentFree(n int) func(map[string]any) bool {
	return func(m map[string]any) bool {
		got, _ := m["urgent_free"].(float64)
		return m["type"] == "capacity" && int(got) == n
	}
}

func TestAFullHostTakesTwoSmallUrgentRuns(t *testing.T) {
	for _, admit := range []string{"slots", "compute"} {
		t.Run(admit, func(t *testing.T) {
			cp, _ := computeAgent(t, func(p *config.Policy) {
				p.HostTasks.Admit, p.HostTasks.Max = admit, 1
				b := p.Tasks["build"]
				b.MaxConcurrent = 1
				p.Tasks["build"] = b
			})
			<-cp.hellos
			cp.next(urgentFree(2))
			cp.send(taskStart("t1", "build", nil, 0))
			cp.next(status("t1", "running"))
			// Too large, and not urgent, on a host that is full.
			for id, m := range map[string]map[string]any{
				"t2": urgent(taskStart("t2", "build", nil, 0), 1001, 1024),
				"t3": urgent(taskStart("t3", "build", nil, 0), 500, 2049),
				"t4": needing(taskStart("t4", "build", nil, 0), 500, 1024),
			} {
				cp.send(m)
				if f := cp.next(status(id, "failed")); f["code"] != "refused_capacity" {
					t.Errorf("%s: %v", id, f)
				}
			}
			cp.send(urgent(taskStart("u1", "build", nil, 0), 500, 1024))
			cp.next(urgentFree(1))
			cp.next(status("u1", "running"))
			cp.send(urgent(taskStart("u2", "build", nil, 0), 1000, 2048))
			cp.next(urgentFree(0))
			cp.next(status("u2", "running"))
			cp.send(urgent(taskStart("u3", "build", nil, 0), 500, 1024))
			if f := cp.next(status("u3", "failed")); f["code"] != "refused_capacity" || !strings.Contains(f["reason"].(string), "the most allowed") {
				t.Errorf("a third: %v", f)
			}
			// One that ends makes way for the next.
			cp.send(map[string]any{"type": "stop", "assignment_id": "u1"})
			cp.next(status("u1", "failed"))
			cp.next(urgentFree(1))
			cp.send(urgent(taskStart("u4", "build", nil, 0), 500, 1024))
			cp.next(status("u4", "running"))
		})
	}
}

func TestUrgentRunsTakeTheReserveAndNotMemoryThereIsNot(t *testing.T) {
	cp, set := computeAgent(t, nil)
	<-cp.hellos
	cp.next(urgentFree(2))
	// Work of 28 GB on a machine with 28 GB available leaves none.
	cp.send(needing(taskStart("t1", "build", nil, 0), 20000, 28*1024))
	cp.next(status("t1", "running"))
	cp.send(urgent(taskStart("u1", "build", nil, 0), 500, 1024))
	if f := cp.next(status("u1", "failed")); f["code"] != "refused_capacity" {
		t.Errorf("without memory: %v", f)
	}
	// 3 GB more: inside the 8 the owner keeps free, and enough for one of any small size.
	set(func(m *machineNow) { m.available = 31 * gib })
	cp.send(needing(taskStart("t2", "build", nil, 0), 100, 1024))
	if f := cp.next(status("t2", "failed")); !strings.Contains(f["reason"].(string), "of memory") {
		t.Errorf("an ordinary run took the reserve: %v", f)
	}
	cp.send(urgent(taskStart("u2", "build", nil, 0), 500, 2048))
	cp.next(status("u2", "running"))
	cp.send(urgent(taskStart("u3", "build", nil, 0), 500, 2048))
	cp.next(status("u3", "failed"))
	set(func(m *machineNow) { m.available, m.pressure = 60*gib, "warning" })
	cp.send(urgent(taskStart("u4", "build", nil, 0), 500, 1024))
	if f := cp.next(status("u4", "failed")); !strings.Contains(f["reason"].(string), "pressure") {
		t.Errorf("under pressure: %v", f)
	}
}

func TestUrgentRunsNeedAnOwnerWhoAllowsWorkOnTheHost(t *testing.T) {
	cp, _ := computeAgent(t, func(p *config.Policy) { p.HostTasks = config.HostTasks{} })
	<-cp.hellos
	if m := cp.next(isType("capacity")); m["urgent_free"] != nil {
		t.Errorf("capacity %v", m)
	}
	cp.send(urgent(taskStart("u1", "build", nil, 0), 500, 1024))
	if f := cp.next(status("u1", "failed")); f["code"] != "refused_policy" {
		t.Errorf("%v", f)
	}
}

// A workflow cannot say what its job needs. Its pool can, and the control plane passes that on.
func TestAGitHubJobIsTakenByWhatItsPoolSaysItNeeds(t *testing.T) {
	p := taskPolicy(t, filepath.Join(t.TempDir(), "record"), "sleep 30")
	p.AllowedGitHubURLs = []string{acme}
	p.HostTasks.Admit, p.HostTasks.GitHubRunner = "compute", true
	cp, _, _ := startHostAgent(t, p, oneRunner(stubRunner(t, filepath.Join(t.TempDir(), "job"))), func(o *Options) {
		o.machine = func() machineNow {
			return machineNow{cpus: 8, total: 64 * gib, available: 12 * gib, pressure: "normal"}
		}
	})
	<-cp.hellos
	cp.next(isType("capacity"))
	// Beside this run, the host has about 3 GB to give and is not idle.
	cp.send(needing(taskStart("t1", "build", nil, 0), 500, 1024))
	cp.next(status("t1", "running"))

	cp.send(hostStart("h1", jitFor(acme)))
	if f := cp.next(status("h1", "failed")); f["code"] != "refused_capacity" || !strings.Contains(f["reason"].(string), "needs 6144 MB") {
		t.Errorf("one of unknown size: %v", f)
	}
	cp.send(needing(hostStart("h2", jitFor(acme)), 500, 512))
	cp.next(status("h2", "running"))
}
