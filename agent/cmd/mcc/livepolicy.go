package main

import (
	"context"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/agent"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
)

// policyCheckEvery is how often the agent looks at its policy files for a change.
const policyCheckEvery = 5 * time.Second

// policyWatch puts a policy its owner changed in force while the agent runs, without starting it
// again: the machine's policy file and each cloud's. A policy that cannot be read is not used,
// and the agent keeps the one it has until the file is fixed.
type policyWatch struct {
	dir    string
	clouds []string
	// apply puts a changed policy in force: the agent's ApplyPolicy.
	apply func(agent.PolicyChange)
	log   *slog.Logger
	// level is the agent's log level, and verbose says -v asked for debug logging whatever
	// the policy says.
	level   *slog.LevelVar
	verbose bool
	// started is the machine's policy and each cloud's as the agent started with them: what it
	// set up then cannot change until it starts again (config.KeepFixed).
	started       config.Policy
	startedClouds map[string]config.Policy
	// now is the policy in force.
	now       config.Policy
	nowClouds map[string]config.Policy
	// pending is what the agent will apply only when it starts again, so that it is said once.
	pending []string
}

func (w *policyWatch) paths() []string {
	out := []string{config.PolicyPath(w.dir)}
	for _, name := range w.clouds {
		if name != config.DefaultCloud {
			out = append(out, config.CloudPolicyPath(w.dir, name))
		}
	}
	return out
}

// run looks at the files until ctx ends.
func (w *policyWatch) run(ctx context.Context) {
	every := policyCheckEvery
	if d, err := time.ParseDuration(os.Getenv("MCC_POLICY_CHECK")); err == nil && d > 0 {
		every = d
	}
	last, err := config.FilesDigest(w.paths())
	if err != nil {
		w.log.Warn("the policy files cannot be read; a change to them will be noticed once they can be", "err", err)
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		d, err := config.FilesDigest(w.paths())
		if err != nil || d == last {
			continue
		}
		last = d
		w.reload()
	}
}

// reload reads the policy files and applies what changed.
func (w *policyWatch) reload() {
	machine, err := config.LoadPolicy(w.dir)
	if err != nil {
		w.log.Error("the policy changed but cannot be used; the agent keeps the one it has", "file", config.PolicyPath(w.dir), "err", err)
		return
	}
	machine, fixed := config.KeepFixed(w.started, machine)
	clouds := map[string]config.Policy{}
	keepsOutput, keptOutput := false, false
	for _, name := range w.clouds {
		p, err := config.LoadCloudPolicy(w.dir, name, machine)
		if err != nil {
			w.log.Error("the policy changed but cannot be used; the agent keeps the one it has", "cloud", name, "err", err)
			return
		}
		p, f := config.KeepFixed(w.startedClouds[name], p)
		for _, field := range f {
			if name != config.DefaultCloud {
				field = name + ": " + field
			}
			if !slices.Contains(fixed, field) {
				fixed = append(fixed, field)
			}
		}
		clouds[name] = p
		keepsOutput = keepsOutput || p.KeepsOutput()
		keptOutput = keptOutput || w.startedClouds[name].KeepsOutput()
	}
	if keepsOutput && !keptOutput {
		// The agent started with nowhere to keep output. Tasks and scripts run meanwhile; what
		// they print is not kept until it starts again.
		fixed = append(fixed, "task output (tasks or scripts, where there were none)")
	}

	if machine.LogLevel == "debug" || w.verbose {
		w.level.Set(slog.LevelDebug)
	} else {
		w.level.Set(slog.LevelInfo)
	}
	newFixed := !reflect.DeepEqual(fixed, w.pending) && len(fixed) > 0
	if reflect.DeepEqual(machine, w.now) && reflect.DeepEqual(clouds, w.nowClouds) && !newFixed {
		return
	}
	w.now, w.nowClouds, w.pending = machine, clouds, fixed
	ch := agent.PolicyChange{Machine: machine, Clouds: clouds, Resources: resources(machine)}
	if newFixed {
		ch.Fixed = fixed
	}
	w.apply(ch)
}
