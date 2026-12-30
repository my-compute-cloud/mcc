package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/identity"
)

// startOwned starts an agent the test can also talk to directly, as its owner would.
func startOwned(t *testing.T, f *fake.Fake) (*Agent, *controlPlane, context.Context) {
	id := identity.FromSeed(make([]byte, 32))
	cp := newControlPlane(t, id)
	a := New(Options{
		ServerURL: cp.srv.URL, HostID: "host-1", Identity: id, Policy: config.DefaultPolicy(), Executor: f,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = a.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-cp.hellos
	cp.next(func(m map[string]any) bool {
		imgs, _ := m["images_ready"].([]any)
		return m["type"] == "capacity" && len(imgs) == 1
	})
	return a, cp, ctx
}

func capacityWith(accepting bool, draining string) func(map[string]any) bool {
	return func(m map[string]any) bool {
		d, _ := m["draining"].(string)
		return m["type"] == "capacity" && m["accepting"] == accepting && d == draining
	}
}

// The control plane keeps the last capacity it is told, so an older one must never be sent
// after a newer one, however the two were started.
func TestTheLastCapacitySentIsTheLatest(t *testing.T) {
	a, cp, _ := startOwned(t, fake.New())
	c := a.clouds[0]
	// One capacity is read, and held back before it is sent...
	taken, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	c.capacity.Lock()
	c.capacityTaken = func() { once.Do(func() { close(taken); <-release }) }
	c.capacity.Unlock()
	go c.sendCapacity()
	<-taken
	// ...while the owner drains the host, which says so in a capacity of its own.
	drained := make(chan struct{})
	go func() {
		a.Drain(DrainOwner)
		close(drained)
	}()
	time.Sleep(50 * time.Millisecond) // time enough for that one to overtake the held one, if it could
	close(release)
	<-drained

	var last map[string]any
	for quiet := false; !quiet; {
		select {
		case m := <-cp.msgs:
			if m["type"] == "capacity" {
				last = m
			}
		case <-time.After(300 * time.Millisecond):
			quiet = true
		}
	}
	if last == nil || last["draining"] != "owner" {
		t.Fatalf("the last capacity sent says it is not draining: %v", last)
	}
}

func TestDrainingTakesNothingNewAndLetsRunningWorkFinish(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)

	cp.send(startMsg("d1"))
	cp.next(status("d1", "running"))
	if a.Idle() {
		t.Fatal("idle with work running")
	}

	a.Drain(DrainOwner)
	cp.next(capacityWith(false, "owner"))
	// A start that was already on its way is refused in the way the control plane retries.
	cp.send(startMsg("d2"))
	m := cp.next(status("d2", "failed"))
	if m["code"] != "refused_capacity" {
		t.Fatalf("a start while draining was refused as %v: %v", m["code"], m["reason"])
	}
	if started, _ := f.Snapshot(); len(started) != 1 {
		t.Fatalf("draining started work: %v", started)
	}
	// What was running is left alone.
	wait, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if a.WaitIdle(wait) == nil {
		t.Fatal("drained while work was still running")
	}
	if act := a.Activity(); act.Draining != "owner" || act.Idle || len(act.Work) != 1 || act.Work[0].ID != "d1" {
		t.Fatalf("activity %+v", act)
	}

	cp.send(map[string]any{"type": "stop", "assignment_id": "d1"})
	cp.next(status("d1", "finished"))
	if err := a.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	a.Resume(DrainOwner)
	cp.next(capacityWith(true, ""))
	cp.send(startMsg("d3"))
	cp.next(status("d3", "running"))
}

// installAgent puts a different "agent" at path, as an installer or a system update would.
func installAgent(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func watch(t *testing.T, a *Agent, ctx context.Context, path string, wait time.Duration, fail bool) chan string {
	execd := make(chan string, 4)
	go a.WatchUpgrade(ctx, Upgrade{
		Path: path, Argv: []string{path}, Wait: wait, Every: 10 * time.Millisecond,
		Exec: func(p string, _, _ []string) error {
			execd <- p
			if fail {
				return errors.New("cannot be started")
			}
			select {} // the process would be gone
		},
	})
	time.Sleep(30 * time.Millisecond) // it has noted what is installed now
	return execd
}

func never(t *testing.T, execd chan string, d time.Duration, why string) {
	t.Helper()
	select {
	case <-execd:
		t.Fatal(why)
	case <-time.After(d):
	}
}

func TestANewerAgentTakesOverOnlyOnceThisOneIsIdle(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)
	path := filepath.Join(t.TempDir(), "mcc-agent")
	installAgent(t, path, "one")
	execd := watch(t, a, ctx, path, 0, true)
	never(t, execd, 50*time.Millisecond, "switched with nothing new installed")

	cp.send(startMsg("u1"))
	cp.next(status("u1", "running"))
	installAgent(t, path, "another")
	cp.next(capacityWith(false, "upgrade"))
	never(t, execd, 150*time.Millisecond, "switched while work was running")

	cp.send(map[string]any{"type": "stop", "assignment_id": "u1"})
	cp.next(status("u1", "finished"))
	select {
	case p := <-execd:
		if p != path {
			t.Fatalf("started %s", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not switch once idle")
	}
	// It could not be started: the agent carries on, and does not try the same one in a loop.
	cp.next(capacityWith(true, ""))
	never(t, execd, 100*time.Millisecond, "tried again to start an agent that cannot be started")
	cp.send(startMsg("u2"))
	cp.next(status("u2", "running"))
}

func TestWorkHoldsANewerAgentBackOnlyAsLongAsThePolicyAllows(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)
	path := filepath.Join(t.TempDir(), "mcc-agent")
	installAgent(t, path, "one")
	execd := watch(t, a, ctx, path, 200*time.Millisecond, false)

	cp.send(startMsg("w1"))
	cp.next(status("w1", "running"))
	installAgent(t, path, "another")
	never(t, execd, 100*time.Millisecond, "did not wait at all")
	select {
	case <-execd:
	case <-time.After(3 * time.Second):
		t.Fatal("waited past the limit")
	}
	// What was left was stopped first, as a stop of the service would.
	if f.Running() != 0 {
		t.Fatalf("switched with %d VMs still running", f.Running())
	}
}

func TestTheOwnerCanPutAnotherBuildInTheServicesPlaceAndGoBack(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)
	dir := t.TempDir()
	service, mine := filepath.Join(dir, "mcc-agent"), filepath.Join(dir, "my-build")
	installAgent(t, service, "installed")
	installAgent(t, mine, "mine")
	type started struct {
		path  string
		argv  []string
		local bool
	}
	execd := make(chan started, 4)
	go a.WatchUpgrade(ctx, Upgrade{
		Path: service, Argv: []string{service}, Every: 10 * time.Millisecond,
		Exec: func(p string, argv, env []string) error {
			execd <- started{p, argv, slices.Contains(env, "MCC_LOCAL_BUILD=1")}
			return errors.New("the test goes on in this process")
		},
	})
	time.Sleep(30 * time.Millisecond)

	if err := a.RequestSwitch("my-build", nil); err == nil {
		t.Fatal("took a path that says nothing about where")
	}
	if err := a.RequestSwitch(filepath.Join(dir, "missing"), nil); err == nil {
		t.Fatal("took a program that is not there")
	}

	// It waits for running work, as an upgrade does.
	cp.send(startMsg("s1"))
	cp.next(status("s1", "running"))
	if err := a.RequestSwitch(mine, []string{mine, "run", "-v"}); err != nil {
		t.Fatal(err)
	}
	cp.next(capacityWith(false, "upgrade"))
	select {
	case <-execd:
		t.Fatal("switched while work was running")
	case <-time.After(100 * time.Millisecond):
	}
	cp.send(map[string]any{"type": "stop", "assignment_id": "s1"})
	cp.next(status("s1", "finished"))
	got := <-execd
	if got.path != mine || !slices.Equal(got.argv, []string{mine, "run", "-v"}) || !got.local {
		t.Fatalf("started %+v", got)
	}

	// And back: the installed agent is started as the service starts it, and is not marked.
	cp.next(capacityWith(true, ""))
	if err := a.RequestSwitch("", nil); err != nil {
		t.Fatal(err)
	}
	got = <-execd
	if got.path != service || !slices.Equal(got.argv, []string{service}) || got.local {
		t.Fatalf("went back to %+v", got)
	}
}

func TestAnUpgradeThatIsTakenBackIsNotWaitedFor(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)
	dir := t.TempDir()
	one, two, path := filepath.Join(dir, "one"), filepath.Join(dir, "two"), filepath.Join(dir, "mcc-agent")
	installAgent(t, one, "one")
	installAgent(t, two, "another")
	if err := os.Symlink(one, path); err != nil {
		t.Fatal(err)
	}
	execd := watch(t, a, ctx, path, 0, true)

	cp.send(startMsg("r1"))
	cp.next(status("r1", "running"))
	relink := func(to string) {
		_ = os.Remove(path)
		if err := os.Symlink(to, path); err != nil {
			t.Fatal(err)
		}
	}
	relink(two) // as a system update points its link at a new version
	cp.next(capacityWith(false, "upgrade"))
	relink(one) // and a rollback points it back
	cp.next(capacityWith(true, ""))
	never(t, execd, 100*time.Millisecond, "switched to the agent that was already running")
	if f.Running() != 1 {
		t.Fatal("the work did not survive")
	}
}

