package agent

import (
	"runtime"
	"time"

	"golang.org/x/sys/unix"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// usageEvery is how often a heartbeat carries a reading of the machine. The control plane
// writes each one down, so it is far less often than the heartbeat itself.
const usageEvery = 5 * time.Minute

// nodeUsage reads how busy and how full the machine is. dir is a directory on the volume the
// agent keeps its VMs, images and caches on. A figure that cannot be read is left out.
func nodeUsage(dir string) protocol.NodeUsage {
	u := protocol.NodeUsage{Cpus: runtime.NumCPU()}
	if load, ok := loadAverage(); ok {
		u.Load1Milli = int(load * 1000)
	}
	total, available := memory()
	u.MemoryTotalBytes, u.MemoryAvailableBytes = int(total), int(available)
	if dir != "" {
		var fs unix.Statfs_t
		if err := unix.Statfs(dir, &fs); err == nil {
			block := uint64(fs.Bsize)
			u.DiskTotalBytes = int(uint64(fs.Blocks) * block)
			// Bavail, not Bfree: what this account may use, without root's reserve.
			u.DiskFreeBytes = int(uint64(fs.Bavail) * block)
		}
	}
	return u
}
