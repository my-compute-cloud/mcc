package config

import (
	"crypto/sha256"
	"errors"
	"os"
	"reflect"
	"slices"
)

// KeepFixed is next with what the agent sets up only when it starts kept as running has it,
// and the names of what next would have changed of that. Everything else in a policy can take
// effect while the agent runs.
//
// Fixed are: the job caches, which are opened with their directory, scope and size; the Nix
// store shared with jobs; what images are prepared with (Xcode, preloaded container images);
// the shared Actions runner, which is kept current from the start; work on the host itself,
// which is set up in its directory and account; the task output store and its listener; and
// how long an upgrade waits; and the tailscale CLI's path.
func KeepFixed(running, next Policy) (Policy, []string) {
	var fixed []string
	keep := func(name string, changed bool, restore func()) {
		if changed {
			fixed = append(fixed, name)
			restore()
		}
	}
	r, n := running, &next
	keep("cache_dir", r.CacheDir != n.CacheDir, func() { n.CacheDir = r.CacheDir })
	keep("cache_scope", r.CacheScope != n.CacheScope, func() { n.CacheScope = r.CacheScope })
	keep("cache_max_gb", r.CacheMaxGB != n.CacheMaxGB, func() { n.CacheMaxGB = r.CacheMaxGB })
	keep("share_nix_store", r.ShareNixStore != n.ShareNixStore, func() { n.ShareNixStore = r.ShareNixStore })
	keep("xcode", r.Xcode != n.Xcode, func() { n.Xcode = r.Xcode })
	keep("xcode_metal_toolchain", r.MetalToolchainEnabled() != n.MetalToolchainEnabled(), func() { n.XcodeMetalToolchain = r.XcodeMetalToolchain })
	keep("preload_images", !slices.Equal(r.PreloadImages, n.PreloadImages), func() { n.PreloadImages = r.PreloadImages })
	keep("shared_runner", r.SharedRunnerEnabled() != n.SharedRunnerEnabled(), func() { n.SharedRunner = r.SharedRunner })
	keep("host_tasks.enabled", r.HostTasks.Enabled != n.HostTasks.Enabled, func() { n.HostTasks.Enabled = r.HostTasks.Enabled })
	keep("host_tasks.dir", r.HostTasks.Dir != n.HostTasks.Dir, func() { n.HostTasks.Dir = r.HostTasks.Dir })
	keep("host_tasks.workspace", r.HostTasks.Workspace != n.HostTasks.Workspace, func() { n.HostTasks.Workspace = r.HostTasks.Workspace })
	keep("host_tasks.github_runner", r.HostTasks.GitHubRunner != n.HostTasks.GitHubRunner, func() { n.HostTasks.GitHubRunner = r.HostTasks.GitHubRunner })
	keep("host_tasks.user", r.HostTasks.User != n.HostTasks.User, func() { n.HostTasks.User = r.HostTasks.User })
	keep("host_tasks.allow_same_user", r.HostTasks.AllowSameUser != n.HostTasks.AllowSameUser, func() { n.HostTasks.AllowSameUser = r.HostTasks.AllowSameUser })
	// Only whether uploads are allowed is looked at for each task; the rest is the store's.
	upload := n.TaskOutput.Upload
	keep("task_output", !reflect.DeepEqual(withUpload(r.TaskOutput, upload), n.TaskOutput), func() { n.TaskOutput = withUpload(r.TaskOutput, upload) })
	keep("upgrade_wait_minutes", r.UpgradeWait() != n.UpgradeWait(), func() { n.UpgradeWaitMinutes = r.UpgradeWaitMinutes })
	// The tailscale CLI is found when the agent starts.
	if cli := tailscaleCLI(r); cli != tailscaleCLI(*n) {
		fixed = append(fixed, "tailnet.tailscale")
		if n.Tailnet != nil {
			t := *n.Tailnet
			t.Tailscale = cli
			n.Tailnet = &t
		}
	}
	return next, fixed
}

func tailscaleCLI(p Policy) string {
	if p.Tailnet == nil {
		return ""
	}
	return p.Tailnet.Tailscale
}

func withUpload(o TaskOutput, upload bool) TaskOutput {
	o.Upload = upload
	return o
}

// KeepsOutput says whether a host under this policy keeps what work prints: it does when the
// policy declares tasks or allows scripts. The store is set up when the agent starts, so a
// policy that would start keeping output needs a fresh agent.
func (p Policy) KeepsOutput() bool {
	return len(p.Tasks) > 0 || p.WorkloadAllowed("script")
}

// FilesDigest is a digest of what is in the files at paths now, a missing file counting as
// empty and different from one that is there and empty. Two digests differ when any file did.
func FilesDigest(paths []string) ([32]byte, error) {
	h := sha256.New()
	for _, p := range paths {
		b, err := os.ReadFile(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			h.Write([]byte{0})
		case err != nil:
			return [32]byte{}, err
		default:
			sum := sha256.Sum256(b)
			h.Write([]byte{1})
			h.Write(sum[:])
		}
	}
	var d [32]byte
	copy(d[:], h.Sum(nil))
	return d, nil
}
