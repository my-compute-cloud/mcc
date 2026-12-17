package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/agent"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
)

// watching is a policyWatch of the policy file in a new directory, started with what the file
// says, and the changes it applies.
func watching(t *testing.T, policy string) (*policyWatch, string, *[]agent.PolicyChange) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	t.Setenv("MCC_POLICY_FILE", path)
	writePolicy(t, path, policy)
	started, err := config.LoadPolicy(dir)
	if err != nil {
		t.Fatal(err)
	}
	var applied []agent.PolicyChange
	w := &policyWatch{
		dir: dir, clouds: []string{config.DefaultCloud}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), level: new(slog.LevelVar),
		apply:   func(ch agent.PolicyChange) { applied = append(applied, ch) },
		started: started, now: started,
		startedClouds: map[string]config.Policy{config.DefaultCloud: started}, nowClouds: map[string]config.Policy{config.DefaultCloud: started},
	}
	return w, path, &applied
}

func writePolicy(t *testing.T, path, policy string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestABiggerVMTakesEffectWithoutStartingAgain(t *testing.T) {
	w, path, applied := watching(t, `{"max_vms":3,"cpus":4,"memory_mb":8192}`)
	writePolicy(t, path, `{"max_vms":2,"cpus":8,"memory_mb":20480}`)
	w.reload()
	if len(*applied) != 1 {
		t.Fatalf("changes applied: %d", len(*applied))
	}
	ch := (*applied)[0]
	if ch.Machine.MaxVMs != 2 || ch.Resources.CPUs != 8 || ch.Resources.MemoryMB != 20480 || ch.Clouds[config.DefaultCloud].MaxVMs != 2 {
		t.Fatalf("applied %+v", ch)
	}
	if len(ch.Fixed) != 0 {
		t.Fatalf("a size was taken for something only a fresh agent can change: %v", ch.Fixed)
	}
	// The same policy written again, however it is spelled, is no change.
	writePolicy(t, path, `{ "cpus": 8, "memory_mb": 20480, "max_vms": 2 }`)
	w.reload()
	if len(*applied) != 1 {
		t.Fatal("an unchanged policy was applied again")
	}
}

func TestAPolicyThatCannotBeReadIsNotUsed(t *testing.T) {
	w, path, applied := watching(t, `{"max_vms":3,"cpus":4,"memory_mb":8192}`)
	writePolicy(t, path, `{"max_vms":`)
	w.reload()
	writePolicy(t, path, `{"max_vms":-1,"cpus":4,"memory_mb":8192}`)
	w.reload()
	if len(*applied) != 0 {
		t.Fatalf("a broken policy was applied: %+v", *applied)
	}
}

func TestWhatOnlyAFreshAgentCanChangeIsSaidOnce(t *testing.T) {
	w, path, applied := watching(t, `{"max_vms":2,"cpus":4,"memory_mb":8192,"cache_dir":"/a"}`)
	writePolicy(t, path, `{"max_vms":2,"cpus":4,"memory_mb":8192,"cache_dir":"/b","tasks":{"t":{"command":["/bin/true"]}}}`)
	w.reload()
	if len(*applied) != 1 {
		t.Fatalf("changes applied: %d", len(*applied))
	}
	ch := (*applied)[0]
	if ch.Machine.CacheDir != "/a" || len(ch.Machine.Tasks) != 1 {
		t.Fatalf("applied %+v", ch.Machine)
	}
	if !slices.Contains(ch.Fixed, "cache_dir") || len(ch.Fixed) != 2 {
		t.Fatalf("what waits for a fresh agent: %v", ch.Fixed)
	}
	// Another change, with the same still waiting, does not ask again.
	writePolicy(t, path, `{"max_vms":3,"cpus":4,"memory_mb":8192,"cache_dir":"/b","tasks":{"t":{"command":["/bin/true"]}}}`)
	w.reload()
	if len(*applied) != 2 || (*applied)[1].Fixed != nil || (*applied)[1].Machine.MaxVMs != 3 {
		t.Fatalf("second change: %+v", (*applied)[1])
	}
}
