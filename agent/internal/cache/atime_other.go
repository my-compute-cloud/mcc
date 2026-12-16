//go:build !darwin && !linux

package cache

import (
	"io/fs"
	"time"
)

// accessed is not known here: a file's last change stands in for its last use.
func accessed(fs.FileInfo) time.Time { return time.Time{} }

func fileID(fs.FileInfo) (id [2]uint64, ok bool) { return id, false }
