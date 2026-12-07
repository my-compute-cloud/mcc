package agent

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

// What is available is what Activity Monitor would not call used: free pages, the file cache
// and purgeable pages, but not app memory, wired memory or the compressor.
func TestOnMacOSTheFileCacheIsAvailable(t *testing.T) {
	count := func(name string) uint64 {
		b, err := unix.SysctlRaw(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(b) == 4 {
			return uint64(binary.LittleEndian.Uint32(b))
		}
		return binary.LittleEndian.Uint64(b)
	}
	page := uint64(unix.Getpagesize())
	m := memory()
	free := count("vm.page_free_count") * page
	cache := count("vm.page_pageable_external_count") * page
	// App memory: pages of apps' own, less those they said may be thrown away.
	apps := (count("vm.page_pageable_internal_count") - count("vm.page_purgeable_count")) * page
	if m.available <= free {
		t.Errorf("available %d is no more than the free pages, %d", m.available, free)
	}
	// Taken a moment apart, the counts move a little; the file cache is most of what is
	// available whenever the Mac has been up a while.
	if m.available+64<<20 < cache {
		t.Errorf("available %d is less than the file cache, %d", m.available, cache)
	}
	if m.available+apps > m.total {
		t.Errorf("available %d and app memory %d are more than the machine has, %d", m.available, apps, m.total)
	}
	t.Logf("%.1f GB available of %.1f GB: free %.1f, file cache %.1f, app memory %.1f",
		float64(m.available)/1e9, float64(m.total)/1e9, float64(free)/1e9, float64(cache)/1e9, float64(apps)/1e9)
}
