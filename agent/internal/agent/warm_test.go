//go:build darwin

package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/cache"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

var otherImage = protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/cirruslabs/macos-tahoe-base:latest", Platform: "darwin"}

type warmHost struct {
	a         *Agent
	cp        *controlPlane
	f         *fake.Fake
	cacheRoot string
}

// startWarmHost is an agent whose executor's guests see a slot filled after boot, as Tart's
// macOS guests do, with a shared runner and a job cache.
func startWarmHost(t *testing.T, policy config.Policy) warmHost {
	t.Helper()
	return startWarmHostWith(t, policy, func(*Options) {})
}

func startWarmHostWith(t *testing.T, policy config.Policy, with func(*Options)) warmHost {
	t.Helper()
	f := fake.New()
	f.Late = true
	root := t.TempDir()
	runner := t.TempDir()
	jobs := cache.New(filepath.Join(root, "cache"), "", 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cp, _, _, a := startTheAgent(t, policy, f, func(o *Options) {
		o.Cache = jobs
		o.Runner = oneRunner(runner)
		o.SlotDir = filepath.Join(root, "cache", "slots")
		with(o)
	})
	hello := <-cp.hellos
	cp.next(isType("capacity"))
	if want := min(policy.WarmVMsMax(), a.usualVMs()); hello.Policy.WarmVms != want {
		t.Fatalf("the host said it keeps up to %d warm VMs, not %d", hello.Policy.WarmVms, want)
	}
	return warmHost{a: a, cp: cp, f: f, cacheRoot: filepath.Join(root, "cache")}
}

// warmOf is img with this host's share of its warm VMs set to n.
func warmOf(img protocol.ImageSpec, n int) protocol.ImageSpec {
	img.WarmVms = n
	return img
}

// askWarm is the control plane asking this host for n warm VMs of image, beside a pool of
// otherImage, whose image asks for none.
func (w warmHost) askWarm(n int) {
	w.cp.send(map[string]any{
		"type": "config",
		"pools": []protocol.PoolConfig{
			{Name: "mac", Label: "mcc-macos", Image: image.Name},
			{Name: "other", Label: "mcc-tahoe", Image: otherImage.Name},
		},
		"images": []protocol.ImageSpec{warmOf(image, n), otherImage},
	})
}

// warmFor waits for a capacity report that has a warm VM of image, or none.
func (w warmHost) warmFor(t *testing.T, want bool) {
	t.Helper()
	w.cp.next(func(m map[string]any) bool {
		if m["type"] != "capacity" {
			return false
		}
		names, _ := m["images_warm"].([]any)
		return slices.Contains(names, any(image.Name)) == want
	})
}

func warmIDs(f *fake.Fake) []string {
	started, _ := f.Snapshot()
	var out []string
	for _, id := range started {
		if strings.HasPrefix(id, "warm-") {
			out = append(out, id)
		}
	}
	return out
}

func TestAWarmVMIsTiedToNoRepositoryUntilAJobIsGivenIt(t *testing.T) {
	w := startWarmHost(t, config.DefaultPolicy())
	unit := filepath.Join(w.cacheRoot, "data", "github.com+acme+one")
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unit, "earlier"), []byte("from an earlier job"), 0o644); err != nil {
		t.Fatal(err)
	}

	w.askWarm(1)
	w.warmFor(t, true)
	ids := warmIDs(w.f)
	if len(ids) != 1 {
		t.Fatalf("warm VMs booted: %v", ids)
	}
	warm := ids[0]
	_, _, opts := w.f.Given(warm)
	slot := opts.SharedDirs[slotShare]
	if !slot.Writable || opts.SharedDirs[runnerShare].Path == "" {
		t.Fatalf("a warm VM's shares: %+v", opts.SharedDirs)
	}
	if _, ok := opts.SharedDirs[cacheShare]; ok {
		t.Fatal("a warm VM was given a cache before it had a job")
	}
	if entries, _ := os.ReadDir(slot.Path); len(entries) != 0 {
		t.Fatalf("a warm VM's slot holds %v before it has a job", entries)
	}
	// The runner is copied in while the VM waits, not while a job does.
	if cmds := w.f.Commands(warm); len(cmds) != 1 || cmds[0] != warmUpScript {
		t.Fatalf("commands run in a warm VM: %q", cmds)
	}

	var sawCache bool
	var mu sync.Mutex
	w.f.SetDuring(func(h executor.Handle, script string) {
		if script == warmUpScript {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		b, err := os.ReadFile(filepath.Join(slot.Path, slotCache, "earlier"))
		sawCache = err == nil && string(b) == "from an earlier job"
		_ = os.WriteFile(filepath.Join(slot.Path, slotCache, "built"), []byte("by this job"), 0o644)
	})
	m := startMsg("a1")
	m["workload"].(map[string]any)["jit_config"] = jitFor("https://github.com/acme/one")
	w.cp.send(m)
	w.cp.next(status("a1", "finished"))

	if slices.Contains(func() []string { s, _ := w.f.Snapshot(); return s }(), "a1") {
		t.Fatal("the job had a VM booted for it although one was warm")
	}
	if _, stdin, _ := w.f.Given(warm); stdin != jitFor("https://github.com/acme/one")+"\n" {
		t.Fatal("the job's runner configuration did not reach the warm VM")
	}
	mu.Lock()
	if !sawCache {
		t.Fatal("the job did not find its repository's cache in the slot")
	}
	mu.Unlock()
	if b, err := os.ReadFile(filepath.Join(unit, "built")); err != nil || string(b) != "by this job" {
		t.Fatalf("what the job added to its cache was not kept: %q, %v", b, err)
	}
	if _, err := os.Stat(slot.Path); err == nil {
		t.Fatal("the slot was left behind")
	}
	_, stopped := w.f.Snapshot()
	if !slices.Contains(stopped, warm) {
		t.Fatal("the job's VM was not deleted")
	}
	// Another takes its place.
	waitFor(t, "another warm VM", func() bool { return len(warmIDs(w.f)) == 2 })
}

