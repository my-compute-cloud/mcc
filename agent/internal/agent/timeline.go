package agent

import (
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// The stages of getting a runner from "start" to its job, in the order they happen. A VM's
// executor names its own (clone, boot); the rest are the agent's.
const (
	stagePrepare = "prepare" // checking that the image is ready, and preparing it if not
	stageShares  = "shares"  // the job's cache, and the copy of the host's Nix database
	stageStart   = "start"   // starting the machine, for an executor that names no stages
	// In the guest, told apart by what the entry command and the runner print.
	stageRunnerCopy    = "runner_copy"    // getting the host's runner into the guest
	stageNixSetup      = "nix_setup"      // pointing the guest's Nix at the host's store and cache
	stageRunnerConnect = "runner_connect" // the runner starting and opening its session with GitHub
	stageJobWait       = "job_wait"       // the runner listening, until GitHub hands it the job
)

// stageMarker begins a line the entry command prints as it starts a stage. Only lines printed
// before the runner takes a job are read for it, so nothing a job prints is taken for one.
const stageMarker = "mcc-stage: "

var stageName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// The runner prints this when it has a session with GitHub and waits for a job.
const listeningMarker = "Listening for Jobs"

// timeline records how long each stage of an assignment's start took, so that a job that was
// slow to start can be explained: the stages go into the agent's log and to the control plane.
type timeline struct {
	mu     sync.Mutex
	begun  time.Time
	stages []protocol.StageTiming
	cur    string
	since  time.Time
}

func newTimeline() *timeline { return &timeline{begun: time.Now()} }

// stage ends the stage in progress and begins the one named; "" only ends.
func (t *timeline) stage(name string) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	// A stage of under a millisecond is left out: it says nothing, and an executor that names
	// its own stages leaves such a one behind where it took over.
	if d := now.Sub(t.since); t.cur != "" && d >= time.Millisecond {
		t.stages = append(t.stages, protocol.StageTiming{Stage: t.cur, Ms: int(d.Milliseconds())})
	}
	t.cur, t.since = name, now
}

// list is the stages that have ended, in order.
func (t *timeline) list() []protocol.StageTiming {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]protocol.StageTiming(nil), t.stages...)
}

// attrs is the same for a log line: the time since the assignment arrived, and each stage.
func (t *timeline) attrs() []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	stages := make([]any, 0, len(t.stages))
	for _, s := range t.stages {
		stages = append(stages, slog.Int(s.Stage, s.Ms))
	}
	return []any{"total_ms", time.Since(t.begun).Milliseconds(), slog.Group("stage_ms", stages...)}
}
