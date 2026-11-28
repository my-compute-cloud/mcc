package agent

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

func loadAverage() (float64, bool) {
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(b) < 24 {
		return 0, false
	}
	scale := binary.LittleEndian.Uint64(b[16:24])
	if scale == 0 {
		return 0, false
	}
	return float64(binary.LittleEndian.Uint32(b[0:4])) / float64(scale), true
}

// memory reads the machine's memory and how much of it new work could have, in bytes: pages
// that are free, or hold only what can be read again or thrown away.
func memory() (total, available uint64) {
	total, _ = unix.SysctlUint64("hw.memsize")
	var pages uint64
	for _, name := range []string{"vm.page_free_count", "vm.page_speculative_count", "vm.page_purgeable_count"} {
		// A count is 4 bytes on some systems and 8 on others.
		b, err := unix.SysctlRaw(name)
		switch {
		case err == nil && len(b) == 4:
			pages += uint64(binary.LittleEndian.Uint32(b))
		case err == nil && len(b) == 8:
			pages += binary.LittleEndian.Uint64(b)
		default:
			return total, 0
		}
	}
	return total, pages * uint64(unix.Getpagesize())
}
