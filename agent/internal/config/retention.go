package config

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"time"
)

// Retention is how long the agent keeps what work leaves on the host once nothing uses it:
// what builds left in job caches, slots of VMs that are gone, and VMs. Each zero value means
// its default, and a negative one keeps that kind of thing for good. It is the machine's, not
// a cloud's: the disk is the machine's.
type Retention struct {
	// EveryHours is how often the agent looks. Default 6.
	EveryHours int `json:"every_hours"`
	// CargoUnusedDays: a crate cargo compiled into a cache's cargo-target that no build has
	// used for this long is deleted, once at least CargoMinStaleGB of them are. Defaults 7
	// and 1.
	CargoUnusedDays int     `json:"cargo_unused_days"`
	CargoMinStaleGB float64 `json:"cargo_min_stale_gb"`
	// SccacheUnusedDays is the same for a file of a cache's sccache store. Default 14.
	SccacheUnusedDays int `json:"sccache_unused_days"`
	// ActionsCacheUnusedDays is the same for an entry of a cache's GitHub Actions cache.
	// Default 7, as GitHub's.
	ActionsCacheUnusedDays int `json:"actions_cache_unused_days"`
	// NixUnusedDays is the same for a path of a cache's Nix binary cache. Default 14.
	NixUnusedDays int `json:"nix_unused_days"`
	// BaseUnusedDays: a base VM the agent made of an image that none of its clouds names any
	// more, or of an image as it was before the host's additions changed, is deleted once no
	// VM has been cloned from it for this long. Default 14.
	BaseUnusedDays int `json:"base_unused_days"`
	// OwnerVMs are patterns (path.Match) of the owner's own VMs, which the agent did not make,
	// that it may delete once they have been stopped and unused for OwnerVMUnusedDays. Empty,
	// the default, means none: the agent touches no VM it did not make unless told to.
	OwnerVMs          []string `json:"owner_vms"`
	OwnerVMUnusedDays int      `json:"owner_vm_unused_days"`
	// ReportDir is where each pass writes what it removed and what it left, as latest.json.
	// Empty means ~/Library/Logs/mcc/retention on a Mac and $XDG_STATE_HOME/mcc/retention (or
	// ~/.local/state/mcc/retention) elsewhere.
	ReportDir string `json:"report_dir"`
}

func days(n, def int) time.Duration {
	switch {
	case n < 0:
		return 0
	case n == 0:
		n = def
	}
	return time.Duration(n) * 24 * time.Hour
}

// Every is how often a pass runs; zero means never.
func (r Retention) Every() time.Duration {
	switch {
	case r.EveryHours < 0:
		return 0
	case r.EveryHours == 0:
		return 6 * time.Hour
	}
	return time.Duration(r.EveryHours) * time.Hour
}

// The time each kind of thing is kept after its last use; zero means for good.
func (r Retention) CargoUnusedFor() time.Duration   { return days(r.CargoUnusedDays, 7) }
func (r Retention) SccacheUnusedFor() time.Duration { return days(r.SccacheUnusedDays, 14) }
func (r Retention) ActionsCacheUnusedFor() time.Duration {
	return days(r.ActionsCacheUnusedDays, 7)
}
func (r Retention) NixUnusedFor() time.Duration     { return days(r.NixUnusedDays, 14) }
func (r Retention) BaseUnusedFor() time.Duration    { return days(r.BaseUnusedDays, 14) }
func (r Retention) OwnerVMUnusedFor() time.Duration { return days(r.OwnerVMUnusedDays, 21) }

// CargoMinStale is how many bytes of stale crates a cache must have before any are deleted.
func (r Retention) CargoMinStale() int64 {
	if r.CargoMinStaleGB <= 0 {
		return 1e9
	}
	return int64(r.CargoMinStaleGB * 1e9)
}

// Reports is the directory each pass's report is written to.
func (r Retention) Reports() (string, error) {
	if r.ReportDir != "" {
		return r.ReportDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Logs", "mcc", "retention"), nil
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "mcc", "retention"), nil
	}
	return filepath.Join(home, ".local", "state", "mcc", "retention"), nil
}

func (r Retention) validate() error {
	if r.ReportDir != "" && !filepath.IsAbs(r.ReportDir) {
		return fmt.Errorf("policy: retention.report_dir must be a full path")
	}
	for _, g := range r.OwnerVMs {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("policy: retention.owner_vms %q: %w", g, err)
		}
		if g == "" || g == "*" {
			return fmt.Errorf("policy: retention.owner_vms %q would take every VM on the host: name the ones the agent may delete", g)
		}
	}
	return nil
}
