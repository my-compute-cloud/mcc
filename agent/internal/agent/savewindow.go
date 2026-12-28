package agent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// A run that reaches its time limit is killed, and in a VM what it had goes with the VM. An
// owner can keep the last part of the limit for saving (save_seconds on the task): when that
// part begins, the agent sends SIGTERM to the task's command, once, and leaves it to exit.

// taskPIDFile is where, in a VM, a task that is to be warned writes the id of its command.
const taskPIDFile = "/tmp/mcc-task.pid"

// writeTaskPID is the last thing a VM's entry command does before it becomes the task's.
const writeTaskPID = "echo $$ > " + taskPIDFile + "\n"

// warnScript warns the task from inside its VM. Asked again after an attempt whose answer was
// lost, it does nothing: a second SIGTERM often means "now".
const warnScript = `pid=$(cat ` + taskPIDFile + `) || exit 1
mkdir ` + taskPIDFile + `.warned 2>/dev/null || exit 0
kill -TERM "$pid"
`

// signalledTERM is how a shell, and tart exec, report a command that SIGTERM ended.
const signalledTERM = 128 + 15

const (
	// warnTries, warnTryLimit and warnRetryAfter are for a guest too busy to answer at once.
	warnTries      = 10
	warnTryLimit   = 30 * time.Second
	warnRetryAfter = time.Second
)

// runLimits is how long a run may last, and how much of that, at its end, is for saving.
type runLimits struct {
	limit, save time.Duration
}

// soonerLimit is the sooner of the owner's time limit and the request's.
func soonerLimit(limit time.Duration, w protocol.Workload) time.Duration {
	if t := time.Duration(w.TimeoutSeconds) * time.Second; t > 0 && t < limit {
		return t
	}
	return limit
}

func taskLimits(spec config.Task, w protocol.Workload) runLimits {
	limit := soonerLimit(spec.Timeout(), w)
	return runLimits{limit: limit, save: spec.Save(limit)}
}

// warnBeforeLimit warns the command that is about to run in h once only limits.save is left of
// its limit. The function it returns ends the wait and says whether the command was warned.
func (c *cloud) warnBeforeLimit(ctx context.Context, ex executor.Executor, h executor.Handle, limits runLimits, lg *slog.Logger) func() bool {
	if limits.save <= 0 {
		return func() bool { return false }
	}
	ctx, cancel := context.WithCancel(ctx)
	result := make(chan bool, 1)
	go func() {
		select {
		case <-ctx.Done():
			result <- false
			return
		case <-time.After(limits.limit - limits.save):
		}
		lg.Info("the time limit is near: telling the task to save its work", "limit", limits.limit, "left", limits.save)
		sent := false
		for try := 1; ; try++ {
			err := warn(ctx, ex, h)
			// An attempt cut short by the command's own end was very likely what ended it.
			sent = err == nil || ctx.Err() != nil
			if sent {
				break
			}
			lg.Warn("the task could not be told that its time limit is near", "err", err, "try", try)
			if try == warnTries {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(warnRetryAfter):
			}
			if ctx.Err() != nil {
				break
			}
		}
		result <- sent
	}()
	return func() bool {
		cancel()
		return <-result
	}
}

func warn(ctx context.Context, ex executor.Executor, h executor.Handle) error {
	ctx, cancel := context.WithTimeout(ctx, warnTryLimit)
	defer cancel()
	if w, ok := ex.(executor.Warner); ok {
		return w.Warn(ctx, h)
	}
	out := &limitedBuffer{max: 4 << 10}
	code, err := ex.Exec(ctx, h, executor.Command{Script: warnScript, Output: out})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit code %d: %s", code, executor.LastLines(out.String(), 2))
	}
	return nil
}
