// Package cache keeps host directories that jobs use to keep downloads between runs.
//
// A job's VM is deleted when the job ends, so everything it downloaded goes with it. When the
// owner sets a cache directory, each job gets a writable share of one subdirectory of it, and
// the image points package managers there.
//
// A writable share is the one thing a job can leave behind for a later job, so who shares with
// whom is the owner's decision (Scope). Under the cache directory:
//
//	data/<unit>/   what jobs see; one unit per scope
//	index.json     when each unit was last used; kept outside data so jobs cannot change it
//
// What is in a unit is trimmed between jobs by when it was last used (retention.go).
package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// ScopeRunner gives one cache to each repository or organization that runners register
	// with: jobs share only with jobs from the same one.
	ScopeRunner = "runner"
	// ScopeHost gives every job on the host the same cache.
	ScopeHost = "host"
)

type Manager struct {
	Root string
	// Scope is ScopeRunner or ScopeHost.
	Scope string
	// MaxBytes is the size above which unused units are deleted. Zero means no limit.
	MaxBytes int64
	// Retention is what is trimmed from a unit between jobs (retention.go).
	Retention Retention
	Log       *slog.Logger
	Now       func() time.Time

	mu    sync.Mutex
	cond  *sync.Cond
	inUse map[string]int
	// trimming are units being trimmed: no job can take one until it is done.
	trimming map[string]bool
	// pending are units a pass found in use, to trim when their last job lets go, and late
	// the reports of those trimmed so, for the next pass to give.
	pending map[string]bool
	late    []UnitReport
}

func New(root, scope string, maxGB int, log *slog.Logger) *Manager {
	if scope == "" {
		scope = ScopeRunner
	}
	m := &Manager{Root: root, Scope: scope, MaxBytes: int64(maxGB) << 30, Retention: DefaultRetention(), Log: log, Now: time.Now,
		inUse: map[string]int{}, trimming: map[string]bool{}, pending: map[string]bool{}}
	m.cond = sync.NewCond(&m.mu)
	return m
}

var segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// unit names the cache for a runner registered with githubURL, for example
// "github.com+acme+builds". '+' cannot appear in a GitHub host, owner or repository name, so
// two different URLs never share a unit.
func (m *Manager) unit(githubURL string) (string, error) {
	if m.Scope == ScopeHost {
		return "host", nil
	}
	u, err := url.Parse(githubURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("cannot tell which repository or organization %q is", githubURL)
	}
	parts := append([]string{u.Hostname()}, strings.Split(strings.Trim(u.Path, "/"), "/")...)
	if len(parts) < 2 || len(parts) > 3 {
		return "", fmt.Errorf("cannot tell which repository or organization %q is", githubURL)
	}
	for _, p := range parts {
		if !segment.MatchString(p) {
			return "", fmt.Errorf("cannot tell which repository or organization %q is", githubURL)
		}
	}
	return strings.ToLower(strings.Join(parts, "+")), nil
}

// taskUnit names the cache of a declared task that shares with no repository: "task=build".
// '=' cannot appear in a unit made from a URL, so a task's own cache is never a repository's.
// Under ScopeHost a task shares the one cache, as every job does.
func (m *Manager) taskUnit(task string) (string, error) {
	if m.Scope == ScopeHost {
		return "host", nil
	}
	if !segment.MatchString(task) {
		return "", fmt.Errorf("%q cannot name a cache", task)
	}
	return "task=" + task, nil
}

// Acquire returns the directory to share into a job's VM and a function to call when the VM
// is gone. A unit is never deleted while a job holds it.
func (m *Manager) Acquire(githubURL string) (string, func(), error) {
	unit, err := m.unit(githubURL)
	if err != nil {
		return "", nil, err
	}
	return m.acquire(unit)
}

// AcquireTask is Acquire for a declared task's own cache, which only that task's runs use.
func (m *Manager) AcquireTask(task string) (string, func(), error) {
	unit, err := m.taskUnit(task)
	if err != nil {
		return "", nil, err
	}
	return m.acquire(unit)
}

func (m *Manager) acquire(unit string) (string, func(), error) {
	dir := filepath.Join(m.Root, "data", unit)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	m.mu.Lock()
	// A unit being trimmed is the trim's until it is done: a job never finds half of it.
	for m.trimming[unit] {
		m.cond.Wait()
	}
	m.inUse[unit]++
	index := m.readIndex()
	index[unit] = m.Now()
	m.writeIndex(index)
	m.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			m.mu.Lock()
			idle, late := false, false
			if m.inUse[unit]--; m.inUse[unit] <= 0 {
				delete(m.inUse, unit)
				idle = true
				late = m.pending[unit]
				delete(m.pending, unit)
			}
			m.mu.Unlock()
			switch {
			case late:
				// A pass found it in use: it is trimmed now, the whole of it.
				go m.trimLate(unit)
			case idle && m.Retention.NixUnusedFor > 0:
				if n, freed := TrimNix(dir, m.Now().Add(-m.Retention.NixUnusedFor)); n > 0 {
					m.Log.Info("deleted Nix paths no job has used lately", "cache", unit, "paths", n, "freed_mb", freed>>20)
				}
			}
		})
	}
	return dir, release, nil
}

