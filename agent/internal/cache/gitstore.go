package cache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The git object store of a cache (gitStore, in the agent package) gets a pack for each checkout
// that downloaded anything. A checkout that could not go by what the store has downloads the
// whole tree again, so most of what the packs hold is in other packs too: a repository of 3 GB
// left 1150 packs of 630 GB in three weeks, with 5 GB of objects in them.
//
// compactGit packs the store into one pack of every object in it. No object is dropped, not even
// one that no commit in the store leads to: a checkout a task kept between runs may borrow it.

const (
	// gitMaxPacks is how many packs a store may have, whatever their size: git looks an object
	// up in each in turn.
	gitMaxPacks = 50
	// gitCompactTime is as long as jobs may be kept waiting for a store to be compacted.
	gitCompactTime = 30 * time.Minute
	gitRule        = "copies of an object in several packs, once %s is outside the largest pack or there are over %d packs"
)

// compactGit compacts the store of a unit, which the caller holds, once minLoose bytes of it are
// outside its largest pack. nil when the unit has no store.
func compactGit(dir string, now time.Time, minLoose int64) *PartReport {
	store := filepath.Join(dir, "git", "objects.git")
	objects := filepath.Join(store, "objects")
	packs := filepath.Join(objects, "pack")
	for _, d := range []string{filepath.Join(dir, "git"), store, objects, packs} {
		if !isDir(d) {
			return nil
		}
	}
	p := &PartReport{Part: "git", Rule: fmt.Sprintf(gitRule, gigabytes(minLoose), gitMaxPacks)}
	// What an interrupted compaction, or a job stopped while it kept a checkout, left behind.
	entries, _ := os.ReadDir(packs)
	for _, e := range entries {
		n := e.Name()
		if !strings.HasPrefix(n, ".tmp-") && !strings.HasPrefix(n, "tmp_") && !strings.HasPrefix(n, ".mcc-") {
			continue
		}
		info, err := e.Info()
		if err == nil && info.Mode().IsRegular() && info.ModTime().Before(now.Add(-day)) && os.Remove(filepath.Join(packs, n)) == nil {
			p.RemovedItems++
			p.RemovedBytes += info.Size()
		}
	}
	before, err := gitPacks(objects)
	if err != nil {
		p.Note = err.Error()
		return p
	}
	if before.count < 2 || (before.bytes-before.largest < minLoose && before.count <= gitMaxPacks) {
		return p
	}
	// The new pack is written before the old ones are deleted. It is seldom much larger than
	// the largest, which often is a whole tree; if it is, git fails and deletes nothing.
	var st unix.Statfs_t
	if err := unix.Statfs(packs, &st); err == nil && int64(st.Bavail)*int64(st.Bsize) < 2*before.largest {
		p.Note = "not compacted: too little free space to write the new pack"
		return p
	}
	if err := repack(objects); err != nil {
		p.Note = "not compacted: " + err.Error()
		return p
	}
	after, err := gitPacks(objects)
	if err != nil {
		p.Note = err.Error()
		return p
	}
	p.RemovedItems += max(before.count-after.count, 0)
	p.RemovedBytes += max(before.bytes-after.bytes, 0)
	return p
}

type packs struct {
	count          int
	bytes, largest int64
}

// gitPacks counts a store's packs. A job writes the store and may have put anything in it, so a
// store that would have git read from somewhere else on the host is an error: one with a link
// in it, or that borrows from another store.
func gitPacks(objects string) (packs, error) {
	var p packs
	if _, err := os.Lstat(filepath.Join(objects, "info", "alternates")); !errors.Is(err, fs.ErrNotExist) {
		return p, errors.New("not compacted: the store names another store")
	}
	err := filepath.WalkDir(objects, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("not compacted: the store holds something other than files")
		}
		if filepath.Ext(path) != ".pack" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		p.count++
		p.bytes += info.Size()
		p.largest = max(p.largest, info.Size())
		return nil
	})
	return p, err
}

// repack has git write one pack of all objects and then delete the packs it replaces; when it
// fails, nothing is deleted. Git runs in a repository of the agent's own that has the store's
// objects, never in the store itself: a job may have written the store's config, which can name
// programs for git to run.
func repack(objects string) error {
	home, err := os.MkdirTemp("", "mcc-repack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(context.Background(), gitCompactTime)
	defer cancel()
	repo := filepath.Join(home, "repo.git")
	git := func(env []string, args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = home
		// None of the agent's own environment but PATH: it could name another repository.
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home,
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}, env...)
		// Asked to stop, git deletes what it was writing.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 10 * time.Second
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return fmt.Errorf("git %s took over %s", args[0], gitCompactTime)
		}
		if err != nil {
			said := strings.TrimSpace(string(out))
			return fmt.Errorf("git %s: %w: %s", args[0], err, said[max(len(said)-300, 0):])
		}
		return nil
	}
	if err := git(nil, "init", "-q", "--bare", "--template=", repo); err != nil {
		return err
	}
	return git([]string{"GIT_DIR=" + repo, "GIT_OBJECT_DIRECTORY=" + objects},
		// Work runs on the host meanwhile: a few threads, and no more memory than they need.
		"-c", "pack.threads=4", "-c", "pack.windowMemory=512m", "-c", "repack.writeBitmaps=false",
		"repack", "-a", "-d", "-q", "--keep-unreachable")
}
