package cache

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// put writes size bytes at path, last read and written at used.
func put(t *testing.T, path string, size int, used time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, used, used); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// crate lays out what cargo keeps of one unit of a build in a profile directory.
func crate(t *testing.T, profile, name, hash string, size int, used time.Time) []string {
	t.Helper()
	paths := []string{
		filepath.Join(profile, ".fingerprint", name+"-"+hash, "lib-"+name),
		filepath.Join(profile, "deps", "lib"+name+"-"+hash+".rlib"),
		filepath.Join(profile, "deps", name+"-"+hash+".d"),
		filepath.Join(profile, "build", name+"-"+hash, "output"),
	}
	for _, p := range paths {
		put(t, p, size, used)
	}
	return paths
}

func trimmed(t *testing.T, now time.Time) *Manager {
	t.Helper()
	m := New(t.TempDir(), "", 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Now = func() time.Time { return now }
	m.Retention.CargoMinStale = 1000
	return m
}

func unitOf(t *testing.T, r Report, name string) UnitReport {
	t.Helper()
	for _, u := range r.Units {
		if u.Unit == name {
			return u
		}
	}
	t.Fatalf("no unit %s in %+v", name, r.Units)
	return UnitReport{}
}

func partOf(t *testing.T, u UnitReport, name string) PartReport {
	t.Helper()
	for _, p := range u.Parts {
		if p.Part == name {
			return p
		}
	}
	t.Fatalf("no part %s in %+v", name, u.Parts)
	return PartReport{}
}

// A target directory only grows: each change of a dependency adds a crate and leaves the old.
// What no build has used for a week goes, but only once there is enough of it to be worth it,
// and never what a build used lately, however much of that there is.
func TestCratesNoBuildHasUsedForAWeekAreDeletedOnceThereIsEnoughOfThem(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := trimmed(t, now)
	dir, release, _ := m.Acquire("https://github.com/acme/game")
	release()
	target := filepath.Join(dir, "cargo-target", "darwin-arm64")
	debug := filepath.Join(target, "debug")
	stale := crate(t, debug, "serde", "0123456789abcdef", 200, now.Add(-8*24*time.Hour))
	fresh := crate(t, debug, "bevy", "fedcba9876543210", 2000, now.Add(-2*24*time.Hour))
	// A crate built for another target, and its incremental state, each judged by its own time.
	cross := crate(t, filepath.Join(target, "aarch64-apple-ios", "release"), "glam", "00000000000000aa", 200, now.Add(-30*24*time.Hour))
	put(t, filepath.Join(debug, "incremental", "game-1x2y3z", "s-abc", "query-cache.bin"), 300, now.Add(-9*24*time.Hour))
	put(t, filepath.Join(debug, "incremental", "game-4q5r6s", "s-def", "query-cache.bin"), 300, now.Add(-time.Hour))
	// The program at the top is a second name of the one in deps, used as often.
	put(t, filepath.Join(debug, "deps", "game-1111111111111111"), 100, now.Add(-time.Hour))
	if err := os.Link(filepath.Join(debug, "deps", "game-1111111111111111"), filepath.Join(debug, "game")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(debug, ".cargo-lock"), 0, now.Add(-100*24*time.Hour))
	// Reading an artifact is using it, though the build writes nothing.
	used := crate(t, debug, "tokio", "abababababababab", 200, now.Add(-20*24*time.Hour))
	for _, p := range used {
		_ = os.Chtimes(p, now.Add(-time.Hour), now.Add(-20*24*time.Hour))
	}

	r := m.Retain()
	for _, p := range append(append(stale, cross...), filepath.Join(debug, "incremental", "game-1x2y3z")) {
		if exists(p) {
			t.Errorf("%s was kept", strings.TrimPrefix(p, dir))
		}
	}
	for _, p := range append(append(fresh, used...), filepath.Join(debug, "incremental", "game-4q5r6s"), filepath.Join(debug, "game"), filepath.Join(debug, ".cargo-lock")) {
		if !exists(p) {
			t.Errorf("%s was deleted", strings.TrimPrefix(p, dir))
		}
	}
	part := partOf(t, unitOf(t, r, "github.com+acme+game"), "cargo-target/darwin-arm64")
	if part.RemovedItems != 3 || part.RemovedBytes != 4*200+4*200+300 {
		t.Errorf("removed %d items, %d bytes: %+v", part.RemovedItems, part.RemovedBytes, part)
	}
	if part.RemovedOldestUse == nil || !part.RemovedOldestUse.Equal(now.Add(-30*24*time.Hour)) {
		t.Errorf("oldest removed: %v", part.RemovedOldestUse)
	}
	// What is left: the fresh crates, the one only read, the new incremental state and the
	// program, counted once for its two names.
	if want := int64(4*2000 + 4*200 + 300 + 100); part.SizeBytes != want {
		t.Errorf("left %d bytes, want %d", part.SizeBytes, want)
	}
	if !strings.Contains(part.Rule, "7 days") || !strings.Contains(part.Rule, "0.000001 GB") {
		t.Errorf("rule: %q", part.Rule)
	}

	// Below the minimum, nothing goes, and the report says how much is waiting.
	m.Retention.CargoMinStale = 1e9
	more := crate(t, debug, "rand", "1212121212121212", 50, now.Add(-10*24*time.Hour))
	r = m.Retain()
	for _, p := range more {
		if !exists(p) {
			t.Errorf("%s was deleted with less than the minimum stale", filepath.Base(p))
		}
	}
	part = partOf(t, unitOf(t, r, "github.com+acme+game"), "cargo-target/darwin-arm64")
	if part.RemovedItems != 0 || part.StaleBytesLeft != 4*50 || part.Note == "" {
		t.Errorf("below the minimum: %+v", part)
	}
}

// Two runs on the host may build at once, each in a target directory of its own that it holds
// a lock on: one a run holds is not touched.
func TestATargetDirectoryABuildHoldsIsLeftAlone(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := trimmed(t, now)
	dir, release, _ := m.Acquire("https://github.com/acme/game")
	release()
	busy := filepath.Join(dir, "cargo-target", "darwin-arm64-2")
	stale := crate(t, filepath.Join(busy, "debug"), "serde", "0123456789abcdef", 2000, now.Add(-30*24*time.Hour))
	put(t, busy+".lock", 0, now)
	f, err := os.Open(busy + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	r := m.Retain()
	for _, p := range stale {
		if !exists(p) {
			t.Fatalf("%s was deleted from under a build", filepath.Base(p))
		}
	}
	if p := partOf(t, unitOf(t, r, "github.com+acme+game"), "cargo-target/darwin-arm64-2"); !strings.Contains(p.Note, "lock") {
		t.Errorf("report: %+v", p)
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	m.Retain()
	if exists(stale[0]) {
		t.Error("kept once the build let go")
	}
}

// Nothing is deleted from a cache a job holds. It is trimmed as soon as the last job lets go,
// and the next pass reports it.
func TestACacheAJobHoldsIsTrimmedWhenItLetsGo(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := trimmed(t, now)
	dir, release, _ := m.Acquire("https://github.com/acme/game")
	stale := crate(t, filepath.Join(dir, "cargo-target", "linux-arm64", "debug"), "serde", "0123456789abcdef", 2000, now.Add(-30*24*time.Hour))
	r := m.Retain()
	if u := unitOf(t, r, "github.com+acme+game"); !u.HeldByJob || u.SizeBytes != 4*2000 {
		t.Errorf("held: %+v", u)
	}
	if !exists(stale[0]) {
		t.Fatal("trimmed while a job held it")
	}
	release()
	deadline := time.Now().Add(5 * time.Second)
	for exists(stale[0]) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if exists(stale[0]) {
		t.Fatal("not trimmed once the job let go")
	}
	for i := 0; i < 500; i++ {
		m.mu.Lock()
		n := len(m.late)
		m.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r = m.Retain()
	if len(r.Late) != 1 || r.Late[0].Unit != "github.com+acme+game" || partOf(t, r.Late[0], "cargo-target/linux-arm64").RemovedItems != 1 {
		t.Errorf("late: %+v", r.Late)
	}
}

// A job that arrives while its cache is being trimmed waits for the trim, and never finds the
// cache half trimmed.
func TestAJobWaitsForItsCacheToBeTrimmed(t *testing.T) {
	m := trimmed(t, time.Now())
	if !m.hold("github.com+acme+game") {
		t.Fatal("could not hold an idle unit")
	}
	got := make(chan string)
	go func() {
		dir, release, _ := m.Acquire("https://github.com/acme/game")
		release()
		got <- dir
	}()
	select {
	case <-got:
		t.Fatal("a job took a cache while it was being trimmed")
	case <-time.After(100 * time.Millisecond):
	}
	m.letGo("github.com+acme+game")
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the job still waits after the trim")
	}
	// And a unit a job holds is not taken for a trim.
	_, release, _ := m.Acquire("https://github.com/acme/game")
	if m.hold("github.com+acme+game") {
		t.Error("held for a trim while a job had it")
	}
	release()
}

// What jobs delete in their clone never reaches the cache, so the Actions cache server's own
// expiry and sccache's own size limit do nothing to it: both are trimmed here by age.
func TestActionsCacheEntriesAndSccacheFilesAreTrimmedByAge(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := trimmed(t, now)
	dir, release, _ := m.Acquire("https://github.com/acme/app")
	release()
	ac := filepath.Join(dir, "actions-cache")
	put(t, filepath.Join(ac, "entries", "old", "data"), 100, now.Add(-8*24*time.Hour))
	put(t, filepath.Join(ac, "entries", "old", "meta.json"), 10, now.Add(-30*24*time.Hour))
	put(t, filepath.Join(ac, "entries", "read", "data"), 100, now.Add(-24*time.Hour))
	put(t, filepath.Join(ac, "entries", "read", "meta.json"), 10, now.Add(-30*24*time.Hour))
	put(t, filepath.Join(ac, "uploads", "abandoned", "blocks", "1"), 100, now.Add(-2*24*time.Hour))
	put(t, filepath.Join(ac, "uploads", "going"), 100, now.Add(-time.Hour))
	put(t, filepath.Join(dir, "sccache", "a", "b", "old"), 100, now.Add(-15*24*time.Hour))
	put(t, filepath.Join(dir, "sccache", "a", "b", "new"), 100, now.Add(-13*24*time.Hour))
	// No object leaves the git store, however old: a kept checkout may borrow from it.
	put(t, filepath.Join(dir, "git", "objects.git", "objects", "pack", "pack-1.pack"), 100, now.Add(-300*24*time.Hour))
	r := m.Retain()
	for p, want := range map[string]bool{
		"actions-cache/entries/old": false, "actions-cache/entries/read": true,
		"actions-cache/uploads/abandoned": false, "actions-cache/uploads/going": true,
		"sccache/a/b/old": false, "sccache/a/b/new": true,
		"git/objects.git/objects/pack/pack-1.pack": true,
	} {
		if exists(filepath.Join(dir, p)) != want {
			t.Errorf("%s: kept is %v, want %v", p, !want, want)
		}
	}
	u := unitOf(t, r, "github.com+acme+app")
	if p := partOf(t, u, "actions-cache"); p.RemovedItems != 2 || p.RemovedBytes != 210 {
		t.Errorf("actions-cache: %+v", p)
	}
	if p := partOf(t, u, "git"); p.RemovedItems != 0 || p.SizeBytes != 100 || p.OldestUse == nil {
		t.Errorf("git: %+v", p)
	}
	// The report is what a reader of the JSON sees.
	b, _ := json.Marshal(r)
	for _, want := range []string{`"unit":"github.com+acme+app"`, `"part":"sccache"`, `"removed_bytes":100`, `"idle_days"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the report has no %s: %s", want, b)
		}
	}
}

// Go's module cache makes each directory it unpacks read-only; os.RemoveAll gives up on them,
// and what it could not delete stayed on the disk for good.
func TestReadOnlyDirectoriesAreDeleted(t *testing.T) {
	root := t.TempDir()
	mod := filepath.Join(root, "slot", "cache", "go-mod", "golang.org", "x", "sys@v0.33.0")
	put(t, filepath.Join(mod, "unix", "file.go"), 10, time.Now())
	for _, d := range []string{filepath.Join(mod, "unix"), mod} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	// A link out of it is deleted, not followed.
	outside := t.TempDir()
	put(t, filepath.Join(outside, "keep"), 10, time.Now())
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	if err := os.Symlink(outside, filepath.Join(root, "slot", "link")); err != nil {
		t.Fatal(err)
	}
	if os.RemoveAll(filepath.Join(root, "slot")) == nil {
		t.Skip("os.RemoveAll deleted it, as it does for root: the test shows nothing")
	}
	if err := RemoveAll(filepath.Join(root, "slot")); err != nil || exists(filepath.Join(root, "slot")) {
		t.Fatalf("RemoveAll: %v", err)
	}
	if st, _ := os.Stat(outside); st.Mode().Perm() != 0o555 || !exists(filepath.Join(outside, "keep")) {
		t.Error("deleting followed a link")
	}
}

// Within a cache's size limit, a cache with a module cache in it is deleted whole.
func TestPruneDeletesACacheWithReadOnlyDirectories(t *testing.T) {
	m := manager(t, ScopeRunner, 10)
	dir, release, _ := m.Acquire("https://github.com/acme/tool")
	put(t, filepath.Join(dir, "go-mod", "x@v1", "f.go"), 100, time.Now())
	_ = os.Chmod(filepath.Join(dir, "go-mod", "x@v1"), 0o555)
	release()
	m.Prune()
	if exists(dir) {
		t.Fatal("the cache was kept")
	}
}