// awaited is a start the control plane marks as one that work holding back an upgrade may wait for.
func awaited(m map[string]any) map[string]any {
	m["awaited"] = true
	return m
}

func takesAwaited(takes bool) func(map[string]any) bool {
	return func(m map[string]any) bool {
		got, _ := m["takes_awaited"].(bool)
		return m["type"] == "capacity" && m["accepting"] == false && got == takes
	}
}

func refusedForCapacity(t *testing.T, cp *controlPlane, id, why string) {
	t.Helper()
	if m := cp.next(status(id, "failed")); m["code"] != "refused_capacity" {
		t.Fatalf("%s: refused as %v: %v", why, m["code"], m["reason"])
	}
}

func TestAnUpgradeLetsTheCIItsWorkWaitsForRunAndThenHappens(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, ctx := startOwned(t, f)
	path := filepath.Join(t.TempDir(), "mcc-agent")
	installAgent(t, path, "one")
	execd := watch(t, a, ctx, path, 0, false)

	cp.send(startMsg("holds"))
	cp.next(status("holds", "running"))
	installAgent(t, path, "another")
	if m := cp.next(takesAwaited(true)); m["draining"] != "upgrade" {
		t.Fatalf("capacity %v", m)
	}

	cp.send(startMsg("n1"))
	refusedForCapacity(t, cp, "n1", "a job that is not awaited")
	host := awaited(startMsg("n2"))
	host["isolation"] = "host"
	cp.send(host)
	refusedForCapacity(t, cp, "n2", "work on the host itself")
	missing := awaited(startMsg("n3"))
	missing["image"] = map[string]any{"name": "missing", "source": "ghcr.io/x/missing", "platform": "darwin"}
	cp.send(missing)
	refusedForCapacity(t, cp, "n3", "an image that is not ready")

	cp.send(awaited(startMsg("ci")))
	cp.next(status("ci", "running"))
	cp.send(map[string]any{"type": "stop", "assignment_id": "holds"})
	cp.next(status("holds", "finished"))
	never(t, execd, 150*time.Millisecond, "switched while the awaited job was running")
	cp.send(map[string]any{"type": "stop", "assignment_id": "ci"})
	cp.next(status("ci", "finished"))
	select {
	case <-execd:
	case <-time.After(3 * time.Second):
		t.Fatal("did not switch once idle")
	}
	// It is being replaced: a start that arrives now would be lost with it.
	cp.send(awaited(startMsg("late")))
	refusedForCapacity(t, cp, "late", "a start while switching")
}

