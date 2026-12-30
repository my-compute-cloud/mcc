package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// A draining agent takes no new work and lets what it has finish. It drains before it
// switches to a newer version of itself, when the host's owner asks it to, and while its disk
// is nearly full (disk.go).
//
// One thing is still taken while it drains for an upgrade alone. A task may wait for the CI of a
// pull request it opened, and if every host that runs that CI drains behind such a task, none of
// them would ever be idle. So the control plane may mark a GitHub job as awaited, and it runs, in
// a VM, of an image that is ready. The control plane marks none once no task holds the upgrade
// back, so the agent still comes to be idle.

// Why an agent is draining, as the control plane and `mcc check` are told.
const (
	DrainUpgrade = "upgrade" // a newer version is installed and waits for the agent to be idle
	DrainOwner   = "owner"   // the host's owner asked, with `mcc drain` or from the control plane
	DrainDisk    = "disk"    // a volume it keeps VMs or caches on is nearly full
)

// Drain stops the agent taking new work. A reason already there is kept: an upgrade that is
// waiting is not forgotten because the owner also asked, or the other way round.
func (a *Agent) Drain(reason string) {
	a.mu.Lock()
	already := a.draining[reason]
	a.draining[reason] = true
	ctx := a.runCtx
	a.mu.Unlock()
	if !already {
		a.log.Info("draining: no new work is taken, and what is running goes on", "why", reason)
		a.announce()
		// No job will take a warm VM now.
		a.refillWarm()
		if ctx != nil {
			go a.sayWhenDrained(ctx)
		}
	}
}

// sayWhenDrained tells every cloud once nothing is left in hand, for whoever waits for that to
// switch the machine off. Work that ends is told of anyway; an image whose fetch fails is not.
func (a *Agent) sayWhenDrained(ctx context.Context) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for a.Draining() != "" {
		if a.Idle() {
			a.announce()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// drained reports whether the agent drains and has nothing left in hand.
func (a *Agent) drained() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.drainingLocked() != "" && a.idleLocked()
}

// takesDrain reports whether this cloud may tell the machine to drain. A drain stops every
// cloud's work, so it is only for the first: the one the machine's own policy is about. That
// cloud gains nothing over its own work, which it could always withhold.
func (c *cloud) takesDrain() bool { return c.name == config.DefaultCloud }

// handleDrain is `mcc drain` or `mcc resume`, asked for through the control plane by someone who
// manages this host: for a machine that cannot be reached any other way.
func (c *cloud) handleDrain(m protocol.Drain) {
	if !c.takesDrain() {
		c.log.Warn("refusing to drain or resume: this cloud may not decide that for the machine")
		return
	}
	c.log.Info("told by the control plane", "drain", m.Drain)
	if m.Drain {
		c.a.Drain(DrainOwner)
	} else {
		c.a.Resume(DrainOwner)
	}
}

// Resume takes back one reason for draining. The agent takes work again once none is left.
func (a *Agent) Resume(reason string) {
	a.mu.Lock()
	was := a.draining[reason]
	delete(a.draining, reason)
	if reason == DrainUpgrade {
		a.leaving = false
	}
	left := len(a.draining)
	ctx := a.runCtx
	a.mu.Unlock()
	if !was {
		return
	}
	if left == 0 {
		a.log.Info("no longer draining")
		a.refillWarm()
		// Images that were asked for while draining were not started.
		if ctx != nil {
			for _, c := range a.clouds {
				c.prepareMissing(ctx)
			}
		}
	}
	a.announce()
}

// Draining is why the agent is draining, or "" if it is not. The owner's word is named first:
// it outlasts an upgrade (see drainedEnv) and a full disk, and only the owner takes it back.
// An upgrade comes before a full disk, as the one that ends by itself.
func (a *Agent) Draining() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.drainingLocked()
}

func (a *Agent) drainingLocked() string {
	for _, why := range []string{DrainOwner, DrainUpgrade, DrainDisk} {
		if a.draining[why] {
			return why
		}
	}
	return ""
}

// takesAwaited reports whether a job marked as awaited is taken although the agent drains.
func (c *cloud) takesAwaited() bool {
	c.mu.Lock()
	upgradeOnly := c.a.draining[DrainUpgrade] && len(c.a.draining) == 1 && !c.a.leaving
	c.mu.Unlock()
	return upgradeOnly && c.willing()
}

// takesNow reports whether this start is one that a draining agent takes.
func (c *cloud) takesNow(m protocol.Start) bool {
	if !m.Awaited || m.Isolation == protocol.IsolationHost || m.Workload.Kind != workloadGitHubRunner || !c.takesAwaited() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready[m.Image.Name] // no image is fetched while draining
}

// leaveIfIdle settles in one step that nothing is running and that nothing more is started, so
// that no work is taken by an agent that is about to replace itself.
func (a *Agent) leaveIfIdle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.leaving = a.idleLocked()
	return a.leaving
}

