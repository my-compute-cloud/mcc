//go:build darwin

package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/tart"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// TestRealTartSaveWindow warns tasks in a real Linux guest that their time limit is near: one
// saves its work to the hand-off directory and chooses its exit code, one is ended by the
// signal. The image must be prepared already, as the host's agent prepares it. No agent is
// run, so nothing but the test's own VM is made or deleted:
//
//	MCC_TART_LINUX_IMAGE=ghcr.io/my-compute-cloud/ubuntu-runner:24.04 \
//	  go test -run RealTartSaveWindow -v -timeout 10m ./internal/agent
func TestRealTartSaveWindow(t *testing.T) {
	source := os.Getenv("MCC_TART_LINUX_IMAGE")
	if source == "" {
		t.Skip("MCC_TART_LINUX_IMAGE is not set")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ex := tart.New(log)
	ex.Dir = t.TempDir()
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "ubuntu", Source: source, Platform: "linux"}
	if !ex.Ready(ctx, img) {
		t.Fatal("the image is not prepared; let the agent prepare it first")
	}
	files := t.TempDir()
	h, err := ex.Start(ctx, "save-window-test", img, executor.StartOptions{
		SharedDirs: map[string]executor.SharedDir{taskShare: {Path: files, Writable: true}},
	})
	defer func() { _ = ex.Stop(context.Background(), h) }()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{Policy: config.DefaultPolicy(), Executor: ex, Log: log}).clouds[0]
	run := func(script string) (*assignment, bool, string) {
		if _, err := ex.Exec(ctx, h, executor.Command{Script: "rm -rf " + taskPIDFile + "*"}); err != nil {
			t.Fatal(err)
		}
		spec := config.Task{Command: []string{"/bin/bash", "-c", script}, SaveSeconds: 5, TimeoutSeconds: 10}
		var m protocol.Start
		m.Workload.Kind, m.Workload.Task = workloadTask, "agent"
		as := &assignment{id: "save", cancel: func() {}, tl: newTimeline()}
		limits := taskLimits(spec, m.Workload)
		cmd := taskCommand(m.Workload, spec, &taskHooks{dir: files}, guestTaskFiles("linux"), writeTaskPID, limits)
		began := time.Now()
		ran, reason := c.runToExit(ctx, as, m, log, ex, h, cmd, limits, true)
		t.Logf("after %s: ran %v, exit code %d, code %q, reason %q", time.Since(began).Round(time.Millisecond), ran, as.exitCode, as.code, reason)
		return as, ran, reason
	}

	as, ran, _ := run(`trap 'echo "$MCC_SAVE_SECONDS" > "$MCC_TASK_FILES/saved"; kill $!; exit 7' TERM; sleep 60 & wait`)
	if !ran || as.exitCode != 7 {
		t.Errorf("the task that saves: ran %v, exit code %d", ran, as.exitCode)
	}
	if b, _ := os.ReadFile(filepath.Join(files, "saved")); string(b) != "5\n" {
		t.Errorf("it saved %q", b)
	}
	as, ran, reason := run("exec sleep 60")
	if ran || as.code != codeTimeout || !strings.Contains(reason, "was near") {
		t.Errorf("the task that does not: ran %v, code %q, reason %q", ran, as.code, reason)
	}
}