func (m *Manager) readIndex() map[string]time.Time {
	index := map[string]time.Time{}
	if b, err := os.ReadFile(filepath.Join(m.Root, "index.json")); err == nil {
		_ = json.Unmarshal(b, &index)
	}
	return index
}

func (m *Manager) writeIndex(index map[string]time.Time) {
	b, _ := json.MarshalIndent(index, "", "  ")
	tmp := filepath.Join(m.Root, "index.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, filepath.Join(m.Root, "index.json"))
	}
}

// size adds up the files under dir. It does not follow symbolic links, which a job could have
// pointed anywhere.
func size(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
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

// NixUnusedFor is how long a Nix path stays in a cache after the last job that used it.
const NixUnusedFor = 14 * 24 * time.Hour

// TrimNix deletes from a cache's Nix store paths (dir/nix, a binary cache the jobs write)
// those no job has used since cutoff, and says how many and how many bytes. A job marks
// what it used by touching the path's .narinfo, so that file's time is when it was last
// used. Deleting one only costs a later job a copy from wherever it came from first.
//
// Without this the cache would only grow: each version of each package a repository's jobs
// ever used would stay until the whole cache was deleted.
func TrimNix(dir string, cutoff time.Time) (paths int, freed int64) {
	nix := filepath.Join(dir, "nix")
	// A job writes this directory, and could have made it, or nar inside it, a link to
	// somewhere else on the host. Nothing is deleted through a link.
	for _, d := range []string{nix, filepath.Join(nix, "nar")} {
		if st, err := os.Lstat(d); err != nil || !st.IsDir() {
			return 0, 0
		}
	}
	entries, err := os.ReadDir(nix)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".narinfo") {
			continue
		}
		info, err := e.Info()
		// Only ordinary files: a job could have put a link here that points elsewhere.
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		nar := filepath.Join(nix, "nar", strings.TrimSuffix(name, ".narinfo")+".nar")
		if st, err := os.Lstat(nar); err == nil && st.Mode().IsRegular() {
			freed += st.Size()
			_ = os.Remove(nar)
		}
		// The description last, so that a path is never described without its archive for
		// longer than it takes to delete one file.
		if os.Remove(filepath.Join(nix, name)) == nil {
			paths++
		}
	}
	return paths, freed
}

// Prune deletes whole units, least recently used first, until the cache is within MaxBytes.
// Units in use by a running job are kept. Deleting a unit only costs the next job its
// downloads.
func (m *Manager) Prune() {
	if m.MaxBytes <= 0 {
		return
	}
	entries, err := os.ReadDir(filepath.Join(m.Root, "data"))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		m.Log.Warn("reading the cache directory failed", "err", err)
		return
	}
	sizes := map[string]int64{}
	for _, e := range entries {
		if e.IsDir() {
			sizes[e.Name()] = size(filepath.Join(m.Root, "data", e.Name()))
		}
	}
	m.prune(sizes)
}

// prune is Prune with each unit's size already known, and says which units it deleted.
func (m *Manager) prune(sizes map[string]int64) map[string]bool {
	deleted := map[string]bool{}
	if m.MaxBytes <= 0 {
		return deleted
	}
	type unit struct {
		name string
		size int64
		used time.Time
	}
	m.mu.Lock()
	index := m.readIndex()
	m.mu.Unlock()
	var units []unit
	var total int64
	for name, n := range sizes {
		units = append(units, unit{name: name, size: n, used: index[name]})
		total += n
	}
	if total <= m.MaxBytes {
		return deleted
	}
	sort.Slice(units, func(i, j int) bool { return units[i].used.Before(units[j].used) })
	for _, u := range units {
		if total <= m.MaxBytes {
			break
		}
		// Held while it is deleted, so that no job takes it half deleted.
		if !m.hold(u.name) {
			continue
		}
		err := RemoveAll(filepath.Join(m.Root, "data", u.name))
		if err == nil {
			m.mu.Lock()
			index := m.readIndex()
			delete(index, u.name)
			m.writeIndex(index)
			m.mu.Unlock()
		}
		m.letGo(u.name)
		if err != nil {
			m.Log.Warn("deleting a cache failed", "cache", u.name, "err", err)
			continue
		}
		total -= u.size
		deleted[u.name] = true
		m.Log.Info("deleted a cache to stay within cache_max_gb", "cache", u.name, "freed_mb", u.size>>20)
	}
	return deleted
}
