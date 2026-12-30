package cache

// Retention: what is deleted from a cache between jobs, so that it does not only grow.
//
// A job on a Mac works in a clone of its cache, and what it deletes there is not deleted from
// the cache (merge). So nothing a build tool does to keep its own directory small reaches the
// cache: cargo's target directory, sccache's store and the Actions cache server's entries only
// grow. Each is trimmed here instead, by when what is in it was last used, and only while the
// agent holds the cache, so that no job can use it at the time (hold).
//
// Nothing here deletes what a job needs to be correct, only what makes it faster: a build that
// finds a crate missing builds it again, and a lookup that misses asks again. The git object
// store loses only copies of what it still has (gitstore.go): a checkout a task kept between runs
// may borrow objects from it, and would be broken without them. cache_max_gb still deletes whole caches, least recently used
// first, when all of them together are too large (Prune).

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const day = 24 * time.Hour

// Retention says how long what is in a cache is kept after it was last used. A zero duration
// keeps it for good.
type Retention struct {
	// CargoUnusedFor is how long a compiled crate in cargo-target/ is kept after the last build
	// that read or wrote it. Stale crates are deleted only once CargoMinStale bytes of them are,
	// so that a cache is not walked and trimmed for a few megabytes.
	CargoUnusedFor time.Duration
	CargoMinStale  int64
	// SccacheUnusedFor is the same for a file of sccache's store.
	SccacheUnusedFor time.Duration
	// ActionsCacheUnusedFor is the same for an entry of the Actions cache server, which GitHub
	// removes after a week unread, as the server itself does in a job's clone.
	ActionsCacheUnusedFor time.Duration
	// NixUnusedFor is the same for a path in the cache's Nix binary cache (TrimNix).
	NixUnusedFor time.Duration
	// GitMinLoose is how much of the git object store may be outside its largest pack before
	// the store is compacted into one (compactGit). Zero leaves it as it is.
	GitMinLoose int64
}

// GitMinLoose is the GitMinLoose of every cache.
const GitMinLoose = 1e9

// DefaultRetention is the retention a cache has unless the owner's policy says otherwise.
func DefaultRetention() Retention {
	return Retention{
		CargoUnusedFor:        7 * day,
		CargoMinStale:         1e9,
		SccacheUnusedFor:      14 * day,
		ActionsCacheUnusedFor: 7 * day,
		NixUnusedFor:          NixUnusedFor,
		GitMinLoose:           GitMinLoose,
	}
}

// Report is what one pass over a cache directory found, deleted and left.
type Report struct {
	Root string `json:"root"`
	// SizeBytes is the size of all units after the pass, and MaxBytes cache_max_gb.
	SizeBytes int64        `json:"size_bytes"`
	MaxBytes  int64        `json:"max_bytes,omitempty"`
	Units     []UnitReport `json:"units"`
	// Late are units an earlier pass found in use, trimmed since, once the last job let go.
	Late []UnitReport `json:"trimmed_since_last_pass,omitempty"`
}

// UnitReport is one unit's part in a pass.
type UnitReport struct {
	Unit string    `json:"unit"`
	At   time.Time `json:"at"`
	// LastUsed is when a job last took the unit, and IdleDays how long ago that was.
	LastUsed *time.Time `json:"last_used,omitempty"`
	IdleDays float64    `json:"idle_days"`
	// HeldByJob is true when a job held the unit: nothing in it was deleted.
	HeldByJob bool `json:"held_by_job,omitempty"`
	// Deleted says why the whole unit was deleted, if it was.
	Deleted   string       `json:"deleted,omitempty"`
	SizeBytes int64        `json:"size_bytes"`
	Parts     []PartReport `json:"parts"`
}

