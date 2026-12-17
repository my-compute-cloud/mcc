package agent

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// A host whose disk is nearly full takes no new work. A VM's disk grows on the host as its
// guest writes, so a VM started on a full volume soon finds its writes failing: Linux then
// remounts the guest's filesystem read-only and the job hangs on its next write. The agent
// drains while any volume it keeps VMs, slots or caches on has less free than the policy's
// min_free_disk, and takes work again by itself once every one has resume_free_disk.
const diskCheckEvery = 30 * time.Second

// diskVolumes are the directories whose volumes the agent writes VMs, slots and caches to.
func (a *Agent) diskVolumes() []usageVolume {
	return []usageVolume{{"data", a.o.DataDir}, {"cache", a.o.CacheDir}, {"slots", a.o.SlotDir}}
}

// diskReading is how much of one volume is free.
type diskReading struct {
	dir         string
	free, total uint64
}

// readDisks reads each volume once; a directory that cannot be read is left out.
func readDisks(volumes []usageVolume) []diskReading {
	var out []diskReading
	seen := map[unix.Fsid]bool{}
	for _, v := range volumes {
		if v.dir == "" {
			continue
		}
		var fs unix.Statfs_t
		if err := unix.Statfs(v.dir, &fs); err != nil || seen[fs.Fsid] {
			continue
		}
		seen[fs.Fsid] = true
		block := uint64(fs.Bsize)
		// Bavail, not Bfree: what this account may use, without root's reserve.
		out = append(out, diskReading{dir: v.dir, free: uint64(fs.Bavail) * block, total: uint64(fs.Blocks) * block})
	}
	return out
}

// checkDisk drains the agent when any volume has less free than the policy's low mark, and
// resumes it once every volume has the high one. In between, it leaves the agent as it is, so
// that a volume close to the mark does not have it drain and resume over and over.
func (a *Agent) checkDisk(readings []diskReading) {
	lowAt, highAt := a.policy().FreeDisk()
	a.mu.Lock()
	draining := a.draining[DrainDisk]
	a.mu.Unlock()
	short, roomy := "", true
	var free, needs uint64
	for _, r := range readings {
		low, high := lowAt.Of(r.total), max(highAt.Of(r.total), lowAt.Of(r.total))
		if r.free < low && short == "" {
			short, free, needs = r.dir, r.free, high
		}
		if r.free < high {
			roomy = false
		}
	}
	switch {
	case short != "" && !draining:
		a.log.Warn("the disk is nearly full: taking no new work until there is room", "dir", short, "free", gb(free), "needs", gb(needs))
		a.Drain(DrainDisk)
	case roomy && draining && len(readings) > 0:
		a.log.Info("the disk has room again")
		a.Resume(DrainDisk)
	}
}

// diskLoop checks the agent's volumes every diskCheckEvery until ctx ends.
func (a *Agent) diskLoop(ctx context.Context) {
	every := a.o.DiskCheckEvery
	if every == 0 {
		every = diskCheckEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		a.checkDisk(readDisks(a.diskVolumes()))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func gb(b uint64) string { return fmt.Sprintf("%.1f GB", float64(b)/1e9) }
