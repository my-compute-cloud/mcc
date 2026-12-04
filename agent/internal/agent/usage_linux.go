package agent

import (
	"os"
	"strconv"
	"strings"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

func loadAverage() (float64, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	first, _, _ := strings.Cut(string(b), " ")
	load, err := strconv.ParseFloat(first, 64)
	return load, err == nil
}

// memory reads the machine's memory and how much of it new work could have, in bytes, its
// swap, and how long work has waited for memory.
func memory() (m memoryReading) {
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		m = parseMeminfo(b)
	}
	if b, err := os.ReadFile("/proc/pressure/memory"); err == nil {
		m.stallMs, _ = parsePressure(b)
	}
	return m
}

func cpuTimes() []protocol.CpuTime {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil
	}
	return parseStat(b)
}