// PartReport is one directory at the top of a unit (one target directory, for cargo-target).
type PartReport struct {
	Part string `json:"part"`
	// SizeBytes is what is left, and OldestUse and NewestUse when the least and most recently
	// used file left was last read or written.
	SizeBytes int64      `json:"size_bytes"`
	OldestUse *time.Time `json:"oldest_use,omitempty"`
	NewestUse *time.Time `json:"newest_use,omitempty"`
	// Rule is what is deleted from it, or "" for a part nothing is deleted from.
	Rule         string `json:"rule,omitempty"`
	RemovedItems int    `json:"removed_items,omitempty"`
	RemovedBytes int64  `json:"removed_bytes,omitempty"`
	// RemovedOldestUse and RemovedNewestUse span when what was removed was last used.
	RemovedOldestUse *time.Time `json:"removed_oldest_use,omitempty"`
	RemovedNewestUse *time.Time `json:"removed_newest_use,omitempty"`
	// StaleBytesLeft is what was past its time and kept anyway; Note says why.
	StaleBytesLeft int64  `json:"stale_bytes_left,omitempty"`
	Note           string `json:"note,omitempty"`
}

// hold takes a unit for trimming: no job can take it until letGo. False when a job holds it.
func (m *Manager) hold(unit string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inUse[unit] > 0 || m.trimming[unit] {
		return false
	}
	m.trimming[unit] = true
	return true
}

func (m *Manager) letGo(unit string) {
	m.mu.Lock()
	delete(m.trimming, unit)
	m.cond.Broadcast()
	m.mu.Unlock()
}

// Retain trims every unit no job holds, then deletes whole units to stay within MaxBytes, and
// says what it did. A unit a job holds is trimmed as soon as its last job lets go of it, and
// is in the next report.
func (m *Manager) Retain() Report {
	now := m.Now()
	r := Report{Root: m.Root, MaxBytes: m.MaxBytes, Units: []UnitReport{}}
	m.mu.Lock()
	index := m.readIndex()
	r.Late, m.late = m.late, nil
	m.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(m.Root, "data"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.Log.Warn("reading the cache directory failed", "err", err)
	}
	sizes := map[string]int64{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		u := m.retainUnit(e.Name(), index, now)
		if u.HeldByJob {
			m.mu.Lock()
			m.pending[e.Name()] = true
			m.mu.Unlock()
		}
		sizes[u.Unit] = u.SizeBytes
		r.Units = append(r.Units, u)
	}
	deleted := m.prune(sizes)
	for i := range r.Units {
		if deleted[r.Units[i].Unit] {
			r.Units[i].Deleted = "the caches together were over cache_max_gb, and this was the least recently used"
			r.Units[i].SizeBytes, r.Units[i].Parts = 0, nil
		}
		r.SizeBytes += r.Units[i].SizeBytes
	}
	return r
}

// retainUnit trims one unit, if no job holds it, and measures what is left.
func (m *Manager) retainUnit(unit string, index map[string]time.Time, now time.Time) UnitReport {
	u := UnitReport{Unit: unit, At: now}
	if t, ok := index[unit]; ok {
		u.LastUsed = &t
		u.IdleDays = float64(now.Sub(t).Round(time.Hour)/time.Hour) / 24
	}
	dir := filepath.Join(m.Root, "data", unit)
	var trimmed map[string]*PartReport
	if m.hold(unit) {
		trimmed = m.trim(dir, now)
		// Measuring only reads: a job may have the unit meanwhile.
		m.letGo(unit)
	} else {
		u.HeldByJob = true
	}
	u.Parts, u.SizeBytes = measureParts(dir, trimmed)
	for _, p := range trimmed {
		switch {
		case p.Part == "git" && p.Note != "":
			m.Log.Warn("a cache's git store was left as it is", "cache", unit, "reason", p.Note)
		case p.Part == "git" && p.RemovedItems > 0:
			m.Log.Info("compacted a cache's git store", "cache", unit, "packs", p.RemovedItems, "freed_mb", p.RemovedBytes>>20)
		case p.RemovedItems > 0:
			m.Log.Info("deleted from a cache what no job has used lately", "cache", unit, "part", p.Part, "items", p.RemovedItems, "freed_mb", p.RemovedBytes>>20)
		}
	}
	return u
}

// trimLate trims a unit that a pass found in use, now that its last job has let go of it.
func (m *Manager) trimLate(unit string) {
	m.mu.Lock()
	index := m.readIndex()
	m.mu.Unlock()
	u := m.retainUnit(unit, index, m.Now())
	m.mu.Lock()
	defer m.mu.Unlock()
	if u.HeldByJob {
		m.pending[unit] = true
		return
	}
	if len(m.late) < 100 {
		m.late = append(m.late, u)
	}
}