func TestAJobWithNoWarmVMOfItsImageStopsOneToMakeRoom(t *testing.T) {
	w := startWarmHost(t, config.DefaultPolicy())
	w.askWarm(2)
	waitFor(t, "two warm VMs", func() bool { return len(warmIDs(w.f)) == 2 && w.f.Running() == 2 })

	m := startMsg("b1")
	m["image"] = otherImage
	w.cp.send(m)
	w.cp.next(status("b1", "finished"))

	started, stopped := w.f.Snapshot()
	if !slices.Contains(started, "b1") {
		t.Fatalf("the job's VM was not booted: %v", started)
	}
	warm := warmIDs(w.f)
	if !slices.Contains(stopped, warm[0]) && !slices.Contains(stopped, warm[1]) {
		t.Fatalf("no warm VM was stopped to make room: stopped %v", stopped)
	}
	// Booted with a slot like any VM of the image's kind, and filled for the job.
	_, _, opts := w.f.Given("b1")
	if _, ok := opts.SharedDirs[slotShare]; !ok {
		t.Fatalf("a VM booted for its job: %+v", opts.SharedDirs)
	}
	waitFor(t, "the warm VMs back", func() bool { return w.f.Running() == 2 })
}

// heldVersions holds one question about an image's version, once armed, until it is let go.
type heldVersions struct {
	*fake.Fake
	armed      atomic.Bool
	asked, let chan struct{}
}

func (h *heldVersions) BaseVersion(ctx context.Context, img protocol.ImageSpec) string {
	if h.armed.CompareAndSwap(true, false) {
		close(h.asked)
		<-h.let
	}
	return h.Fake.BaseVersion(ctx, img)
}

// A refill that worked out what is wanted before a new configuration, and acts on it after,
// does not stop the VMs the new one asked for.
func TestARefillFromBeforeAConfigurationStopsNoneOfItsWarmVMs(t *testing.T) {
	f := fake.New()
	f.Late = true
	h := &heldVersions{Fake: f, asked: make(chan struct{}), let: make(chan struct{})}
	cp, _, _, a := startTheAgent(t, config.DefaultPolicy(), f, func(o *Options) {
		o.Executor = h
		o.SlotDir = filepath.Join(t.TempDir(), "slots")
	})
	<-cp.hellos
	ask := func(n int) {
		cp.send(map[string]any{
			"type":   "config",
			"pools":  []protocol.PoolConfig{{Name: "mac", Label: "mcc-macos", Image: image.Name}},
			"images": []protocol.ImageSpec{warmOf(image, n)},
		})
	}
	has := func(n int) bool {
		a.warm.mu.Lock()
		defer a.warm.mu.Unlock()
		return len(a.warm.vms) == n && f.Running() == n
	}
	ask(1)
	waitFor(t, "a warm VM", func() bool { return has(1) })

	h.armed.Store(true)
	acted := make(chan struct{})
	go func() {
		a.warm.refill() // knows of one
		close(acted)
	}()
	<-h.asked
	ask(2)
	// The refill for two either waits for the one held or, wrongly, goes ahead of it.
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end) && !has(2); {
		time.Sleep(5 * time.Millisecond)
	}
	close(h.let)
	<-acted
	waitFor(t, "two warm VMs", func() bool { return has(2) })
	if ids := warmIDs(f); len(ids) != 2 {
		_, stopped := f.Snapshot()
		t.Fatalf("booted %v and stopped %v to have two", ids, stopped)
	}
}

