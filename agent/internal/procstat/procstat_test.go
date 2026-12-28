package procstat

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func TestAProcessSaysWhatItUses(t *testing.T) {
	burnCPU(t, 100*time.Millisecond)
	u, ok := Process(os.Getpid())
	if !ok {
		t.Fatal("this process could not be read")
	}
	if u.CPU < 50*time.Millisecond || u.CPU > time.Hour {
		t.Errorf("cpu = %v", u.CPU)
	}
	if u.Memory < 1<<20 || u.Memory > 1<<40 {
		t.Errorf("memory = %d", u.Memory)
	}
}

// burnCPU works until this process has used d of CPU itself: on a busy machine that takes longer
// than d by the clock.
func burnCPU(t *testing.T, d time.Duration) {
	t.Helper()
	used := func() time.Duration {
		var r syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
			t.Fatal(err)
		}
		return time.Duration(r.Utime.Nano() + r.Stime.Nano())
	}
	for deadline := time.Now().Add(30 * time.Second); used() < d; {
		if time.Now().After(deadline) {
			t.Fatalf("this process was not given %v of CPU in 30 s", d)
		}
		burn(time.Millisecond)
	}
}

func burn(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
	}
}
