package procstat

import (
	"os"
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

func burn(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
	}
}
