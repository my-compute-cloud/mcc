package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWhatTheAgentSetsUpWhenItStartsIsKeptAndNamed(t *testing.T) {
	running := Policy{MaxVMs: 3, CPUs: 4, MemoryMB: 8192, CacheDir: "/caches", HostTasks: HostTasks{Enabled: true, Max: 2, Dir: "/work"}}
	next := Policy{MaxVMs: 2, CPUs: 8, MemoryMB: 20480, CacheDir: "/elsewhere", HostTasks: HostTasks{Enabled: true, Max: 4, Dir: "/other"},
		TaskOutput: TaskOutput{Upload: true, Listen: ":8443"}}

	got, fixed := KeepFixed(running, next)
	if got.MaxVMs != 2 || got.CPUs != 8 || got.MemoryMB != 20480 || got.HostTasks.Max != 4 || !got.TaskOutput.Upload {
		t.Fatalf("what can change while the agent runs did not: %+v", got)
	}
	if got.CacheDir != "/caches" || got.HostTasks.Dir != "/work" || got.TaskOutput.Listen != "" {
		t.Fatalf("what the agent set up when it started changed under it: %+v", got)
	}
	if want := []string{"cache_dir", "host_tasks.dir", "task_output"}; !slices.Equal(fixed, want) {
		t.Fatalf("named %v, not %v", fixed, want)
	}
}

func TestADefaultWrittenOutIsNoChange(t *testing.T) {
	yes := true
	running := Policy{MaxVMs: 2}
	next := Policy{MaxVMs: 2, SharedRunner: &yes}
	if _, fixed := KeepFixed(running, next); len(fixed) != 0 {
		t.Fatalf("shared_runner: true, its default, was taken for a change: %v", fixed)
	}
}

func TestTheDigestChangesWithAnyFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	if err := os.WriteFile(a, []byte(`{"max_vms":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := func() [32]byte {
		d, err := FilesDigest([]string{a, b})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	before := digest()
	if digest() != before {
		t.Fatal("the same files gave two digests")
	}
	if err := os.WriteFile(b, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	empty := digest()
	if empty == before {
		t.Fatal("a file that appeared empty went unnoticed")
	}
	if err := os.WriteFile(a, []byte(`{"max_vms":3}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if digest() == empty {
		t.Fatal("a changed file went unnoticed")
	}
}
