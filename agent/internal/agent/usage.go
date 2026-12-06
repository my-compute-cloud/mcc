package agent

import (
	"runtime"
	"time"

	"golang.org/x/sys/unix"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// usageEvery is how often a heartbeat carries a reading of the machine. Its counters are read
// as rates over a few readings, so a minute keeps those rates close to now. The control plane
// keeps the latest on the connection and writes one down only every few minutes.
const usageEvery = time.Minute

// usageVolume is a directory the agent keeps something on, and what that is.
type usageVolume struct{ use, dir string }

// nodeUsage reads how busy and how full the machine is. Each volume is a directory on a
// volume the agent keeps things on; directories on the same volume are reported as one. A
// figure that cannot be read is left out.
func nodeUsage(volumes ...usageVolume) protocol.NodeUsage {
	u := protocol.NodeUsage{Cpus: runtime.NumCPU()}
	if load, ok := loadAverage(); ok {
		u.Load1Milli = int(load * 1000)
	}
	u.Cpu = cpuTimes()
	m := memory()
	u.MemoryTotalBytes, u.MemoryAvailableBytes = int(m.total), int(m.available)
	u.SwapTotalBytes, u.SwapUsedBytes = int(m.swapTotal), int(m.swapUsed)
	u.MemoryPressure, u.MemoryStallMilliseconds = m.pressure, int(m.stallMs)
	u.Volumes = volumeUsage(volumes)
	u.Gpus = gpus()
	return u
}

// memoryReading is what memory() could read; a zero is a figure it could not.
type memoryReading struct {
	total, available    uint64
	swapTotal, swapUsed uint64
	// pressure is the system's own word for it (macOS); stallMs counts time work waited for
	// memory (Linux).
	pressure string
	stallMs  uint64
}

func volumeUsage(volumes []usageVolume) []protocol.VolumeUsage {
	var out []protocol.VolumeUsage
	seen := map[unix.Fsid]int{}
	for _, v := range volumes {
		if v.dir == "" {
			continue
		}
		var fs unix.Statfs_t
		if err := unix.Statfs(v.dir, &fs); err != nil {
			continue
		}
		if i, ok := seen[fs.Fsid]; ok {
			if !contains(out[i].Uses, v.use) {
				out[i].Uses = append(out[i].Uses, v.use)
			}
			continue
		}
		block := uint64(fs.Bsize)
		seen[fs.Fsid] = len(out)
		out = append(out, protocol.VolumeUsage{
			Uses:       []string{v.use},
			TotalBytes: int(uint64(fs.Blocks) * block),
			// Bavail, not Bfree: what this account may use, without root's reserve.
			FreeBytes: int(uint64(fs.Bavail) * block),
		})
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
