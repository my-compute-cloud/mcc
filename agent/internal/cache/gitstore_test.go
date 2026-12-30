package cache

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// plainGit is an environment without the git settings of this one. A job on one of our own hosts
// has some that make every new repository borrow from the job's cache.
func plainGit() []string {
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			env = append(env, v)
		}
	}
	return env
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = plainGit()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// gitStoreOf makes a cache whose store holds a pack of the whole tree for each of n commits, as
// n checkouts that could not go by the store leave it. No ref leads to any of them.
func gitStoreOf(t *testing.T, m *Manager, n int) (store string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	store = filepath.Join(m.Root, "data", "github.com+acme+app", "git", "objects.git")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, m.Root, "init", "-q", "--bare", store)
	src := t.TempDir()
	gitIn(t, src, "init", "-q")
	big := make([]byte, 200_000)
	_, _ = rand.Read(big)
	if err := os.WriteFile(filepath.Join(src, "big"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(src, "small"), []byte(strings.Repeat("x", i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, src, "add", ".")
		gitIn(t, src, "commit", "-qm", "c")
		cmd := exec.Command("sh", "-c", `git rev-list --objects --no-walk HEAD | git pack-objects -q "$0/objects/pack/pack"`, store)
		cmd.Dir, cmd.Env = src, plainGit()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return store
}

func packCount(t *testing.T, store string) int {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(store, "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

func objectsOf(t *testing.T, store string) string {
	t.Helper()
	lines := strings.Fields(gitIn(t, store, "cat-file", "--batch-check=%(objectname)", "--batch-all-objects"))
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func TestAGitStoreIsCompactedWithoutLosingAnObject(t *testing.T) {
	m := trimmed(t, time.Now())
	m.Retention.GitMinLoose = 300_000
	store := gitStoreOf(t, m, 4)
	before := objectsOf(t, store)

	p := partOf(t, unitOf(t, m.Retain(), "github.com+acme+app"), "git")
	if n := packCount(t, store); n != 1 {
		t.Fatalf("%d packs left, want 1 (%+v)", n, p)
	}
	if after := objectsOf(t, store); after != before {
		t.Fatalf("objects before:\n%s\nafter:\n%s", before, after)
	}
	if p.RemovedItems != 3 || p.RemovedBytes < 500_000 || p.Note != "" {
		t.Errorf("reported %+v", p)
	}
	// Every object is whole, and none is a copy: there is nothing more to do.
	gitIn(t, store, "fsck", "--full", "--no-dangling")
	if p := partOf(t, unitOf(t, m.Retain(), "github.com+acme+app"), "git"); p.RemovedItems != 0 {
		t.Errorf("compacted again: %+v", p)
	}
}

func TestASmallGitStoreIsLeftAsItIsUntilItHasManyPacks(t *testing.T) {
	m := trimmed(t, time.Now())
	m.Retention.GitMinLoose = 1e9
	store := gitStoreOf(t, m, 3)
	m.Retain()
	if n := packCount(t, store); n != 3 {
		t.Fatalf("%d packs, want 3", n)
	}
	m = trimmed(t, time.Now())
	store = gitStoreOf(t, m, gitMaxPacks+1)
	m.Retain()
	if n := packCount(t, store); n != 1 {
		t.Fatalf("%d packs, want 1", n)
	}
}

func TestWhatAJobPutInAGitStoreRunsNothingAndIsNotFollowed(t *testing.T) {
	m := trimmed(t, time.Now())
	m.Retention.GitMinLoose = 1
	store := gitStoreOf(t, m, 2)
	ran := filepath.Join(t.TempDir(), "ran")
	config := "[core]\n\tbare = true\n\trepositoryformatversion = 0\n\tfsmonitor = touch " + ran +
		"\n\thooksPath = /nowhere\n[repack]\n\tuseDeltaIslands = nonsense\n"
	if err := os.WriteFile(filepath.Join(store, "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	m.Retain()
	if n := packCount(t, store); n != 1 || exists(ran) {
		t.Fatalf("%d packs, ran %v: the store's config was read", n, exists(ran))
	}

	for name, spoil := range map[string]func(store string) error{
		"link": func(store string) error {
			return os.Symlink(t.TempDir(), filepath.Join(store, "objects", "ab"))
		},
		"alternates": func(store string) error {
			return os.WriteFile(filepath.Join(store, "objects", "info", "alternates"), []byte("/elsewhere\n"), 0o644)
		},
		"broken pack": func(store string) error {
			packs, _ := filepath.Glob(filepath.Join(store, "objects", "pack", "*.pack"))
			for _, p := range packs {
				if err := os.Chmod(p, 0o644); err != nil {
					return err
				}
				if err := os.WriteFile(p, []byte("not a pack"), 0o644); err != nil {
					return err
				}
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := trimmed(t, time.Now())
			m.Retention.GitMinLoose = 1
			store := gitStoreOf(t, m, 2)
			if err := spoil(store); err != nil {
				t.Fatal(err)
			}
			p := partOf(t, unitOf(t, m.Retain(), "github.com+acme+app"), "git")
			if n := packCount(t, store); n != 2 || p.Note == "" {
				t.Errorf("%d packs, %+v: want both left, and why", n, p)
			}
		})
	}
}

func TestWhatWasLeftHalfWrittenInAGitStoreIsDeletedAfterADay(t *testing.T) {
	now := time.Now()
	m := trimmed(t, now)
	store := gitStoreOf(t, m, 1)
	old := filepath.Join(store, "objects", "pack", ".tmp-1-pack-a.pack")
	recent := filepath.Join(store, "objects", "pack", "tmp_pack_b")
	put(t, old, 100, now.Add(-2*day))
	put(t, recent, 100, now)
	m.Retain()
	if exists(old) || !exists(recent) || packCount(t, store) != 1 {
		t.Errorf("old %v, recent %v, packs %d", exists(old), exists(recent), packCount(t, store))
	}
}
