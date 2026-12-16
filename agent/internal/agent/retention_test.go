package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/cache"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// retainingAgent is an agent with a job cache, slots and a report directory, not connected to
// anything.
func retainingAgent(t *testing.T) (*Agent, *cache.Manager, string) {
	t.Helper()
	root := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	jobs := cache.New(filepath.Join(root, "cache"), "", 0, log)
	policy := config.DefaultPolicy()
	policy.Retention.ReportDir = filepath.Join(root, "reports")
	a := New(Options{
		Policy:   policy,
		Executor: fake.New(),
		Cache:    jobs,
		SlotDir:  filepath.Join(root, "cache", "slots"),
		Log:      log,
	})
	return a, jobs, root
}

// A slot whose VM is gone is deleted, even one the job left read-only directories in, which
// stayed for good before. A slot a VM has, or is about to have, is kept.
func TestSlotsNoVMHasAreDeleted(t *testing.T) {
	a, _, _ := retainingAgent(t)
	w := a.warm
	held := filepath.Join(w.root, "warm-0123456789ab")
	w.hold(held)
	left := filepath.Join(w.root, "0f8e668f-34fe-412b-ac60-72613dd1702c")
	mod := filepath.Join(left, "cache", "go-mod", "golang.org", "x", "sys@v0.33.0")
	for _, d := range []string{held, mod} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mod, "go.mod"), make([]byte, 100), 0o444); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(mod, 0o555)

	r := w.retainSlots(time.Now())
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Error("a slot no VM has was kept")
	}
	if _, err := os.Stat(held); err != nil {
		t.Error("a slot a VM has was deleted")
	}
	if len(r.Removed) != 1 || r.Removed[0].Bytes != 100 || len(r.Kept) != 1 || r.Kept[0].Reason != "its VM has it" {
		t.Errorf("report: %+v", r)
	}
	// Once its VM is gone the slot goes, and is let go of.
	w.removeSlot(held)
	if _, err := os.Stat(held); !os.IsNotExist(err) || w.held[filepath.Base(held)] {
		t.Error("a slot was kept after its VM")
	}
}

// What the executor is told to keep: the VM of every piece of work that has not ended, every
// warm VM's, and the bases of the images the clouds name, once each cloud has named them.
func TestTheVMsOfWorkAndWarmVMsAreHeld(t *testing.T) {
	a, _, _ := retainingAgent(t)
	c := a.clouds[0]
	r := a.vmRetention(context.Background())
	if r.Images != nil {
		t.Errorf("bases were up for deletion before the cloud named its images: %v", r.Images)
	}
	c.applyConfig(context.Background(), nil, []protocol.ImageSpec{image})
	a.mu.Lock()
	c.assignments["running"] = &assignment{id: "running", state: protocol.AgentAssignmentStateRunning}
	c.assignments["ended"] = &assignment{id: "ended", state: protocol.AgentAssignmentStateFinished}
	a.mu.Unlock()
	a.warm.hold(filepath.Join(a.warm.root, "warm-0123456789ab"))
	r = a.vmRetention(context.Background())
	for id, want := range map[string]bool{"running": true, "ended": false, "warm-0123456789ab": true, "other": false} {
		if r.Held(id) != want {
			t.Errorf("held %s: %v", id, !want)
		}
	}
	if len(r.Images) != 1 || r.Images[0].Source != image.Source {
		t.Errorf("images: %v", r.Images)
	}
}

// Each pass writes what it did to latest.json, where whoever looks after the disk reads it,
// and keeps the reports of the last passes beside it.
func TestARetentionPassWritesItsReport(t *testing.T) {
	a, jobs, root := retainingAgent(t)
	dir, release, _ := jobs.Acquire("https://github.com/acme/game")
	release()
	if err := os.MkdirAll(filepath.Join(dir, "cargo-target", "darwin-arm64"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for i := 0; i < reportsKept+3; i++ {
		r := a.Retain(context.Background())
		r.Started = start.Add(time.Duration(i) * time.Hour)
		if err := a.writeRetentionReport(r); err != nil {
			t.Fatal(err)
		}
	}
	reports := filepath.Join(root, "reports")
	b, err := os.ReadFile(filepath.Join(reports, "latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version int `json:"version"`
		Policy  struct {
			CargoUnusedDays    float64 `json:"cargo_unused_days"`
			CargoMinStaleBytes int64   `json:"cargo_min_stale_bytes"`
			BaseUnusedDays     float64 `json:"base_unused_days"`
		} `json:"policy"`
		Caches []struct {
			Cloud string `json:"cloud"`
			Units []struct {
				Unit  string `json:"unit"`
				Parts []struct {
					Part string `json:"part"`
					Rule string `json:"rule"`
				} `json:"parts"`
			} `json:"units"`
		} `json:"caches"`
		Slots struct {
			Removed []any `json:"removed"`
		} `json:"slots"`
		VMs []any `json:"vms"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.Policy.CargoUnusedDays != 7 || got.Policy.CargoMinStaleBytes != 1e9 || got.Policy.BaseUnusedDays != 14 {
		t.Errorf("policy: %+v", got)
	}
	if len(got.Caches) != 1 || got.Caches[0].Cloud != config.DefaultCloud || len(got.Caches[0].Units) != 1 ||
		got.Caches[0].Units[0].Unit != "github.com+acme+game" || got.Caches[0].Units[0].Parts[0].Part != "cargo-target/darwin-arm64" {
		t.Errorf("caches: %s", b)
	}
	if got.Slots.Removed == nil || got.VMs == nil {
		t.Errorf("empty lists must be lists, for a reader: %s", b)
	}
	entries, _ := os.ReadDir(reports)
	if len(entries) != reportsKept+1 {
		t.Errorf("%d files kept, want the last %d passes and latest.json", len(entries), reportsKept)
	}
	if _, err := os.Stat(filepath.Join(reports, "retention-20261216T120000Z.json")); !os.IsNotExist(err) {
		t.Error("the oldest report was kept")
	}
}
