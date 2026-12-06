package procstat

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Process reads one process from /proc. ok is false if it has gone.
func Process(pid int) (Usage, bool) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return Usage{}, false
	}
	s, ok := parseStat(b)
	if !ok {
		return Usage{}, false
	}
	return s.usage, true
}

// Group reads every process of a process group together.
func Group(pgid int) (Usage, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return Usage{}, false
	}
	var u Usage
	found := false
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		if s, ok := parseStat(b); ok && s.pgrp == pgid {
			u.add(s.usage)
			found = true
		}
	}
	return u, found
}

// WithOpenFile is only of use on macOS, where a VM runs in a process of its own.
func WithOpenFile(comm, suffix string) (int, bool) { return 0, false }

type stat struct {
	pgrp  int
	usage Usage
}

// Clock ticks and pages, as every Linux the agent runs on has them.
const (
	ticksPerSecond = 100
)

var pageSize = uint64(os.Getpagesize())

// parseStat reads /proc/<pid>/stat: pgrp is its 5th field, utime, stime, cutime and cstime its
// 14th to 17th, rss its 24th. The command name, its 2nd, is in parentheses and may hold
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
	var v [6]uint64
	for k, n := range []int{5, 14, 15, 16, 17, 24} {
		x, ok := field(n)
		if !ok {
			return stat{}, false
		}
		v[k] = x
	}
	ticks := v[1] + v[2] + v[3] + v[4]
	return stat{
		pgrp:  int(v[0]),
		usage: Usage{CPU: time.Duration(ticks) * time.Second / ticksPerSecond, Memory: v[5] * pageSize},
	}, true
}