// trim deletes from a unit, which the caller holds, what has not been used for its part's
// time, and says what it did by part.
func (m *Manager) trim(dir string, now time.Time) map[string]*PartReport {
	r := m.Retention
	out := map[string]*PartReport{}
	if r.CargoUnusedFor > 0 {
		for _, p := range trimCargo(filepath.Join(dir, "cargo-target"), now, r.CargoUnusedFor, r.CargoMinStale) {
			out[p.Part] = p
		}
	}
	if r.SccacheUnusedFor > 0 {
		out["sccache"] = trimFiles(filepath.Join(dir, "sccache"), now.Add(-r.SccacheUnusedFor))
		out["sccache"].Part, out["sccache"].Rule = "sccache", "files unused for "+days(r.SccacheUnusedFor)
	}
	if r.ActionsCacheUnusedFor > 0 {
		p := trimActionsCache(filepath.Join(dir, "actions-cache"), now, r.ActionsCacheUnusedFor)
		p.Part, p.Rule = "actions-cache", "entries unread for "+days(r.ActionsCacheUnusedFor)+", unfinished uploads after a day"
		out[p.Part] = p
	}
	if r.NixUnusedFor > 0 {
		n, freed := TrimNix(dir, now.Add(-r.NixUnusedFor))
		out["nix"] = &PartReport{Part: "nix", Rule: "paths unused for " + days(r.NixUnusedFor), RemovedItems: n, RemovedBytes: freed}
	}
	if r.GitMinLoose > 0 {
		if p := compactGit(dir, now, r.GitMinLoose); p != nil {
			out["git"] = p
		}
	}
	return out
}

func days(d time.Duration) string {
	n := d.Hours() / 24
	if n == 1 {
		return "1 day"
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + " days"
}

func gigabytes(n int64) string {
	return strconv.FormatFloat(float64(n)/1e9, 'f', -1, 64) + " GB"
}

// isDir is true for a directory that is not a link.
func isDir(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir()
}

// span widens [oldest, newest] to take t in.
func span(oldest, newest **time.Time, t time.Time) {
	if t.IsZero() {
		return
	}
	if *oldest == nil || t.Before(**oldest) {
		v := t
		*oldest = &v
	}
	if *newest == nil || t.After(**newest) {
		v := t
		*newest = &v
	}
}

// usage adds up the files under path (or path itself, if it is one), counting each file's data
// once however many names it has, and says when the most recently used was last used. Links are
// neither counted nor followed.
func usage(path string, seen map[[2]uint64]bool) (bytes int64, used time.Time) {
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		// Directories are not looked at: listing one, as this walk does, marks it as read.
		if t := lastUsed(info); t.After(used) {
			used = t
		}
		if id, ok := fileID(info); ok {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		bytes += info.Size()
		return nil
	})
	return bytes, used
}

// measureParts measures each directory at the top of a unit, each target directory of
// cargo-target on its own, and adds what trimmed says of each.
func measureParts(dir string, trimmed map[string]*PartReport) ([]PartReport, int64) {
	var parts []PartReport
	var total int64
	seen := map[[2]uint64]bool{}
	measure := func(name, path string) {
		p := PartReport{Part: name}
		if t := trimmed[name]; t != nil {
			p = *t
		}
		var oldest, newest *time.Time
		_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			span(&oldest, &newest, lastUsed(info))
			if id, ok := fileID(info); ok {
				if seen[id] {
					return nil
				}
				seen[id] = true
			}
			p.SizeBytes += info.Size()
			return nil
		})
		p.OldestUse, p.NewestUse = oldest, newest
		total += p.SizeBytes
		parts = append(parts, p)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if e.Name() == "cargo-target" && isDir(path) {
			targets, _ := os.ReadDir(path)
			for _, t := range targets {
				if t.IsDir() {
					measure("cargo-target/"+t.Name(), filepath.Join(path, t.Name()))
				}
			}
			continue
		}
		if !e.IsDir() {
			// Loose files are counted in the unit's size, but are no part of their own.
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				total += info.Size()
			}
			continue
		}
		measure(e.Name(), path)
	}
	// A part that was trimmed away entirely is still reported.
	for name, t := range trimmed {
		found := false
		for _, p := range parts {
			found = found || p.Part == name
		}
		if !found && t.RemovedItems > 0 {
			parts = append(parts, *t)
		}
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Part < parts[j].Part })
	return parts, total
}

