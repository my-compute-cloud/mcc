package agent

// Retention: what work leaves on the host is deleted once nothing uses it, so that the agent's
// share of the disk does not only grow. Every policy retention.every_hours the agent makes one
// pass over:
//
//   - each job cache: what builds left in it and no build has used lately (cache/retention.go),
//     then whole caches if they are together over cache_max_gb;
//   - the slots of VMs (warm.go): one no VM has is deleted;
//   - VMs, where the executor can say which it no longer needs (executor.Retainer): a job's VM
//     whose work has ended, a base no image needs any more, and those of the owner's VMs the
//     policy names.
//
// Nothing a job holds is touched, and no running VM. Each pass writes what it removed and what
// it left to latest.json in the report directory (policy retention.report_dir), and keeps the
// reports of the last passes beside it, for whoever looks after the machine's disk.

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/cache"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// retentionFirstAfter is how long after it starts the agent makes its first pass: long enough
// for each cloud to have said which images it names.
const retentionFirstAfter = 10 * time.Minute

// reportsKept is how many passes' reports are kept beside latest.json.
const reportsKept = 28

// CacheRetainer is a cache that can be trimmed by age between jobs (cache.Manager.Retain).
type CacheRetainer interface {
	Retain() cache.Report
}

// RetentionReport is what one pass removed and left. Sizes are in bytes, but a VM's, which Tart
// gives in gigabytes; times are when something was last used.
type RetentionReport struct {
	Version  int       `json:"version"`
	Host     string    `json:"host"`
	Agent    string    `json:"agent_version"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	// Policy is the retention the pass went by, with each default filled in. A zero duration
	// keeps that kind of thing for good.
	Policy RetentionPolicy `json:"policy"`
	// Freed adds up what the pass deleted.
	Freed  RetentionFreed      `json:"freed"`
	Caches []CloudCacheReport  `json:"caches"`
	Slots  SlotsReport         `json:"slots"`
	VMs    []executor.VMReport `json:"vms"`
	Errors []string            `json:"errors,omitempty"`
}

type RetentionPolicy struct {
	EveryHours             float64  `json:"every_hours"`
	CargoUnusedDays        float64  `json:"cargo_unused_days"`
	CargoMinStaleBytes     int64    `json:"cargo_min_stale_bytes"`
	SccacheUnusedDays      float64  `json:"sccache_unused_days"`
	ActionsCacheUnusedDays float64  `json:"actions_cache_unused_days"`
	NixUnusedDays          float64  `json:"nix_unused_days"`
	CacheMaxBytes          int64    `json:"cache_max_bytes"`
	BaseUnusedDays         float64  `json:"base_unused_days"`
	OwnerVMs               []string `json:"owner_vms"`
	OwnerVMUnusedDays      float64  `json:"owner_vm_unused_days"`
}

type RetentionFreed struct {
	CacheBytes int64 `json:"cache_bytes"`
	SlotBytes  int64 `json:"slot_bytes"`
	VMGB       int   `json:"vm_gb"`
}

// CloudCacheReport is one cloud's job caches.
type CloudCacheReport struct {
	Cloud string `json:"cloud"`
	cache.Report
}

type SlotsReport struct {
	Dir     string       `json:"dir,omitempty"`
	Removed []SlotReport `json:"removed"`
	Kept    []SlotReport `json:"kept"`
}

// SlotReport is one slot: AgeHours since it was made.
type SlotReport struct {
	Name     string  `json:"name"`
	Bytes    int64   `json:"bytes"`
	AgeHours float64 `json:"age_hours"`
	Reason   string  `json:"reason"`
}

func daysOf(d time.Duration) float64 { return d.Hours() / 24 }

// retentionLoop makes a pass every retention.every_hours until ctx ends. The policy may change
// how often, or turn passes off, while the agent runs; while they are off it looks again each
// minute.
func (a *Agent) retentionLoop(ctx context.Context) {
	first := a.o.RetentionFirstAfter
	if first == 0 {
		first = retentionFirstAfter
	}
	wait := time.NewTimer(first)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
		}
		every := a.policy().Retention.Every()
		if every <= 0 {
			wait.Reset(time.Minute)
			continue
		}
		r := a.Retain(ctx)
		if err := a.writeRetentionReport(r); err != nil {
			a.log.Warn("writing the retention report failed", "err", err)
		}
		wait.Reset(every)
	}
}

// Retain makes one pass and says what it did.
func (a *Agent) Retain(ctx context.Context) RetentionReport {
	p := a.policy().Retention
	host, _ := os.Hostname()
	r := RetentionReport{
		Version: 1, Host: host, Agent: Version, Started: a.o.Now(),
		Policy: RetentionPolicy{
			EveryHours:             p.Every().Hours(),
			CargoUnusedDays:        daysOf(p.CargoUnusedFor()),
			CargoMinStaleBytes:     p.CargoMinStale(),
			SccacheUnusedDays:      daysOf(p.SccacheUnusedFor()),
			ActionsCacheUnusedDays: daysOf(p.ActionsCacheUnusedFor()),
			NixUnusedDays:          daysOf(p.NixUnusedFor()),
			CacheMaxBytes:          int64(a.policy().CacheMaxGB) << 30,
			BaseUnusedDays:         daysOf(p.BaseUnusedFor()),
			OwnerVMs:               append([]string{}, p.OwnerVMs...),
			OwnerVMUnusedDays:      daysOf(p.OwnerVMUnusedFor()),
		},
		Caches: []CloudCacheReport{},
		Slots:  SlotsReport{Removed: []SlotReport{}, Kept: []SlotReport{}},
		VMs:    []executor.VMReport{},
	}

	// VMs first: a job's VM that is gone lets go of nothing, but one deleted frees its share of
	// the disk before the caches are walked.
	if rt, ok := a.o.Executor.(executor.Retainer); ok {
		vms, err := rt.RetainVMs(ctx, a.vmRetention(ctx))
		if err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("looking at VMs: %v", err))
		}
		for _, v := range vms {
			if v.Removed {
				r.Freed.VMGB += v.SizeGB
			}
		}
		r.VMs = append(r.VMs, vms...)
	}

	if a.warm != nil {
		r.Slots = a.warm.retainSlots(a.o.Now())
		for _, s := range r.Slots.Removed {
			r.Freed.SlotBytes += s.Bytes
		}
	}

	// Each cloud's caches are its own, but several clouds may share one cache source.
	seen := map[CacheSource]bool{}
	for _, c := range a.clouds {
		cr, ok := c.o.Cache.(CacheRetainer)
		if !ok || seen[c.o.Cache] {
			continue
		}
		seen[c.o.Cache] = true
		rep := cr.Retain()
		for _, u := range append(append([]cache.UnitReport{}, rep.Units...), rep.Late...) {
			for _, part := range u.Parts {
				r.Freed.CacheBytes += part.RemovedBytes
			}
		}
		r.Caches = append(r.Caches, CloudCacheReport{Cloud: c.name, Report: rep})
	}
	r.Finished = a.o.Now()
	a.log.Info("retention pass done", "freed_cache_mb", r.Freed.CacheBytes>>20, "freed_slot_mb", r.Freed.SlotBytes>>20, "freed_vm_gb", r.Freed.VMGB, "took", r.Finished.Sub(r.Started).Round(time.Second))
	return r
}

// vmRetention is what the executor must keep: every VM of work that has not ended, every warm
// VM's, and the bases of every image a cloud names.
func (a *Agent) vmRetention(ctx context.Context) executor.VMRetention {
	p := a.policy().Retention
	r := executor.VMRetention{
		Held:             a.workHolds,
		BaseUnusedFor:    p.BaseUnusedFor(),
		OwnerVMs:         p.OwnerVMs,
		OwnerVMUnusedFor: p.OwnerVMUnusedFor(),
		Now:              a.o.Now(),
	}
	a.mu.Lock()
	images := []protocol.ImageSpec{}
	known := true
	for _, c := range a.clouds {
		known = known && c.configured
		for _, img := range c.images {
			images = append(images, img)
		}
	}
	a.mu.Unlock()
	if known {
		r.Images = images
	}
	return r
}

// workHolds says whether a VM started under id is one that work has, or is about to have: the
// VM of an assignment that has not ended, which is recorded before its VM is started, or of a
// warm VM, whose slot is held before its VM is started.
func (a *Agent) workHolds(id string) bool {
	a.mu.Lock()
	for _, c := range a.clouds {
		if as, ok := c.assignments[id]; ok && !isTerminal(as.state) {
			a.mu.Unlock()
			return true
		}
	}
	a.mu.Unlock()
	if a.warm == nil {
		return false
	}
	a.warm.mu.Lock()
	defer a.warm.mu.Unlock()
	return a.warm.held[id]
}

// retainSlots deletes the slots no VM has. A slot of a VM is held from just before it is made
// until it is gone, so what is not held is left over: from a VM whose slot could not be
// deleted when it ended.
func (w *warmPool) retainSlots(now time.Time) SlotsReport {
	r := SlotsReport{Dir: w.root, Removed: []SlotReport{}, Kept: []SlotReport{}}
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return r
	}
	for _, e := range entries {
		path := filepath.Join(w.root, e.Name())
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		s := SlotReport{Name: e.Name(), Bytes: treeSize(path), AgeHours: float64(now.Sub(info.ModTime()).Round(time.Minute)) / float64(time.Hour)}
		w.mu.Lock()
		held := w.held[e.Name()]
		w.mu.Unlock()
		if held {
			s.Reason = "its VM has it"
			r.Kept = append(r.Kept, s)
			continue
		}
		if err := cache.RemoveAll(path); err != nil {
			s.Reason = "no VM has it, but deleting it failed: " + err.Error()
			r.Kept = append(r.Kept, s)
			continue
		}
		s.Reason = "no VM has it"
		r.Removed = append(r.Removed, s)
		w.log.Info("deleted a slot no VM has", "slot", e.Name(), "mb", s.Bytes>>20)
	}
	return r
}

// treeSize adds up the plain files under path, without following links.
func treeSize(path string) int64 {
	var n int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}

// writeRetentionReport writes a pass's report as latest.json in the report directory, and as
// a file of its own named by when the pass started, keeping the last reportsKept of those.
func (a *Agent) writeRetentionReport(r RetentionReport) error {
	dir, err := a.policy().Retention.Reports()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	name := "retention-" + r.Started.UTC().Format("20060102T150405Z") + ".json"
	for _, f := range []string{name, "latest.json"} {
		tmp := filepath.Join(dir, f+".tmp")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(dir, f)); err != nil {
			return err
		}
	}
	entries, _ := os.ReadDir(dir)
	var old []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "retention-") && strings.HasSuffix(e.Name(), ".json") {
			old = append(old, e.Name())
		}
	}
	sort.Strings(old)
	for len(old) > reportsKept {
		_ = os.Remove(filepath.Join(dir, old[0]))
		old = old[1:]
	}
	return nil
}