// VMs that no warm VM would do for (a job of an image that keeps none warm, and scripts, which
// are booted without a slot) also make room among warm VMs: max_vms counts both, and Apple's
// limit counts every macOS guest.
func TestAVMNoWarmVMWouldDoForStopsAWarmVMToMakeRoom(t *testing.T) {
	linux := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux"}
	for _, c := range []struct {
		name string
		msg  map[string]any
	}{
		{"a job of a Linux image with none warm, within max_vms", func() map[string]any {
			m := startMsg("b1")
			m["image"] = linux
			return m
		}()},
		{"a script in a macOS VM, within Apple's two", func() map[string]any {
			m := scriptStart("b1", "true")
			m["image"] = otherImage
			return m
		}()},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := startWarmHost(t, scriptPolicy())
			w.cp.send(map[string]any{
				"type": "config",
				"pools": []protocol.PoolConfig{
					{Name: "mac", Label: "mcc-macos", Image: image.Name},
					{Name: "other", Label: "mcc-tahoe", Image: otherImage.Name},
					{Name: "ubuntu", Label: "mcc-ubuntu-latest", Image: linux.Name},
				},
				"images": []protocol.ImageSpec{warmOf(image, 2), otherImage, linux},
			})
			waitFor(t, "two warm VMs", func() bool { return len(warmIDs(w.f)) == 2 && w.f.Running() == 2 })

			w.cp.send(c.msg)
			w.cp.next(status("b1", "finished"))

			n, ok := w.f.RunningAtStart("b1")
			if !ok {
				t.Fatal("the VM was not started")
			}
			if n > 1 {
				t.Fatalf("the VM started beside %d others, on a host of max_vms 2", n)
			}
			_, stopped := w.f.Snapshot()
			warm := warmIDs(w.f)
			if !slices.Contains(stopped, warm[0]) && !slices.Contains(stopped, warm[1]) {
				t.Fatalf("no warm VM was stopped to make room: stopped %v", stopped)
			}
		})
	}
}

// A Linux image keeps warm VMs as a macOS one does: its guests mount their shares at boot and
// see the slot filled later. Its VMs are not bound by Apple's two, only by max_vms.
func TestALinuxImageKeepsWarmVMsAndAJobTakesOne(t *testing.T) {
	policy := config.DefaultPolicy()
	policy.MaxVMs = 3
	w := startWarmHost(t, policy)
	linux := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux"}
	w.cp.send(map[string]any{
		"type":   "config",
		"pools":  []protocol.PoolConfig{{Name: "ubuntu", Label: "mcc-ubuntu-latest", Image: linux.Name}},
		"images": []protocol.ImageSpec{warmOf(linux, 3)},
	})
	waitFor(t, "three warm Linux VMs", func() bool { return len(warmIDs(w.f)) == 3 && w.f.Running() == 3 })
	ids := warmIDs(w.f)
	for _, id := range ids {
		_, _, opts := w.f.Given(id)
		if !opts.SharedDirs[slotShare].Writable {
			t.Fatalf("a warm Linux VM's shares: %+v", opts.SharedDirs)
		}
		// The runner is copied in the Linux way while the VM waits.
		if cmds := w.f.Commands(id); len(cmds) != 1 || cmds[0] != warmUpScriptLinux {
			t.Fatalf("commands run in a warm Linux VM: %q", cmds)
		}
	}

	m := startMsg("a1")
	m["image"] = linux
	w.cp.send(m)
	w.cp.next(status("a1", "finished"))
	if started, _ := w.f.Snapshot(); slices.Contains(started, "a1") {
		t.Fatal("the Linux job had a VM booted for it although three were warm")
	}
	var took string
	for _, id := range ids {
		if cmds := w.f.Commands(id); len(cmds) == 2 {
			took = id
			if cmds[1] != githubRunnerScriptLinux {
				t.Fatalf("the job ran %q in the warm VM, not the Linux entry script", cmds[1])
			}
		}
	}
	if took == "" {
		t.Fatal("no warm VM ran the job")
	}
	waitFor(t, "another warm Linux VM", func() bool { return len(warmIDs(w.f)) == 4 })
}

