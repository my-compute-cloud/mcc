package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

// savePolicy is a host that runs one task, whose request will ask for a limit of two seconds:
// half of that, one second, is then for saving.
func savePolicy(t *testing.T, body string) config.Policy {
	t.Helper()
	p := taskPolicy(t, filepath.Join(t.TempDir(), "r"), body)
	task := p.Tasks["build"]
	task.SaveSeconds = 600
	p.Tasks["build"] = task
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestATaskOnTheHostIsToldToSaveItsWorkBeforeItsLimit(t *testing.T) {
	saved := filepath.Join(t.TempDir(), "saved")
	// The child would end at a signal to the whole group, and then say nothing.
	p := savePolicy(t, `(trap 'echo child told >> "`+saved+`"; exit' TERM; while :; do sleep 0.05; done) & child=$!
trap 'echo "saved with $MCC_SAVE_SECONDS s" >> "`+saved+`"; kill -9 $child; exit 7' TERM
wait`)
	cp, _, _ := startHostAgent(t, p, oneRunner(""))
	<-cp.hellos
	cp.send(taskStart("t1", "build", nil, 2))
	cp.next(status("t1", "running"))
	if m := cp.next(status("t1", "finished")); m["exit_code"] != float64(7) {
		t.Fatalf("status %v", m)
	}
	if b, _ := os.ReadFile(saved); string(b) != "saved with 1 s\n" {
		t.Errorf("the task left %q", b)
	}
}

func TestAWarnedTaskThatDoesNotSaveItselfTimedOut(t *testing.T) {
	for name, c := range map[string]struct{ body, reason string }{
		"the warning ends it": {"exec sleep 30", "was near"},
		"it does not end":     {"trap '' TERM; sleep 30", "stopped after its time limit of 2s"},
	} {
		t.Run(name, func(t *testing.T) {
			cp, _, px := startHostAgent(t, savePolicy(t, c.body), oneRunner(""))
			px.Grace = 100 * time.Millisecond
			<-cp.hellos
			cp.send(taskStart("t1", "build", nil, 2))
			if m := cp.next(status("t1", "failed")); m["code"] != "timeout" || !strings.Contains(m["reason"].(string), c.reason) {
				t.Fatalf("status %v", m)
			}
		})
	}
}

func TestATaskInAVMIsWarnedFromInsideIt(t *testing.T) {
	f := fake.New()
	f.ExitCode = 7
	warned := make(chan string, warnTries)
	tries := 0
	f.Answer = func(h executor.Handle, script string) (string, int, bool) {
		if script != warnScript {
			return "", 0, false
		}
		tries++
		if tries == 1 {
			return "cat: no such file", 1, true // the guest was not ready
		}
		warned <- h.AssignmentID
		return "", 0, true
	}
	f.During = func(executor.Handle, string) {
		select {
		case <-warned:
		case <-time.After(10 * time.Second):
		}
	}
	p := savePolicy(t, "")
	cp, _, _ := startAgent(t, p, f)
	<-cp.hellos
	m := vmTaskStart("v1", "build", "", nil)
	m["workload"].(map[string]any)["timeout_seconds"] = 4
	cp.send(m)
	if m := cp.next(status("v1", "finished")); m["exit_code"] != float64(7) {
		t.Fatalf("status %v", m)
	}
	entry, _, _ := f.Given("v1")
	for _, want := range []string{"export MCC_SAVE_SECONDS='2'\n", "echo $$ > " + taskPIDFile + "\nexec "} {
		if !strings.Contains(entry, want) {
			t.Errorf("want %q in entry command:\n%s", want, entry)
		}
	}
	if tries != 2 {
		t.Errorf("asked the guest %d times, want 2", tries)
	}
}

func TestATaskWithoutASaveWindowIsNotWarned(t *testing.T) {
	entry := taskEntry(config.Task{Command: []string{"/bin/x"}}, nil, "", "", 0)
	if entry != "exec '/bin/x'\n" {
		t.Errorf("entry command %q", entry)
	}
	c := &cloud{}
	if c.warnBeforeLimit(context.Background(), fake.New(), executor.Handle{}, runLimits{limit: time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))() {
		t.Error("it was warned")
	}
}

func TestTheSaveWindowIsAtMostHalfOfTheLimit(t *testing.T) {
	for save, ok := range map[int]bool{-1: false, 0: true, 1800: true, 1801: false} {
		p := config.DefaultPolicy()
		p.Tasks = map[string]config.Task{"x": {Command: []string{"/bin/x"}, SaveSeconds: save}}
		if err := p.Validate(); (err == nil) != ok {
			t.Errorf("save_seconds %d of an hour: %v", save, err)
		}
	}
}
