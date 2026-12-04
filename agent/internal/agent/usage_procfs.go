package agent

// What Linux says of the machine in /proc, read apart from where it is read from so that it is
// tested on any system.

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func parseMeminfo(b []byte) (m memoryReading) {
	var swapFree uint64
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			m.total = kb * 1024
		case "MemAvailable:":
			m.available = kb * 1024
		case "SwapTotal:":
			m.swapTotal = kb * 1024
		case "SwapFree:":
			swapFree = kb * 1024
		}
	}
	if m.swapTotal >= swapFree {
		m.swapUsed = m.swapTotal - swapFree
	}
	return m
}

// parsePressure reads the "some" line of /proc/pressure/memory: total= is the microseconds in
// which at least one task waited for memory.
func parsePressure(b []byte) (ms uint64, ok bool) {
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, found := strings.CutPrefix(kv, "total="); found {
				us, err := strconv.ParseUint(v, 10, 64)
				return us / 1000, err == nil
			}
		}
	}
	return 0, false
}

// parseStat reads the "cpu" line of /proc/stat, in USER_HZ: 100 a second on every Linux the
// agent runs on. guest and guest_nice are left out, since user and nice already count them.
func parseStat(b []byte) []protocol.CpuTime {
	const ticksPerSecond = 100
	line, _, _ := strings.Cut(string(b), "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return nil
	}
	modes := []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"}
	var out []protocol.CpuTime
	for i, mode := range modes {
		if i+1 >= len(f) {
			break
		}
		ticks, err := strconv.ParseUint(f[i+1], 10, 64)
		if err != nil {
			return nil
		}
		out = append(out, protocol.CpuTime{Mode: mode, Milliseconds: int(ticks * 1000 / ticksPerSecond)})
	}
	return out
}
