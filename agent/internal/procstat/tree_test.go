package procstat

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sim is a process table and what each process in it has used, for a tree to be brought up to
// date with.
type sim struct {
	entries []entry
	uses    map[int]own
}

func (s sim) update(r *Tree) {
	r.update(newTable(s.entries), func(pid int) (own, bool) {
		o, ok := s.uses[pid]
		return o, ok
	})
}

func proc(pid, ppid, pgid int, started uint64) entry {
	return entry{id: id{pid, started}, ppid: ppid, pgid: pgid}
}

func used(self, children, memory int) own {
	return own{time.Duration(self) * time.Second, time.Duration(children) * time.Second, uint64(memory)}
}

// check compares what the tree says it used, CPU in seconds.
func check(t *testing.T, r *Tree, when string, cpu, memory, peak int) {
	t.Helper()
	u, p, ok := r.Usage()
	if !ok || u.CPU != time.Duration(cpu)*time.Second || u.Memory != uint64(memory) || p != uint64(peak) {
		t.Errorf("%s: cpu %v, memory %d, peak %d, ok %v; want %ds, %d, %d", when, u.CPU, u.Memory, p, ok, cpu, memory, peak)
	}
}

func TestATreeHoldsWhatLeftItsGroupAndItsParent(t *testing.T) {
	r := NewTree(100)
	// The first process, a shell in a session of its own, and a build under that.
	sim{[]entry{proc(1, 0, 1, 1), proc(100, 1, 100, 50), proc(200, 100, 200, 60), proc(201, 200, 200, 61), proc(300, 1, 300, 55)},
		map[int]own{1: used(500, 0, 500), 100: used(1, 0, 10), 200: used(1, 0, 10), 201: used(20, 0, 100), 300: used(90, 0, 900)}}.update(r)
	check(t, r, "at first", 22, 120, 120)

	// The shell has gone. Its build goes on under process 1, and has started another process,
	// and so has the shell before it went, which only its group tells.
	sim{[]entry{proc(1, 0, 1, 1), proc(100, 1, 100, 50), proc(201, 1, 200, 61), proc(202, 201, 202, 70), proc(203, 1, 200, 71), proc(300, 1, 300, 55)},
		map[int]own{1: used(500, 0, 500), 100: used(1, 1, 10), 201: used(30, 0, 50), 202: used(5, 0, 5), 203: used(2, 0, 5), 300: used(95, 0, 900)}}.update(r)
	check(t, r, "after the shell", 39, 70, 120)

	// The first process has gone too, and what it left goes on.
	sim{[]entry{proc(1, 0, 1, 1), proc(201, 1, 200, 61)}, map[int]own{201: used(40, 0, 50)}}.update(r)
	check(t, r, "after the first", 49, 50, 120)
}

func TestCPUOfWhatExitedIsCountedOnce(t *testing.T) {
	r := NewTree(100)
	sim{[]entry{proc(100, 1, 100, 50), proc(101, 100, 100, 51), proc(102, 101, 100, 52)},
		map[int]own{100: used(1, 0, 1), 101: used(2, 0, 1), 102: used(10, 0, 1)}}.update(r)
	check(t, r, "running", 13, 3, 3)
	// 102 used 3 more, was waited for by 101, and that by 100. A process nobody saw used 4.
	sim{[]entry{proc(100, 1, 100, 50)}, map[int]own{100: used(1, 2+13+4, 1)}}.update(r)
	check(t, r, "both waited for", 20, 1, 3)
	// The kernel's last word on the first process adds what was not seen, and only that.
	r.End(25 * time.Second)
	check(t, r, "at the end", 25, 0, 3)
}

func TestTheEndCountsWhatWasWaitedForAfterTheFirstProcessWasLastRead(t *testing.T) {
	r := NewTree(100)
	// 300 is a daemon, waited for by nobody here.
	sim{[]entry{proc(100, 1, 100, 50), proc(101, 100, 100, 51), proc(300, 1, 100, 52)},
		map[int]own{100: used(1, 0, 1), 101: used(10, 0, 1), 300: used(100, 0, 1)}}.update(r)
	sim{}.update(r)
	check(t, r, "all gone", 111, 0, 3)
	// 1 of its own and 12 of 101, of which 10 are counted.
	r.End(13 * time.Second)
	check(t, r, "at the end", 113, 0, 3)
}

