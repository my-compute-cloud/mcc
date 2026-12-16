package tart

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
)

// RetainVMs deletes the VMs this agent no longer needs, and says what it found of every VM on
// the host. A running VM is never deleted, and neither is one whose work is held.
//
//   - A job's VM (one the agent wrote down as its own) whose work has ended. Stop deletes it
//     when the work ends; this is for one whose deletion failed then, which would otherwise wait
//     for the agent to restart.
//   - A base that is the base of no image a cloud names now, once no VM has been cloned from it
//     for BaseUnusedFor: one of an image the account no longer has, one from before the host's
//     additions changed (another Xcode), or one a build left half made.
//   - A VM of the owner's whose name the policy lists, once it has been unused that long.
//
// Everything else is the owner's and is only reported.
func (t *Tart) RetainVMs(ctx context.Context, r executor.VMRetention) ([]executor.VMReport, error) {
	// No base is made or replaced meanwhile.
	t.prepMu.Lock()
	defer t.prepMu.Unlock()
	vms, err := t.list(ctx)
	if err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, name := range t.recorded() {
		ours[name] = true
	}
	keep := map[string]bool{}
	basesKnown := r.Images != nil
	for _, img := range r.Images {
		name, err := t.base(ctx, img)
		if err != nil {
			// Which base an image has cannot be told: none is deleted.
			basesKnown = false
			break
		}
		keep[name] = true
	}
	t.mu.Lock()
	booted := map[string]bool{}
	for name := range t.running {
		booted[name] = true
	}
	t.mu.Unlock()

	out := make([]executor.VMReport, 0, len(vms))
	for _, v := range vms {
		rep := executor.VMReport{Name: v.Name, Kind: "other", SizeGB: v.Size, DiskGB: v.Disk, Running: v.Running || booted[v.Name]}
		if !v.Accessed.IsZero() {
			a := v.Accessed
			rep.LastUsed = &a
		}
		unused := func(d time.Duration) (bool, string) {
			switch {
			case rep.Running:
				return false, "running"
			case d <= 0:
				return false, "kept for good by the policy"
			case v.Accessed.IsZero():
				return false, "Tart does not say when it was last used"
			case r.Now.Sub(v.Accessed) < d:
				return false, fmt.Sprintf("used within %s", daysOf(d))
			}
			return true, fmt.Sprintf("unused for %s", daysOf(r.Now.Sub(v.Accessed)))
		}
		var remove bool
		switch {
		case ours[v.Name]:
			rep.Kind = "job"
			switch {
			case r.Held != nil && r.Held(strings.TrimPrefix(v.Name, jobPrefix)):
				rep.Reason = "its work has it"
			case rep.Running:
				rep.Reason = "running"
			default:
				remove, rep.Reason = true, "its work has ended"
			}
		case strings.HasPrefix(v.Name, basePrefix):
			rep.Kind = "base"
			switch {
			case keep[v.Name]:
				rep.Reason = "the base of an image a cloud names"
			case !basesKnown:
				rep.Reason = "not every cloud has said which images it names yet"
			default:
				var why string
				remove, why = unused(r.BaseUnusedFor)
				rep.Reason = "the base of no image a cloud names, " + why
			}
		case matchesAny(r.OwnerVMs, v.Name):
			rep.Kind = "owner"
			var why string
			remove, why = unused(r.OwnerVMUnusedFor)
			rep.Reason = "listed in retention.owner_vms, " + why
		case jobLike.MatchString(v.Name):
			rep.Reason = "named like a job's VM, but not one this agent wrote down as its own: delete it yourself if it is"
		default:
			rep.Reason = "not the agent's"
		}
		if remove {
			var err error
			if rep.Kind == "job" {
				err = t.Stop(ctx, executor.Handle{AssignmentID: strings.TrimPrefix(v.Name, jobPrefix), Name: v.Name})
			} else {
				_, err = t.run(ctx, "delete", v.Name)
			}
			if err != nil {
				rep.Reason += "; deleting it failed: " + err.Error()
			} else {
				rep.Removed = true
				t.Log.Info("deleted a VM nothing needs any more", "vm", v.Name, "kind", rep.Kind, "size_gb", v.Size, "why", rep.Reason)
			}
		}
		out = append(out, rep)
	}
	return out, nil
}

// jobLike is the name of a job's VM: an assignment's id, or a warm VM's.
var jobLike = regexp.MustCompile(`^mcc-(warm-[0-9a-f]{12}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

func matchesAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

func daysOf(d time.Duration) string {
	n := int(d.Round(time.Hour).Hours()) / 24
	if n == 1 {
		return "1 day"
	}
	if n == 0 {
		return fmt.Sprintf("%d hours", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%d days", n)
}