func TestOnlyAnUpgradeAloneLetsAwaitedWorkThrough(t *testing.T) {
	for _, reasons := range [][]string{{DrainOwner}, {DrainDisk}, {DrainUpgrade, DrainOwner}, {DrainUpgrade, DrainDisk}} {
		t.Run(strings.Join(reasons, "+"), func(t *testing.T) {
			a, cp, _ := startOwned(t, fake.New())
			for _, r := range reasons {
				a.Drain(r)
			}
			cp.next(takesAwaited(false))
			cp.send(awaited(startMsg("a1")))
			refusedForCapacity(t, cp, "a1", "an awaited job")
		})
	}
	a, _, _ := startOwned(t, fake.New())
	a.Drain(DrainUpgrade)
	if !a.clouds[0].takesAwaited() {
		t.Fatal("an upgrade alone does not let awaited work through")
	}
}

func TestAnUpgradeThatFailsLeavesTheAgentTakingWork(t *testing.T) {
	a, cp, _ := startOwned(t, fake.New())
	a.Drain(DrainUpgrade)
	if !a.leaveIfIdle() || a.clouds[0].takesAwaited() {
		t.Fatal("an idle agent did not settle on leaving")
	}
	a.Resume(DrainUpgrade)
	cp.send(startMsg("after"))
	cp.next(status("after", "running"))
}