func TestAProcessIDUsedAgainIsNotInTheTree(t *testing.T) {
	r := NewTree(100)
	sim{[]entry{proc(100, 1, 100, 50), proc(200, 100, 200, 60)}, map[int]own{100: used(1, 0, 1), 200: used(5, 0, 1)}}.update(r)
	sim{[]entry{proc(100, 1, 100, 50)}, map[int]own{100: used(1, 5, 1)}}.update(r)
	check(t, r, "before", 6, 1, 2)
	// Someone else's process, and its child.
	sim{[]entry{proc(100, 1, 100, 50), proc(200, 1, 200, 90), proc(201, 200, 200, 91)},
		map[int]own{100: used(1, 5, 1), 200: used(1000, 0, 1000), 201: used(1000, 0, 1000)}}.update(r)
	check(t, r, "after", 6, 1, 2)
	// And the first process's id, once that has gone.
	sim{[]entry{proc(100, 1, 100, 99)}, map[int]own{100: used(1000, 0, 1000)}}.update(r)
	check(t, r, "the first's", 6, 0, 2)
}

func TestTheCountNeverFalls(t *testing.T) {
	r := NewTree(100)
	last := time.Duration(0)
	for i, s := range []sim{
		{[]entry{proc(100, 1, 100, 50), proc(101, 100, 100, 51)}, map[int]own{100: used(5, 0, 1), 101: used(50, 0, 1)}},
		// A child that ended and is not waited for cannot be read; then its parent does not count
		// it, as one that ignores the signal does not.
		{[]entry{proc(100, 1, 100, 50), proc(101, 100, 100, 51)}, map[int]own{100: used(6, 0, 1)}},
		{[]entry{proc(100, 1, 100, 50)}, map[int]own{100: used(7, 0, 1)}},
		{[]entry{proc(100, 1, 100, 50)}, map[int]own{100: used(3, 0, 1)}},
		{},
	} {
		s.update(r)
		u, _, _ := r.Usage()
		if u.CPU < last {
			t.Errorf("look %d: %v after %v", i, u.CPU, last)
		}
		last = u.CPU
	}
	r.End(time.Second)
	if u, _, _ := r.Usage(); u.CPU != last || last != 57*time.Second {
		t.Errorf("%v after %v, want 57s", u.CPU, last)
	}
}

func TestATreeNotOursToReadSaysSo(t *testing.T) {
	r := NewTree(100)
	sim{[]entry{proc(100, 1, 100, 50)}, nil}.update(r)
	if _, _, ok := r.Usage(); ok {
		t.Error("it was read")
	}
}

// A real one: a process in a session of its own whose parent exits.
func TestARealTreeKeepsAnOrphanInItsOwnSession(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("no perl to start a session with")
	}
	// The child makes its session, says so once it has a grandchild, and exits when told; the
	// grandchild uses the CPU for a second and stays.
	cmd := exec.Command(perl, "-e", `
		use POSIX; $| = 1; pipe(R, W);
		if (!fork) { setsid(); if (!fork) { $e = times + 0; 1 while ((times)[0] < 1); print "spun\n"; sleep 60; exit }
			print "up\n"; <STDIN>; exit }
		wait; print "orphaned\n"; sleep 60`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := NewTree(cmd.Process.Pid)
	look := func() (Usage, int) {
		tab, ok := ReadTable()
		if !ok {
			t.Fatal("the process table could not be read")
		}
		r.Update(tab)
		u, _, _ := r.Usage()
		return u, len(r.known)
	}
	defer func() {
		for k := range r.known {
			_ = syscall.Kill(k.pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}()
	said := ""
	await := func(word string) {
		b := make([]byte, 100)
		for !strings.Contains(said, word) {
			n, err := out.Read(b)
			if err != nil {
				t.Fatalf("waiting for %q: %v after %q", word, err, said)
			}
			said += string(b[:n])
		}
	}
	await("up")
	if _, n := look(); n != 3 {
		t.Fatalf("%d processes, want 3", n)
	}
	_ = in.Close()
	await("orphaned")
	await("spun")
	u, n := look()
	if n != 2 {
		t.Errorf("%d processes after the parent went, want 2", n)
	}
	if u.CPU < 900*time.Millisecond || u.CPU > 20*time.Second {
		t.Errorf("cpu = %v, want about a second", u.CPU)
	}
}