// cargoHash is the hash cargo puts in the name of each thing it builds for one unit of a build
// (a crate, with its features, profile and target): foo-0123456789abcdef in .fingerprint and
// build, libfoo-0123456789abcdef.rlib and foo-0123456789abcdef.d in deps.
var cargoHash = regexp.MustCompile(`-([0-9a-f]{16})(?:\.|$)`)

// artifact is all that cargo keeps of one unit of a build in one profile directory.
type artifact struct {
	// fingerprint is cargo's record of the unit, deleted first: without it, cargo builds the
	// unit again, whatever else of it is left.
	fingerprint []string
	paths       []string
	used        time.Time
	bytes       int64
}

// trimCargo deletes from each target directory under root the units of a build no build has
// used since cutoff, once minStale bytes of them are, and says what it did by directory.
//
// It goes by cargo's own layout, as cargo-sweep does: in each profile directory (debug,
// release, <target triple>/debug, ...), a unit is everything named with its hash, in
// .fingerprint, build, deps and examples, and it was last used when the most recently read or
// written of those files was. Incremental state and the programs at the top of the profile
// directory are judged each on its own. A build that finds a unit missing builds it again.
//
// A target directory a build holds the lock of (<dir>.lock, as a task run on the host takes
// it) is left alone.
func trimCargo(root string, now time.Time, unusedFor time.Duration, minStale int64) []*PartReport {
	cutoff := now.Add(-unusedFor)
	if !isDir(root) {
		return nil
	}
	targets, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	type target struct {
		report    *PartReport
		stale     []*artifact
		staleSize int64
		unlock    func()
	}
	var all []*target
	var staleTotal int64
	seen := map[[2]uint64]bool{}
	for _, e := range targets {
		dir := filepath.Join(root, e.Name())
		if !e.IsDir() || !isDir(dir) {
			continue
		}
		t := &target{report: &PartReport{Part: "cargo-target/" + e.Name()}}
		all = append(all, t)
		unlock, ok := tryLock(dir + ".lock")
		if !ok {
			t.report.Note = "a build holds its lock"
			continue
		}
		t.unlock = unlock
		for _, profile := range profiles(dir, 0) {
			for _, a := range artifacts(profile, seen) {
				if a.used.Before(cutoff) {
					t.stale = append(t.stale, a)
					t.staleSize += a.bytes
				}
			}
		}
		staleTotal += t.staleSize
	}
	for _, t := range all {
		if t.unlock == nil {
			continue
		}
		t.report.Rule = "units of a build unused for " + days(unusedFor) + ", once " + gigabytes(minStale) + " of them are"
		if staleTotal < minStale {
			t.report.StaleBytesLeft = t.staleSize
			if t.staleSize > 0 {
				t.report.Note = "less than " + gigabytes(minStale) + " is stale"
			}
		} else {
			for _, a := range t.stale {
				failed := false
				for _, p := range append(a.fingerprint, a.paths...) {
					if RemoveAll(p) != nil {
						failed = true
					}
				}
				if failed {
					t.report.StaleBytesLeft += a.bytes
					continue
				}
				t.report.RemovedItems++
				t.report.RemovedBytes += a.bytes
				span(&t.report.RemovedOldestUse, &t.report.RemovedNewestUse, a.used)
			}
		}
		t.unlock()
	}
	out := make([]*PartReport, 0, len(all))
	for _, t := range all {
		out = append(out, t.report)
	}
	return out
}

// profiles finds cargo's profile directories under a target directory: those with a
// .fingerprint directory, at most three levels down (<triple>/<profile>).
func profiles(dir string, depth int) []string {
	if isDir(filepath.Join(dir, ".fingerprint")) {
		return []string{dir}
	}
	if depth >= 2 {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, profiles(filepath.Join(dir, e.Name()), depth+1)...)
		}
	}
	return out
}

