package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVMsByComputeHaveNoLimitUnlessOneIsSet(t *testing.T) {
	for _, c := range []struct {
		file      string
		max, kept int
		ok        bool
	}{
		{`{}`, 2, 0, true},
		{`{"vm_admit":"slots"}`, 2, 0, true},
		{`{"vm_admit":"compute"}`, NoLimit, 1, true},
		{`{"vm_admit":"compute","max_vms":0}`, 0, 1, true},
		{`{"vm_admit":"compute","max_vms":5,"keep_room_for_vms":0}`, 5, 0, true},
		{`{"vm_admit":"compute","host_tasks":{"memory_reserve_mb":4096,"cpu_overcommit":2}}`, NoLimit, 1, true},
		{`{"vm_admit":"room"}`, 0, 0, false},
		{`{"keep_room_for_vms":1}`, 0, 0, false},
		{`{"vm_admit":"compute","keep_room_for_vms":-1}`, 0, 0, false},
		{`{"host_tasks":{"enabled":true,"allow_same_user":true,"memory_reserve_mb":4096}}`, 0, 0, false},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := LoadPolicy(dir)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.file, err)
			continue
		}
		if c.ok && (p.MaxVMs != c.max || p.VMsKept() != c.kept) {
			t.Errorf("%s: max_vms %d and %d kept, want %d and %d", c.file, p.MaxVMs, p.VMsKept(), c.max, c.kept)
		}
	}
}
