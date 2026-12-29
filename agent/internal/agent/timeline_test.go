package agent

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

func stagesOf(m map[string]any) string {
	var names []string
	list, _ := m["timings"].([]any)
	for _, t := range list {
		names = append(names, fmt.Sprint(t.(map[string]any)["stage"]))
	}
	return strings.Join(names, " ")
}

// beforeTheMachine matches the agent's own stages before the machine's. With nothing to prepare or
// share each is normally too short to be kept, but on a slow machine any of them may not be.
const beforeTheMachine = `^(prepare )?(shares )?(start )?`

var (
	stagesWithRunning = regexp.MustCompile(beforeTheMachine + `clone boot$`)
	stagesAtTheEnd    = regexp.MustCompile(beforeTheMachine + `clone boot runner_copy nix_setup runner_connect job_wait$`)
)

// What a job waited for on the way to its runner is told to the control plane stage by stage:
// the machine's stages with "running", and those in the guest with the last status.
func TestTheStagesOfAStartAreReported(t *testing.T) {
	f := fake.New()
	f.TakeJob = true
	f.Pace = 3 * time.Millisecond
	f.Says = []string{
		stageMarker + stageNixSetup,
		stageMarker + stageRunnerConnect,
		"2026-11-20 05:25:10Z: " + listeningMarker,
	}
	cp, _, _ := startAgent(t, config.DefaultPolicy(), f)
	<-cp.hellos
	cp.send(startMsg("a1"))

	running := cp.next(status("a1", "running"))
	if got := stagesOf(running); !stagesWithRunning.MatchString(got) {
		t.Fatalf("stages with running: %q", got)
	}
	finished := cp.next(status("a1", "finished"))
	if got := stagesOf(finished); !stagesAtTheEnd.MatchString(got) {
		t.Fatalf("stages with the last status: %q", got)
	}
	for _, s := range finished["timings"].([]any) {
		if ms := s.(map[string]any)["ms"].(float64); ms < 1 || ms > 5000 {
			t.Fatalf("a stage of %v ms: %v", ms, s)
		}
	}
}

// A stage too short to mean anything is left out, and a stage's name is one of a plain few
// characters, whatever the guest printed.
func TestOnlyStagesWorthTheNameAreKept(t *testing.T) {
	tl := newTimeline()
	tl.stage("boot")
	time.Sleep(2 * time.Millisecond)
	tl.stage("") // too short a stage to keep follows
	tl.stage("blink")
	tl.stage("")
	got := tl.list()
	if len(got) != 1 || got[0].Stage != "boot" || got[0].Ms < 2 {
		t.Fatalf("stages %+v", got)
	}
	for _, bad := range []string{"", "Boot", "a b", "x;rm", strings.Repeat("a", 40)} {
		if stageName.MatchString(bad) {
			t.Fatalf("%q passes for a stage name", bad)
		}
	}
}