// artifacts groups what is in one profile directory by the unit of the build it belongs to.
func artifacts(profile string, seen map[[2]uint64]bool) []*artifact {
	groups := map[string]*artifact{}
	var order []string
	add := func(key, path string, fingerprint bool) {
		a := groups[key]
		if a == nil {
			a = &artifact{}
			groups[key] = a
			order = append(order, key)
		}
		if fingerprint {
			a.fingerprint = append(a.fingerprint, path)
		} else {
			a.paths = append(a.paths, path)
		}
		bytes, used := usage(path, seen)
		a.bytes += bytes
		if used.After(a.used) {
			a.used = used
		}
	}
	byHash := func(name string) (string, bool) {
		m := cargoHash.FindAllStringSubmatch(name, -1)
		if len(m) == 0 {
			return "", false
		}
		return "hash:" + m[len(m)-1][1], true
	}
	for _, sub := range []string{".fingerprint", "build", "deps", "examples"} {
		entries, _ := os.ReadDir(filepath.Join(profile, sub))
		for _, e := range entries {
			path := filepath.Join(profile, sub, e.Name())
			key, ok := byHash(e.Name())
			if !ok {
				key = "path:" + path
			}
			add(key, path, sub == ".fingerprint")
		}
	}
	entries, _ := os.ReadDir(filepath.Join(profile, "incremental"))
	for _, e := range entries {
		path := filepath.Join(profile, "incremental", e.Name())
		add("path:"+path, path, false)
	}
	// The programs and libraries cargo puts at the top, which are links to those in deps, and
	// what describes them. Cargo's lock and anything else hidden is left alone.
	entries, _ = os.ReadDir(profile)
	for _, e := range entries {
		if e.Type().IsRegular() && !strings.HasPrefix(e.Name(), ".") {
			path := filepath.Join(profile, e.Name())
			add("path:"+path, path, false)
		}
	}
	out := make([]*artifact, 0, len(order))
	for _, k := range order {
		// A unit whose files are all empty, or that has no files, was never used by a build
		// as far as times can tell: only what has a time is judged.
		if a := groups[k]; !a.used.IsZero() {
			out = append(out, a)
		}
	}
	return out
}

// trimFiles deletes the files under root, below its top level, that have not been used since
// cutoff. It suits a store of independent files, such as sccache's, which looks a file up by
// its name and makes it again when it is missing.
func trimFiles(root string, cutoff time.Time) *PartReport {
	p := &PartReport{}
	if !isDir(root) {
		return p
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Dir(path) == root {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		used := lastUsed(info)
		if !used.Before(cutoff) {
			return nil
		}
		if os.Remove(path) == nil {
			p.RemovedItems++
			p.RemovedBytes += info.Size()
			span(&p.RemovedOldestUse, &p.RemovedNewestUse, used)
		}
		return nil
	})
	return p
}

// trimActionsCache deletes the Actions cache server's entries that no job has read for
// unusedFor, and uploads left unfinished for a day, by the times the server itself goes by
// (prune in actionscache.js): an entry's data is touched each time it is read, and an entry
// without data is no entry.
func trimActionsCache(root string, now time.Time, unusedFor time.Duration) *PartReport {
	p := &PartReport{}
	if !isDir(root) {
		return p
	}
	for _, c := range []struct {
		dir, judge string
		cutoff     time.Time
	}{{"entries", "data", now.Add(-unusedFor)}, {"uploads", "", now.Add(-day)}} {
		dir := filepath.Join(root, c.dir)
		if !isDir(dir) {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			st, err := os.Lstat(filepath.Join(path, c.judge))
			if err != nil && c.judge != "" {
				// No data: being written, if it is new, and broken if it is not.
				st, err = os.Lstat(path)
				if err == nil && !st.ModTime().Before(now.Add(-day)) {
					continue
				}
			}
			if err != nil {
				continue
			}
			used := st.ModTime()
			bytes, newest := usage(path, map[[2]uint64]bool{})
			if c.judge == "" && !newest.IsZero() {
				// An upload is as new as the last block written to it.
				used = newest
			}
			if !used.Before(c.cutoff) && (c.judge == "" || st.Mode().IsRegular()) {
				continue
			}
			if RemoveAll(path) == nil {
				p.RemovedItems++
				p.RemovedBytes += bytes
				span(&p.RemovedOldestUse, &p.RemovedNewestUse, used)
			}
		}
	}
	return p
}
