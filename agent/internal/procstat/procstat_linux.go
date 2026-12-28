package procstat

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func readStat(pid string) (stat, bool) {
	b, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
	if err != nil {
		return stat{}, false
	}
	return parseStat(b)
}

func readOwn(pid int) (own, bool) {
	s, ok := readStat(strconv.Itoa(pid))
	return s.own, ok
}

// readEntries reads the process table.
func readEntries() ([]entry, bool) {
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	var out []entry
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		if s, ok := readStat(d.Name()); ok {
			out = append(out, entry{id: id{pid: pid, started: s.started}, ppid: s.ppid, pgid: s.pgrp})
		}
	}
	return out, true
}

// WithOpenFile is only of use on macOS, where a VM runs in a process of its own.
func WithOpenFile(comm, suffix string) (int, bool) { return 0, false }

type stat struct {
	ppid, pgrp int
	// started is when it began, in clock ticks since the machine did.
	started uint64
	own     own
}

// Clock ticks and pages, as every Linux the agent runs on has them.
const (
	ticksPerSecond = 100
)

var pageSize = uint64(os.Getpagesize())

// parseStat reads /proc/<pid>/stat: ppid and pgrp are its 4th and 5th fields, utime, stime,
// cutime and cstime its 14th to 17th, starttime its 22nd, rss its 24th. The command name, its 2nd, is in parentheses and may hold
// spaces, so fields are counted from the last ")".
func parseStat(b []byte) (stat, bool) {
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return stat{}, false
	}
	f := strings.Fields(s[i+1:]) // f[0] is the 3rd field
	field := func(n int) (uint64, bool) {
		if n-3 >= len(f) {
			return 0, false
		}
		v, err := strconv.ParseInt(f[n-3], 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		return uint64(v), true
	}
	var v [8]uint64
	for k, n := range []int{4, 5, 14, 15, 16, 17, 22, 24} {
		x, ok := field(n)
		if !ok {
			return stat{}, false
		}
		v[k] = x
	}
	ticks := func(n uint64) time.Duration { return time.Duration(n) * time.Second / ticksPerSecond }
	return stat{
		ppid: int(v[0]), pgrp: int(v[1]), started: v[6],
		own: own{self: ticks(v[2] + v[3]), children: ticks(v[4] + v[5]), memory: v[7] * pageSize},
	}, true
}
