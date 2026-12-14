package config

import (
	"fmt"
	"strconv"
	"strings"
)

// DiskSpace is an amount of a volume's space: a share of the volume, or a size. Exactly one of
// the two is set.
type DiskSpace struct {
	// Percent is a share of the volume's size, from 0 to 100.
	Percent float64
	Bytes   uint64
}

// The default free space below which a host takes no new work, and how much more it must have
// to take work again.
var (
	defaultMinFreeDisk = DiskSpace{Percent: 5}
	resumeOverMin      = 1.5
)

var diskUnits = []struct {
	suffix string
	bytes  float64
}{{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}}

// ParseDiskSpace reads "5%", "50GB", "1.5TB" or "500MB". Units are decimal, as macOS shows
// sizes.
func ParseDiskSpace(s string) (DiskSpace, error) {
	t := strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(t, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil || v < 0 || v >= 100 {
			return DiskSpace{}, fmt.Errorf("%q is not a percentage from 0 to 100", s)
		}
		return DiskSpace{Percent: v}, nil
	}
	upper := strings.ToUpper(t)
	for _, u := range diskUnits {
		if n, ok := strings.CutSuffix(upper, u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil || v < 0 {
				return DiskSpace{}, fmt.Errorf("%q is not a size", s)
			}
			return DiskSpace{Bytes: uint64(v * u.bytes)}, nil
		}
	}
	return DiskSpace{}, fmt.Errorf("%q is neither a percentage, such as \"5%%\", nor a size, such as \"50GB\"", s)
}

// Of is the space in bytes on a volume of total bytes.
func (d DiskSpace) Of(total uint64) uint64 {
	if d.Bytes > 0 || d.Percent == 0 {
		return d.Bytes
	}
	return uint64(float64(total) * d.Percent / 100)
}

func (d DiskSpace) scaled(by float64) DiskSpace {
	return DiskSpace{Percent: min(d.Percent*by, 99), Bytes: uint64(float64(d.Bytes) * by)}
}

// FreeDisk is the free space below which the host takes no new work (low), and at which it
// takes work again (high). Validate has read both already; what it refused is the default.
func (p Policy) FreeDisk() (low, high DiskSpace) {
	low = defaultMinFreeDisk
	if d, err := ParseDiskSpace(p.MinFreeDisk); p.MinFreeDisk != "" && err == nil {
		low = d
	}
	high = low.scaled(resumeOverMin)
	if d, err := ParseDiskSpace(p.ResumeFreeDisk); p.ResumeFreeDisk != "" && err == nil {
		high = d
	}
	return low, high
}
