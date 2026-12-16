package tart

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// vmsOf is what the fake tart has now.
func vmsOf(t *testing.T, tt *Tart) map[string]bool {
	t.Helper()
	vms, err := tt.list(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, v := range vms {
		out[v.Name] = true
	}
	return out
}

// mark sets what the fake tart says of a VM: when it was last used, and whether it runs.
func mark(t *testing.T, tt *Tart, name string, accessed time.Time, running bool) {
	t.Helper()
	dir := filepath.Dir(tt.Bin)
	_ = os.MkdirAll(filepath.Join(dir, "accessed"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "running"), 0o755)
	if err := os.WriteFile(filepath.Join(dir, "accessed", name), []byte(accessed.UTC().Format(time.RFC3339)), 0o644); err != nil {
		t.Fatal(err)
	}
	if running {
		_ = os.WriteFile(filepath.Join(dir, "running", name), nil, 0o644)
	}
}

// What the agent made and no longer needs is deleted; nothing running, nothing work holds, and
// nothing of the owner's that the policy does not name.
func TestVMsNothingNeedsAreDeleted(t *testing.T) {
	tt, _ := stubTart(t)
	tt.Dir = t.TempDir()
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	named := protocol.ImageSpec{Name: "sequoia", Source: "ghcr.io/x/sequoia"}
	gone := protocol.ImageSpec{Name: "sonoma", Source: "ghcr.io/x/sonoma"}
	if err := tt.Prepare(ctx, named); err != nil {
		t.Fatal(err)
	}
	if err := tt.Prepare(ctx, gone); err != nil {
		t.Fatal(err)
	}
	old, recent := now.Add(-20*24*time.Hour), now.Add(-2*24*time.Hour)
	mark(t, tt, BaseName(named.Source), old, false)
	mark(t, tt, BaseName(gone.Source), old, false)
	// A base of an image no cloud names any more, but used lately: a job may still want it.
	_, _ = tt.run(ctx, "clone", "x", BaseName("ghcr.io/x/recent"))
	mark(t, tt, BaseName("ghcr.io/x/recent"), recent, false)

	// Job VMs: one whose work ended but whose deletion failed, one whose work still has it,
	// and one running for work of a previous agent.
	for _, id := range []string{"ended", "held", "running"} {
		if err := tt.record(VMName(id)); err != nil {
			t.Fatal(err)
		}
		_, _ = tt.run(ctx, "clone", "x", VMName(id))
		mark(t, tt, VMName(id), old, id == "running")
	}
	// The owner's: one the policy names and unused, one it names and running, one it does not
	// name, and one named like a job's VM that this agent did not write down.
	theirs := map[string]bool{"mcc-image-tahoe": false, "mcc-image-ubuntu": true, "my-vm": false, "mcc-f33a465d-4a18-4832-8999-3db707d5a8a8": false}
	for name, running := range theirs {
		_, _ = tt.run(ctx, "clone", "x", name)
		mark(t, tt, name, old, running)
	}

	r := executor.VMRetention{
		Held:             func(id string) bool { return id == "held" },
		Images:           []protocol.ImageSpec{named},
		BaseUnusedFor:    14 * 24 * time.Hour,
		OwnerVMs:         []string{"mcc-image-*"},
		OwnerVMUnusedFor: 14 * 24 * time.Hour,
		Now:              now,
	}
	got, err := tt.RetainVMs(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	left := vmsOf(t, tt)
	for name, want := range map[string]bool{
		BaseName(named.Source): true, BaseName(gone.Source): false, BaseName("ghcr.io/x/recent"): true,
		VMName("ended"): false, VMName("held"): true, VMName("running"): true,
		"mcc-image-tahoe": false, "mcc-image-ubuntu": true, "my-vm": true,
		"mcc-f33a465d-4a18-4832-8999-3db707d5a8a8": true,
	} {
		if left[name] != want {
			t.Errorf("%s: kept is %v, want %v", name, left[name], want)
		}
	}
	// The record of the deleted job VM goes with it.
	if tt.isRecorded(VMName("ended")) {
		t.Error("the record of a deleted job VM was kept")
	}
	reports := map[string]executor.VMReport{}
	for _, v := range got {
		reports[v.Name] = v
	}
	for name, want := range map[string]string{
		VMName("ended"):       "job:true:its work has ended",
		VMName("held"):        "job:false:its work has it",
		BaseName(gone.Source): "base:true:the base of no image a cloud names, unused for 20 days",
		"mcc-image-ubuntu":    "owner:false:listed in retention.owner_vms, running",
		"my-vm":               "other:false:not the agent's",
		"mcc-f33a465d-4a18-4832-8999-3db707d5a8a8": "other:false:named like a job's VM",
	} {
		v := reports[name]
		if got := v.Kind + ":" + map[bool]string{true: "true", false: "false"}[v.Removed] + ":" + v.Reason; !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if v := reports[BaseName(named.Source)]; v.SizeGB != 7 || v.LastUsed == nil || !v.LastUsed.Equal(old) {
		t.Errorf("sizes and times: %+v", v)
	}

	// Until every cloud has said which images it names, no base is deleted.
	mark(t, tt, BaseName("ghcr.io/x/recent"), old, false)
	r.Images = nil
	if _, err := tt.RetainVMs(ctx, r); err != nil {
		t.Fatal(err)
	}
	if !vmsOf(t, tt)[BaseName("ghcr.io/x/recent")] || !vmsOf(t, tt)[BaseName(named.Source)] {
		t.Error("a base was deleted before the clouds said which images they name")
	}
}

// A VM whose deletion could not be checked stays written down as the agent's, so that a later
// pass deletes it. It used to be forgotten, and left on the disk for good.
func TestAJobVMIsForgottenOnlyOnceItIsGone(t *testing.T) {
	tt, _ := stubTart(t)
	tt.Dir = t.TempDir()
	ctx := context.Background()
	image := protocol.ImageSpec{Name: "sequoia", Source: "ghcr.io/x/y"}
	if err := tt.Prepare(ctx, image); err != nil {
		t.Fatal(err)
	}
	h, err := tt.Start(ctx, "job1", image, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	failing := filepath.Join(filepath.Dir(tt.Bin), "list-fails")
	_ = os.WriteFile(failing, nil, 0o644)
	if err := tt.Stop(ctx, h); err == nil {
		t.Fatal("Stop said it was done though tart could not say whether the VM was there")
	}
	if !tt.isRecorded(h.Name) {
		t.Fatal("the VM was forgotten while it was still there")
	}
	_ = os.Remove(failing)
	if _, err := tt.RetainVMs(ctx, executor.VMRetention{Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if vmsOf(t, tt)[h.Name] || tt.isRecorded(h.Name) {
		t.Fatal("the next pass left the VM")
	}
}
