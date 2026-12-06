package procstat

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestAProcessSaysWhatItUses(t *testing.T) {
	burn(100 * time.Millisecond)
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

func TestAGroupIsItsProcessesTogether(t *testing.T) {
	// A group of three: a shell and two children that use the CPU.
	cmd := exec.Command("sh", "-c", `
		end=$(( $(date +%s) + 3 ))
		spin() { while [ "$(date +%s)" -lt "$end" ]; do :; done; }
		spin & spin & wait`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	time.Sleep(1500 * time.Millisecond)
	g, ok := Group(cmd.Process.Pid)
	if !ok {
		t.Fatal("the group could not be read")
	}
	leader, _ := Process(cmd.Process.Pid)
	if g.CPU < 500*time.Millisecond || g.CPU <= leader.CPU {
		t.Errorf("group cpu = %v, leader's = %v", g.CPU, leader.CPU)
	}
	if g.Memory <= leader.Memory {
		t.Errorf("group memory = %d, leader's = %d", g.Memory, leader.Memory)
	}
	if _, ok := Group(1 << 30); ok {
		t.Error("a group that does not exist was read")
	}
}

func burn(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
	}
}
