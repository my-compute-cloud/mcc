package agent

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

func TestReadDisksReadsEachVolumeOnce(t *testing.T) {
	dir := t.TempDir()
	got := readDisks([]usageVolume{{"data", dir}, {"cache", ""}, {"slots", dir}, {"x", dir + "/missing"}})
	if len(got) != 1 || got[0].dir != dir || got[0].free == 0 || got[0].total < got[0].free {
		t.Fatalf("%+v", got)
	}
}

// A host whose disk is nearly full takes no new work, says why, and takes work again by itself
// once it has room; in between the two marks it stays as it is. By default the marks are a
// share of each volume.
func TestANearlyFullDiskDrainsTheHostUntilThereIsRoom(t *testing.T) {
	a, cp, _ := startOwned(t, fake.New())
	const gb, tb = 1e9, 1e12
	volume := func(free uint64) []diskReading {
		// Another volume, small and roomy, does not hide a full one.
		return []diskReading{{dir: "/cache", free: 50 * gb, total: 100 * gb}, {dir: "/data", free: free, total: 2 * tb}}
	}

	a.checkDisk(volume(90 * gb)) // under 5% of 2 TB
	cp.next(capacityWith(false, DrainDisk))
	if a.Draining() != DrainDisk {
		t.Fatalf("draining %q", a.Draining())
	}
	// Above the low mark but below the high one (7.5%): still draining.
	a.checkDisk(volume(120 * gb))
	if a.Draining() != DrainDisk {
		t.Fatalf("resumed below the high mark: %q", a.Draining())
	}
	// The owner's resume is the owner's: it does not undo a full disk.
	a.Resume(DrainOwner)
	if a.Draining() != DrainDisk {
		t.Fatalf("an owner's resume took back the disk's drain: %q", a.Draining())
	}
	a.checkDisk(volume(160 * gb))
	cp.next(capacityWith(true, ""))
	if a.Draining() != "" {
		t.Fatalf("still draining: %q", a.Draining())
	}
}

// The owner's policy sets the marks, as a size or a share.
func TestThePolicySetsWhenAFullDiskDrainsTheHost(t *testing.T) {
	policy := config.DefaultPolicy()
	policy.MinFreeDisk, policy.ResumeFreeDisk = "10GB", "20GB"
	_, _, _, a := startTheAgent(t, policy, fake.New(), func(*Options) {})
	const gb, tb = 1e9, 1e12
	a.checkDisk([]diskReading{{dir: "/data", free: 15 * gb, total: 2 * tb}})
	if a.Draining() != "" {
		t.Fatalf("drained above min_free_disk: %q", a.Draining())
	}
	a.checkDisk([]diskReading{{dir: "/data", free: 9 * gb, total: 2 * tb}})
	if a.Draining() != DrainDisk {
		t.Fatalf("not drained below min_free_disk: %q", a.Draining())
	}
	a.checkDisk([]diskReading{{dir: "/data", free: 20 * gb, total: 2 * tb}})
	if a.Draining() != "" {
		t.Fatalf("not resumed at resume_free_disk: %q", a.Draining())
	}
}

// A job whose VM's filesystem has gone read-only fails, saying so, instead of hanging until
// GitHub gives up on it.
func TestAJobWhoseGuestDiskIsReadOnlyFails(t *testing.T) {
	f := fake.New()
	f.Block = true
	var readOnly atomic.Bool
	var probes atomic.Int32
	f.Answer = func(_ executor.Handle, script string) (string, int, bool) {
		if script != guestDiskProbe {
			return "", 0, false
		}
		probes.Add(1)
		if readOnly.Load() {
			return "mcc-exec: line 1: /tmp/mcc-exec/1-1: Read-only file system\n", 1, true
		}
		return "", 0, true
	}
	cp, _, _ := startAgentOpts(t, config.DefaultPolicy(), f, func(o *Options) { o.GuestDiskCheckEvery = 10 * time.Millisecond })
	<-cp.hellos

	cp.send(startMsg("g1"))
	cp.next(status("g1", "running"))
	// A guest that can write goes on running.
	for probes.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	if f.Running() != 1 {
		t.Fatal("a guest that can write was stopped")
	}
	readOnly.Store(true)
	m := cp.next(status("g1", "failed"))
	if !strings.Contains(m["reason"].(string), "read-only") || f.Running() != 0 {
		t.Fatalf("status %v, running %d", m, f.Running())
	}
}
