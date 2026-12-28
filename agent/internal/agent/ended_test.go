package agent

import (
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// Work that ends after hello was written and before there is a connection to send on was in
// hello as running, so its final status is still owed.
func TestWorkThatEndsDuringTheHandshakeIsReported(t *testing.T) {
	f := fake.New()
	f.JobDuration = 500 * time.Millisecond
	cp, _, _, a := startTheAgent(t, config.DefaultPolicy(), f, func(*Options) {})
	<-cp.hellos
	cp.send(startMsg("h1"))
	cp.next(status("h1", "running"))

	untilEnded := func(protocol.Hello) {
		waitFor(t, "the job to finish", func() bool {
			w := a.Activity().Work
			return len(w) == 1 && w[0].State == protocol.AgentAssignmentStateFinished
		})
	}
	cp.beforeWelcome.Store(&untilEnded)
	cp.dropConnection()
	h := <-cp.hellos
	if len(h.Assignments) != 1 || h.Assignments[0].State != protocol.AgentAssignmentStateRunning {
		t.Fatalf("the job was to be running when hello was written: %+v", h.Assignments)
	}
	cp.next(status("h1", "finished"))
	waitFor(t, "the agent to be idle", a.Idle)
}

func TestHeartbeatsListWhatTheHostHas(t *testing.T) {
	f := fake.New()
	f.JobDuration = 1500 * time.Millisecond
	cp, _, _ := startAgentOpts(t, config.DefaultPolicy(), f, func(o *Options) { o.UsageEvery = time.Nanosecond })
	<-cp.hellos
	// list waits for a heartbeat that lists assignments as ok wants them.
	list := func(what string, ok func([]any) bool) {
		t.Helper()
		for deadline := time.After(5 * time.Second); ; {
			select {
			case m := <-cp.beats:
				has, said := m["has"].(map[string]any)
				if !said {
					t.Fatalf("a heartbeat with usage does not list assignments: %v", m)
				}
				if l, isList := has["assignments"].([]any); isList && ok(l) {
					return
				}
			case <-deadline:
				t.Fatalf("no heartbeat listed %s", what)
			}
		}
	}
	only := func(state string) func([]any) bool {
		return func(l []any) bool {
			if len(l) != 1 {
				return false
			}
			r := l[0].(map[string]any)
			return r["assignment_id"] == "l1" && r["state"] == state
		}
	}
	// None is said to be none: it is not the same as saying nothing.
	list("nothing", func(l []any) bool { return len(l) == 0 })
	cp.send(startMsg("l1"))
	list("the running job", only("running"))
	// How it ended is told again after its final status was sent.
	cp.next(status("l1", "finished"))
	list("the finished job", only("finished"))
}

func TestHowWorkEndedIsForgottenInTime(t *testing.T) {
	c := New(Options{Executor: fake.New()}).clouds[0]
	as := &assignment{id: "x", state: protocol.AgentAssignmentStateFailed, reason: "why", code: "c"}
	c.assignments["x"] = as
	for i := range endedTimes {
		r := c.reports()
		if len(r) != 1 || r[0].Reason != "why" || r[0].Code != "c" {
			t.Fatalf("telling %d: %+v", i, r)
		}
		c.toldEnded(r)
	}
	if r := c.reports(); len(r) != 0 || len(c.ended) != 0 {
		t.Fatalf("still told: %+v", r)
	}
}
