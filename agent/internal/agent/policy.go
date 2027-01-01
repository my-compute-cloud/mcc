package agent

import (
	"slices"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// policyReport is the owner's policy as the control plane is told it, with each default
// filled in so that the report says what the host does, not what its file leaves out.
//
// The control plane cannot change any of it, and the agent refuses what breaks it whatever
// the control plane believes. It is told so that it does not send work that would be
// refused, and so that the account can see what each host accepts.
//
// Left out on purpose: paths on the host (the cache directory, Xcode) and the commands and
// environment of declared tasks, which may hold what the owner would not want to leave the
// machine. The names of the tasks travel with the host's capacity.
func policyReport(p config.Policy, isolationOK bool) protocol.HostPolicy {
	cache := ""
	if p.CacheDir != "" {
		cache = p.CacheScope
		if cache == "" {
			cache = "runner"
		}
	}
	most := p.MaxVMs
	if most == config.NoLimit {
		most = -1
	}
	return protocol.HostPolicy{
		MaxVms:            most,
		AllowedImages:     slices.Clone(p.AllowedImages),
		ExcludedImages:    slices.Clone(p.ExcludedImages),
		AllowedGithubUrls: slices.Clone(p.AllowedGitHubURLs),
		// Always the whole list, never left out: an empty one is a host that takes declared
		// tasks only, which the control plane must not read as the default.
		AllowedWorkloads: p.Workloads(),
		ActiveHours:      p.ActiveHours,
		Cpus:             p.CPUs,
		MemoryMb:         p.MemoryMB,
		DiskGb:           p.DiskGB,
		// What the host does, not what the file asks for: without Softnet a VM shares the
		// host's network whatever the policy says.
		IsolateNetwork:          p.NetworkIsolation() && isolationOK,
		RequireNetworkIsolation: p.RequireNetworkIsolation,
		SharedRunner:            p.SharedRunnerEnabled(),
		ImageRefreshHours:       p.ImageRefreshHours,
		Cache:                   cache,
		CacheMaxGb:              p.CacheMaxGB,
		ShareNixStore:           p.ShareNixStore,
		HostTasks:               p.HostTasks.Enabled,
		UpgradeWaitMinutes:      int(p.UpgradeWait().Minutes()),
	}
}

// tailnetReport is what the cloud is told of the tailnet section, if it names that cloud. The
// routes are never nil, so that a section with none is still told.
func tailnetReport(t *config.Tailnet) protocol.TailnetPolicy {
	if t == nil {
		return protocol.TailnetPolicy{}
	}
	return protocol.TailnetPolicy{Routes: append([]string{}, t.Routes...), ExitNode: t.ExitNode}
}

// policyReport is the cloud's policy as its control plane is told it, with what the machine can
// do in place of what the file asks where the two differ.
func (c *cloud) policyReport() protocol.HostPolicy {
	r := policyReport(c.policy(), c.isolationOK)
	r.WarmVms = c.a.warmMax()
	// Only the cloud the section names is told, and only if this agent can drive tailscale.
	if c.o.Tailnet != nil {
		r.Tailnet = tailnetReport(c.policy().TailnetFor(c.name))
	}
	return r
}
