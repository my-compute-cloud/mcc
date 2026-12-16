package cache

import (
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// RemoveAll deletes path and everything under it, as os.RemoveAll does, and also what is in a
// directory without write permission. Go's module cache makes every directory it unpacks
// read-only, and so do Nix and some builds; os.RemoveAll gives up on them, and a slot or a
// cache that could not be deleted stays on the disk for good. Links are deleted, never
// followed: a job could have pointed one anywhere on the host.
func RemoveAll(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, _ error) error {
		// A directory is seen before it is read, so it is made writable, and readable, before
		// anything in it is listed.
		if d == nil || !d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().Perm()&0o700 != 0o700 {
			_ = os.Chmod(p, info.Mode().Perm()|0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// lastUsed is the later of when a file was last read and last changed. A build that finds an
// artifact up to date reads it and changes nothing.
func lastUsed(info fs.FileInfo) time.Time {
	t := info.ModTime()
	if a := accessed(info); a.After(t) {
		t = a
	}
	return t
}