// Idle reports whether the agent has nothing in hand: no work, not even a final status still
// to be delivered, and no image being fetched or refreshed.
func (a *Agent) Idle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idleLocked()
}

func (a *Agent) idleLocked() bool {
	for _, c := range a.clouds {
		if len(c.assignments) > 0 {
			return false
		}
	}
	return len(a.preparing) == 0 && a.refreshing == 0
}

// WaitIdle returns nil once the agent is idle, or ctx's error.
func (a *Agent) WaitIdle(ctx context.Context) error {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		if a.Idle() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Activity is what the agent is doing, for its owner.
type Activity struct {
	Version string `json:"version"`
	// Executable is the file this agent runs from. Installed is false when its owner put a
	// build of their own in the service's place with `mcc use`.
	Executable string `json:"executable"`
	Installed  bool   `json:"installed"`
	// Connected is whether it has a connection to the control plane now: to every cloud's, on
	// a machine enrolled in several.
	Connected bool `json:"connected"`
	// Clouds are the clouds this machine is enrolled in.
	Clouds []ActivityCloud `json:"clouds"`
	Work   []ActivityWork  `json:"work"`
	// Preparing lists images being fetched or made ready.
	Preparing []string `json:"preparing"`
	// Draining is why it takes no new work, or "".
	Draining string `json:"draining"`
	Idle     bool   `json:"idle"`
}

// ActivityCloud is one enrollment and whether its control plane is connected.
type ActivityCloud struct {
	Name      string `json:"name"`
	Server    string `json:"server"`
	HostID    string `json:"host_id"`
	Connected bool   `json:"connected"`
	// Work is how much this cloud has running here.
	Work int `json:"work"`
}

// ActivityWork is one piece of work the agent has.
type ActivityWork struct {
	ID string `json:"id"`
	// Cloud is the name, on this machine, of the cloud it is for.
	Cloud string                        `json:"cloud"`
	State protocol.AgentAssignmentState `json:"state"`
	// Kind is "task", "script" or "job" (a GitHub Actions job).
	Kind string `json:"kind"`
	Task string `json:"task,omitempty"`
	// OnHost is true for work that runs on the host itself, not in a VM.
	OnHost bool `json:"on_host"`
}

func (a *Agent) Activity() Activity {
	executable, isInstalled := a.Running()
	a.mu.Lock()
	defer a.mu.Unlock()
	out := Activity{
		Version:    Version,
		Executable: executable,
		Installed:  isInstalled,
		Connected:  true,
		Clouds:     []ActivityCloud{},
		Work:       []ActivityWork{},
		Preparing:  []string{},
		Draining:   a.drainingLocked(),
		Idle:       a.idleLocked(),
	}
	for _, c := range a.clouds {
		out.Connected = out.Connected && c.conn != nil
		out.Clouds = append(out.Clouds, ActivityCloud{Name: c.name, Server: c.o.ServerURL, HostID: c.o.HostID, Connected: c.conn != nil, Work: len(c.assignments)})
		for _, as := range c.assignments {
			kind := "job"
			switch {
			case as.task != "":
				kind = "task"
			case as.script:
				kind = "script"
			}
			out.Work = append(out.Work, ActivityWork{ID: as.id, Cloud: c.name, State: as.state, Kind: kind, Task: as.task, OnHost: as.host})
		}
	}
	sort.Slice(out.Work, func(i, j int) bool { return out.Work[i].ID < out.Work[j].ID })
	for _, name := range a.preparing {
		out.Preparing = append(out.Preparing, name)
	}
	sort.Strings(out.Preparing)
	return out
}

// ControlHandler is what the agent serves to its owner on a socket only they can open:
//
//	GET  /v1/status   what the agent is doing (Activity)
//	POST /v1/drain    stop taking new work
//	POST /v1/resume   take work again
//	POST /v1/reload   start again once idle, to read what changed: a cloud enrolled, a policy
//	POST /v1/switch   become another build once idle: {"path": "...", "argv": [...]}; no path
//	                  means the installed agent
//
// Nothing outside the host reaches it. Of these, only draining and resuming can also be asked
// for through the control plane (handleDrain).
func (a *Agent) ControlHandler() http.Handler {
	answer := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.Activity())
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
		case r.Method == http.MethodPost && r.URL.Path == "/v1/drain":
			a.Drain(DrainOwner)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/resume":
			a.Resume(DrainOwner)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reload":
			if err := a.Reload(); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/switch":
			var req struct {
				Path string   `json:"path"`
				Argv []string `json:"argv"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
				http.Error(w, `{"error":"expected a JSON object"}`, http.StatusBadRequest)
				return
			}
			if err := a.RequestSwitch(req.Path, req.Argv); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		answer(w)
	})
}