func saysDrained(want bool) func(map[string]any) bool {
	return func(m map[string]any) bool {
		got, _ := m["drained"].(bool)
		return m["type"] == "capacity" && m["draining"] == DrainOwner && got == want
	}
}

func TestTheControlPlaneDrainsTheHostAndIsToldWhenNothingIsLeft(t *testing.T) {
	f := fake.New()
	f.Block = true
	a, cp, _ := startOwned(t, f)
	cp.send(startMsg("d1"))
	cp.next(status("d1", "running"))

	cp.send(map[string]any{"type": "drain", "drain": true})
	if m := cp.next(saysDrained(false)); m["accepting"] != false || m["takes_drain"] != true {
		t.Fatalf("capacity %v", m)
	}
	cp.send(startMsg("d2"))
	refusedForCapacity(t, cp, "d2", "a start while drained from afar")
	cp.send(map[string]any{"type": "stop", "assignment_id": "d1"})
	cp.next(status("d1", "finished"))
	cp.next(saysDrained(true))

	cp.send(map[string]any{"type": "drain", "drain": false})
	cp.next(capacityWith(true, ""))
	if a.Draining() != "" {
		t.Fatalf("still draining: %q", a.Draining())
	}
}

// An image whose fetch fails is told of by nothing else.
func TestAHostIsDrainedOnceAnImageItWasFetchingIsNotAnyMore(t *testing.T) {
	a, cp, _ := startOwned(t, fake.New())
	a.mu.Lock()
	a.preparing["ghcr.io/x/slow"] = "slow"
	a.mu.Unlock()
	a.Drain(DrainOwner)
	cp.next(saysDrained(false))
	a.mu.Lock()
	delete(a.preparing, "ghcr.io/x/slow")
	a.mu.Unlock()
	cp.next(saysDrained(true))
}

func TestOnlyTheFirstCloudMayDrainTheMachine(t *testing.T) {
	machine := config.DefaultPolicy()
	a, cps := startClouds(t, machine, fake.New(),
		Cloud{Name: "default", Policy: machine},
		Cloud{Name: "acme", Policy: forCloud(t, machine, config.CloudPolicy{})})
	mine, acme := cps[0], cps[1]
	<-mine.hellos
	<-acme.hellos
	if m := acme.next(isType("capacity")); m["takes_drain"] == true {
		t.Fatalf("another cloud was told it may drain the machine: %v", m)
	}
	acme.send(map[string]any{"type": "drain", "drain": true})
	acme.send(startMsg("a1")) // handled after it
	acme.next(status("a1", "running"))
	if a.Draining() != "" {
		t.Fatal("another cloud drained the machine")
	}
	// The first may, and every cloud is told.
	mine.send(map[string]any{"type": "drain", "drain": true})
	mine.next(capacityWith(false, "owner"))
	acme.next(capacityWith(false, "owner"))
	acme.send(map[string]any{"type": "drain", "drain": false})
	time.Sleep(100 * time.Millisecond)
	if a.Draining() != DrainOwner {
		t.Fatal("another cloud took back the drain")
	}
}

func TestAnUpgradeKeepsTheHostDrained(t *testing.T) {
	for _, drained := range []bool{true, false} {
		a, _, ctx := startOwned(t, fake.New())
		if drained {
			a.Drain(DrainOwner)
		}
		path := filepath.Join(t.TempDir(), "mcc-agent")
		installAgent(t, path, "one")
		given := make(chan []string, 1)
		go a.WatchUpgrade(ctx, Upgrade{
			Path: path, Argv: []string{path}, Every: 10 * time.Millisecond,
			Exec: func(_ string, _, env []string) error {
				given <- env
				select {}
			},
		})
		time.Sleep(30 * time.Millisecond)
		installAgent(t, path, "another")
		env := <-given
		if got := slices.Contains(env, drainedEnv+"=1"); got != drained {
			t.Fatalf("drained %v, and the next agent is told %v", drained, got)
		}
	}
	t.Setenv(drainedEnv, "1")
	next := New(Options{Policy: config.DefaultPolicy(), Executor: fake.New(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if next.Draining() != DrainOwner {
		t.Fatalf("the next agent drains for %q", next.Draining())
	}
	// Once it is resumed, the one after it is not told to drain.
	next.Resume(DrainOwner)
	if env := next.keepDrained(os.Environ()); slices.Contains(env, drainedEnv+"=1") {
		t.Fatal("a resumed agent hands on that it is drained")
	}
}
