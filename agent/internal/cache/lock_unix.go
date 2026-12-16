//go:build unix

package cache

import (
	"os"

	"golang.org/x/sys/unix"
)

// tryLock takes the lock a build holds on a directory (flock(2), as lockf(1) takes it) without
// waiting, and returns what lets it go; false when someone holds it. A path that is not a plain
// file is no lock, and nobody holds it.
func tryLock(path string) (func(), bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return func() {}, true
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return func() {}, true
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}
