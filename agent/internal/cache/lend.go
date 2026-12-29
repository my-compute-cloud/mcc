package cache

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Lend gives a job a copy of its cache at into, which must not exist yet, instead of the
// cache itself. A VM that was booted before anyone knew whose job it would run has only an
// empty directory shared into it, and a VM's shares cannot change once it has booted; so the
// job's cache is put into that directory when the job arrives.
//
// The copy is a clone (clonefile on APFS): it takes no time and no space, whatever the size of
// the cache, and only what the job writes takes room on the disk. The function returned puts
// back what the job added or changed, then deletes the copy, and must be called once the VM
// is gone. Until then the cache is held as Acquire holds it.
func (m *Manager) Lend(githubURL, into string) (func(), error) {
	dir, release, err := m.Acquire(githubURL)
	if err != nil {
		return nil, err
	}
	if err := cloneDir(dir, into); err != nil {
		release()
		return nil, fmt.Errorf("cloning the cache: %w", err)
	}
	// What the job's list of commits was, to tell later what the job added to it.
	seeds := readSeeds(filepath.Join(into, seedsFile))
	return func() {
		if n, err := merge(into, dir, seeds); err != nil {
			m.Log.Warn("keeping what a job added to its cache failed", "err", err)
		} else if n > 0 {
			m.Log.Debug("kept what a job added to its cache", "files", n)
		}
		if err := RemoveAll(into); err != nil {
			m.Log.Warn("deleting a job's copy of its cache failed", "err", err)
		}
		release()
	}, nil
}

// merge moves into dst each file of src that dst lacks, and each that is newer in src than
// in dst: one the job changed, or only touched, which is how a job marks a path in a Nix cache
// as used. It says how many files it moved. A file the job only read keeps its time of last
// reading, so that the cache's retention (retention.go) knows it is still used: a build that
// finds a compiled crate up to date reads it and writes nothing.
//
// What a job deleted is not deleted from dst: two jobs of a repository may run at once, each
// with its own copy, and what one of them no longer needed the other may have read. The caches
// are trimmed by time and size instead (TrimNix, Prune).
//
// The git store's list of commits (seedsFile) is not moved but merged, with mergeSeeds: seeds is
// what it held when the job got its copy. It goes last, and not at all if an object of the store
// could not be moved: it says that the store has all of a commit, and another job may clone
// dst at any time.
//
// A job writes src and may have put anything there. Only directories and plain files are taken:
// a link could point anywhere on the host. Nothing in dst is written through a link either.
func merge(src, dst string, seeds []byte) (int, error) {
	if st, err := os.Lstat(dst); err != nil || !st.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", dst)
	}
	moved := 0
	listed, whole := false, true
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// What cannot be read is left out; the rest is still kept.
			if d != nil && d.IsDir() && path != src {
				return fs.SkipDir
			}
			return nil
		}
		if path == src {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return nil
		}
		target := filepath.Join(dst, rel)
		have, haveErr := os.Lstat(target)
		switch {
		case d.IsDir():
			if errors.Is(haveErr, fs.ErrNotExist) {
				// Made, not moved whole: what is in it is looked at like everything else.
				if os.Mkdir(target, 0o755) != nil {
					return fs.SkipDir
				}
				return nil
			}
			if haveErr != nil || !have.IsDir() {
				return fs.SkipDir
			}
			return nil
		case !d.Type().IsRegular():
			return nil
		case partial(rel):
			return nil
		case rel == seedsFile:
			// Reached only when the directories it is in, in dst, are no links.
			listed = true
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		switch {
		case errors.Is(haveErr, fs.ErrNotExist):
		case haveErr != nil || !have.Mode().IsRegular():
			return nil
		case !info.ModTime().After(have.ModTime()):
			// As it was cloned, or only read.
			if read := accessed(info); read.After(accessed(have).Add(time.Hour)) {
				_ = os.Chtimes(target, read, have.ModTime())
			}
			return nil
		}
		// New, changed, or only marked as used: in each case the job's copy is the one to
		// keep, and moving it costs no more than changing the time of the other.
		if os.Rename(path, target) == nil {
			moved++
		} else if strings.HasPrefix(rel, gitObjects) {
			whole = false
		}
		return nil
	})
	if err == nil && listed && whole {
		var changed bool
		if changed, err = mergeSeeds(filepath.Join(src, seedsFile), filepath.Join(dst, seedsFile), seeds); changed {
			moved++
		}
	}
	return moved, err
}

// The git object store of a cache (gitStore, in the agent package): its objects, and its list
// of the commits it holds all of, the newest first, a line for each: kind, commit, repository.
var (
	gitObjects = filepath.Join("git", "objects.git", "objects") + string(filepath.Separator)
	seedsFile  = filepath.Join("git", "objects.git", "mcc-seeds")
)

const (
	// As many as mcc_git_keep keeps of each kind for each repository.
	seedsKept = 6
	// Far more than any list takes; a job may have written anything there.
	seedsMaxBytes = 1 << 20
)

// seedsMu is held while a list is merged: jobs of one repository may end at once.
var seedsMu sync.Mutex

// readSeeds reads a list of commits; what is no plain file, or is too large, is as none.
func readSeeds(path string) []byte {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > seedsMaxBytes {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

// mergeSeeds puts what a job added to its list of commits (src, which was before when the job
// got it) at the head of the cache's (dst), which other jobs may have added to meanwhile, and
// says whether that changed it. Replacing the list whole would lose what they added.
func mergeSeeds(src, dst string, before []byte) (bool, error) {
	seedsMu.Lock()
	defer seedsMu.Unlock()
	if st, err := os.Lstat(dst); err == nil && !st.Mode().IsRegular() {
		return false, nil
	}
	now := readSeeds(dst)
	seen, kept := map[string]bool{}, map[string]int{}
	var out bytes.Buffer
	for _, line := range append(addedSeeds(readSeeds(src), before), seedLines(now)...) {
		f := strings.Fields(line)
		if len(f) != 3 || seen[f[1]] || kept[f[0]+" "+f[2]] >= seedsKept {
			continue
		}
		seen[f[1]] = true
		kept[f[0]+" "+f[2]]++
		out.WriteString(line + "\n")
	}
	if bytes.Equal(out.Bytes(), now) {
		return false, nil
	}
	// Written beside it and renamed, so that no job clones half a list.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".mcc-seeds.*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(out.Bytes())
	err = errors.Join(err, tmp.Chmod(0o644), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	return err == nil, err
}

// addedSeeds is the head of a list that the job put there. mcc_git_keep writes what is new
// before what is left of the list as it was, in its order; so the tail that is in the old list,
// in its order, is the old list's, and a commit the job checked out again counts as new.
func addedSeeds(list, before []byte) []string {
	lines, old := seedLines(list), seedLines(before)
	n := len(lines)
	for i := len(old) - 1; i >= 0 && n > 0; i-- {
		if old[i] == lines[n-1] {
			n--
		}
	}
	return lines[:n:n]
}

func seedLines(b []byte) []string {
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
}

// partial is a file a job was still writing when it ended, under the name the Nix hook gives
// what it writes before renaming it (nix.go): kept, it would never be read or deleted.
func partial(rel string) bool {
	dir, name := filepath.Split(rel)
	dir = filepath.Clean(dir)
	return strings.HasPrefix(name, ".") && (dir == "nix" || dir == filepath.Join("nix", "nar"))
}
