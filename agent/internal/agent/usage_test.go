package agent

import (
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func TestAMachineSaysHowBusyAndHowFullItIs(t *testing.T) {
	dir := t.TempDir()
	u := nodeUsage(usageVolume{"data", dir}, usageVolume{"cache", dir})
	if u.Cpus < 1 {
		t.Errorf("cpus = %d", u.Cpus)
	}
	if u.MemoryTotalBytes <= 0 || u.MemoryAvailableBytes <= 0 || u.MemoryAvailableBytes > u.MemoryTotalBytes {
		t.Errorf("memory: %d available of %d", u.MemoryAvailableBytes, u.MemoryTotalBytes)
	}
	if u.SwapUsedBytes > u.SwapTotalBytes {
		t.Errorf("swap: %d used of %d", u.SwapUsedBytes, u.SwapTotalBytes)
	}
	// Two directories on one volume are that volume once, used for both.
	if len(u.Volumes) != 1 {
		t.Fatalf("volumes = %+v", u.Volumes)
	}
	v := u.Volumes[0]
	if len(v.Uses) != 2 || v.Uses[0] != "data" || v.Uses[1] != "cache" {
		t.Errorf("uses = %v", v.Uses)
	}
	if v.TotalBytes <= 0 || v.FreeBytes <= 0 || v.FreeBytes > v.TotalBytes {
		t.Errorf("disk: %d free of %d", v.FreeBytes, v.TotalBytes)
	}
	if _, ok := loadAverage(); !ok {
		t.Error("the load average could not be read")
	}
}

func TestCPUTimeOnlyGrows(t *testing.T) {
	total := func(cpu []protocol.CpuTime) (ms int) {
		for _, c := range cpu {
			ms += c.Milliseconds
		}
		return ms
	}
	first := cpuTimes()
	if len(first) < 4 {
		t.Fatalf("cpu = %+v", first)
	}
	// Some work, until some time passes on a CPU. Linux counts it in ticks, and a virtual
	// machine's counters can stand still for longer than one would think, so this keeps busy
	// until they move, for a while.
	second := cpuTimes()
	for deadline := time.Now().Add(5 * time.Second); total(second) <= total(first) && time.Now().Before(deadline); {
		for busy := time.Now().Add(20 * time.Millisecond); time.Now().Before(busy); {
		}
		second = cpuTimes()
	}
	if after, before := total(second), total(first); after <= before {
		t.Fatalf("no CPU time passed: %d then %d", before, after)
	}
	for i := range first {
		if first[i].Mode != second[i].Mode || second[i].Milliseconds < first[i].Milliseconds {
			t.Errorf("%+v then %+v", first[i], second[i])
		}
	}
}

func TestWithNoDirectoryNothingIsSaidOfTheDisk(t *testing.T) {
	if u := nodeUsage(usageVolume{"data", ""}); len(u.Volumes) != 0 {
		t.Errorf("volumes = %+v", u.Volumes)
	}
}
