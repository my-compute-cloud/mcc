package cache

import (
	"io/fs"
	"syscall"
	"time"
)

// accessed is when a file was last read, as the file system has it.
func accessed(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atimespec.Unix())
	}
	return time.Time{}
}

// fileID names a file's data, so that a file with several names (a hard link, as cargo makes
// of each program it builds) is counted once.
func fileID(info fs.FileInfo) (id [2]uint64, ok bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, true
	}
	return id, false
}