func TestAWarmVMOfAnOlderImageIsNotGivenAJob(t *testing.T) {
	w := startWarmHost(t, config.DefaultPolicy())
	w.f.SetVersion("v1")
	w.askWarm(1)
	w.warmFor(t, true)
	old := warmIDs(w.f)[0]

	ran := len(w.f.Commands(old)) // its warm-up
	w.f.SetVersion("v2")
	w.cp.send(startMsg("a1"))
	w.cp.next(status("a1", "finished"))
	// The job runs in a VM of the newer image: one booted for it, or a newer warm VM if the
	// pool had already replaced the older one, which anything that refills it may do first
	// (the other image becoming ready does, on a busy machine).
	if len(w.f.Commands(old)) != ran {
		t.Fatal("the job was given a VM of the older image")
	}
	waitFor(t, "the older warm VM stopped and a new one booted", func() bool {
		_, stopped := w.f.Snapshot()
		return slices.Contains(stopped, old) && len(warmIDs(w.f)) >= 2
	})
}

func TestTheOwnerCanSayNoToWarmVMs(t *testing.T) {
	policy := config.DefaultPolicy()
	none := 0
	policy.WarmVMs = &none
	w := startWarmHost(t, policy)
	w.askWarm(1)
	w.cp.send(startMsg("a1"))
	w.cp.next(status("a1", "finished"))
	time.Sleep(50 * time.Millisecond)
	if ids := warmIDs(w.f); len(ids) != 0 {
		t.Fatalf("warm VMs booted against the owner's policy: %v", ids)
	}
}

func TestDrainingStopsTheWarmVMs(t *testing.T) {
	w := startWarmHost(t, config.DefaultPolicy())
	w.askWarm(1)
	w.warmFor(t, true)
	a := w.a
	a.Drain(DrainOwner)
	waitFor(t, "the warm VM stopped", func() bool { return w.f.Running() == 0 })
	a.Resume(DrainOwner)
	waitFor(t, "a warm VM again", func() bool { return w.f.Running() == 1 })
}

func TestTheHostKeepsNoMoreWarmVMsThanItsOwnerAllows(t *testing.T) {
	policy := config.DefaultPolicy()
	one := 1
	policy.WarmVMs = &one
	w := startWarmHost(t, policy)
	w.askWarm(2)
	w.warmFor(t, true)
	time.Sleep(50 * time.Millisecond)
	if ids := warmIDs(w.f); len(ids) != 1 {
		t.Fatalf("warm VMs booted: %v", ids)
	}
}

func TestAHostThatCannotFillASlotLaterSaysItKeepsNoWarmVMs(t *testing.T) {
	cp, _, _ := startAgent(t, config.DefaultPolicy(), fake.New())
	if got := (<-cp.hellos).Policy.WarmVms; got != 0 {
		t.Fatalf("the host said it keeps up to %d warm VMs", got)
	}
}

func TestAWarmVMOfTheOldSizeIsReplacedWhenTheOwnerChangesIt(t *testing.T) {
	w := startWarmHost(t, config.DefaultPolicy())
	w.askWarm(1)
	w.warmFor(t, true)
	old := warmIDs(w.f)[0]

	big := executor.Resources{CPUs: 8, MemoryMB: 20480}
	p := config.DefaultPolicy()
	p.CPUs, p.MemoryMB = big.CPUs, big.MemoryMB
	w.a.ApplyPolicy(PolicyChange{Machine: p, Clouds: map[string]config.Policy{config.DefaultCloud: p}, Resources: big})
	waitFor(t, "the warm VM of the old size stopped and one of the new size booted", func() bool {
		_, stopped := w.f.Snapshot()
		ids := warmIDs(w.f)
		if !slices.Contains(stopped, old) || len(ids) < 2 {
			return false
		}
		_, _, opts := w.f.Given(ids[len(ids)-1])
		return opts.Resources == big
	})
}

func TestAWarmVMGivesWayToAJobThatNeedsItsMemory(t *testing.T) {
	p := scriptPolicy()
	p.VMAdmit, p.MaxVMs = "compute", config.NoLimit
	w := startWarmHostWith(t, p, func(o *Options) {
		o.Resources = executor.Resources{CPUs: 4, MemoryMB: 8192}
		o.machine = func() machineNow { return machineNow{cpus: 16, total: 32 * gib, available: 26 * gib} }
	})
	w.cp.send(linuxConfig(2))
	waitFor(t, "two warm VMs", func() bool { return len(warmIDs(w.f)) == 2 && w.f.Running() == 2 })
	// 18 GB to give, of which the warm VMs are to have 16: a job of 16 GB needs both gone.
	w.cp.send(sized("large", 8, 16384, 0))
	w.cp.next(status("large", "finished"))
	if n, ok := w.f.RunningAtStart("large"); !ok || n != 0 {
		t.Fatalf("the large VM started beside %d others (%v)", n, ok)
	}
}
