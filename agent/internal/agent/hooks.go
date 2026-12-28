package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// taskShare is the share name of the directory a task and its owner's hooks hand files to
// each other through. A task in a VM finds it mounted; a task on the host finds a copy in
// its own directory.
const taskShare = "mcc-task"

// taskEnvFile is where the agent writes what the prepare hook printed, for the task's entry
// command to read. A file, and not the command line or the environment of a process on the
// host, because every account on the host can read those.
const taskEnvFile = ".mcc-env"

// macSharesDir is where a macOS guest finds the host's shared directories.
const macSharesDir = "/Volumes/My Shared Files"

// hookOutputLimit is the most a prepare hook may print: environment for one task, not data.
const hookOutputLimit = 256 << 10

var hookEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// taskHooks is one run's dealings with the hooks its owner declared for the task.
type taskHooks struct {
	spec config.Task
	// dir is the hand-off directory on the host. Empty for a task that has no hooks.
	dir string
	// base is what every hook of this run is told about it.
	base []string
	lg   *slog.Logger
}

// limited keeps the first limit bytes written to it and notes that there were more.
type limited struct {
	b     bytes.Buffer
	limit int
	over  bool
}

func (w *limited) Write(p []byte) (int, error) {
	if room := w.limit - w.b.Len(); len(p) > room {
		w.over = true
		w.b.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return w.b.Write(p)
}

// shellQuote quotes a word so that a shell reads it as written.
func shellQuote(w string) string {
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// hookEnv reads what a prepare hook printed: KEY=value lines, each an environment variable of
// the task. Names beginning MCC_ are the agent's to set.
func hookEnv(out string) ([]string, error) {
	var env []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, _, ok := strings.Cut(line, "=")
		if !ok || !hookEnvName.MatchString(k) {
			return nil, errors.New("it printed a line that is not KEY=value")
		}
		if strings.HasPrefix(k, "MCC_") {
			return nil, fmt.Errorf("it set %s, and names beginning MCC_ are not a hook's to set", k)
		}
		env = append(env, line)
	}
	return env, nil
}

// run runs one hook as the agent's own account, with the agent's environment and the run's.
// What it prints on its standard error goes to the agent's log, never to the control plane.
func (t *taskHooks) run(ctx context.Context, name string, argv []string, extra ...string) (string, error) {
	hctx, cancel := context.WithTimeout(ctx, t.spec.HookTimeout())
	defer cancel()
	cmd := exec.CommandContext(hctx, argv[0], argv[1:]...)
	cmd.Dir = t.dir
	cmd.Env = append(append(append(os.Environ(), t.base...), "MCC_HOOK="+name), extra...)
	out, errOut := &limited{limit: hookOutputLimit}, &limited{limit: 8 << 10}
	cmd.Stdout, cmd.Stderr = out, errOut
	// The hook and whatever it started, so that one past its time leaves nothing behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if said := executor.LastLines(errOut.b.String(), 3); said != "" {
		t.lg.Info("task hook", "hook", name, "stderr", said)
	}
	switch {
	case hctx.Err() == context.DeadlineExceeded:
		return "", fmt.Errorf("it ran past its time limit of %s", t.spec.HookTimeout())
	case err != nil:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("it exited with code %d", ee.ExitCode())
		}
		return "", errors.New("it could not be started")
	case out.over:
		return "", errors.New("it printed more than a task's environment")
	}
	return out.b.String(), nil
}

// prepareTask makes the hand-off directory and runs the prepare hook, if the task has hooks.
// The error it returns is one the control plane may be told: it says which hook failed and
// how, and nothing the hook printed.
func (c *cloud) prepareTask(ctx context.Context, m protocol.Start, spec config.Task, lg *slog.Logger) (*taskHooks, error) {
	t := &taskHooks{spec: spec, lg: lg}
	if !spec.Hooks() {
		return t, nil
	}
	dir, err := os.MkdirTemp("", "mcc-task-")
	if err != nil {
		return t, fmt.Errorf("making the task's hand-off directory: %v", err)
	}
	t.dir = dir
	t.base = []string{"MCC_HOOK_DIR=" + dir, "MCC_TASK=" + m.Workload.Task, "MCC_TASK_ID=" + m.Workload.TaskID, "MCC_ASSIGNMENT_ID=" + m.AssignmentID}
	params, _ := taskParams(m.Workload.Params)
	for k, v := range params {
		t.base = append(t.base, "MCC_PARAM_"+k+"="+v)
	}
	if len(spec.Prepare) == 0 {
		return t, nil
	}
	out, err := t.run(ctx, "prepare", spec.Prepare)
	var env []string
	if err == nil {
		env, err = hookEnv(out)
	}
	if err != nil {
		return t, fmt.Errorf("the task's prepare hook failed: %v", err)
	}
	var b strings.Builder
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(v))
	}
	if err := os.WriteFile(filepath.Join(dir, taskEnvFile), []byte(b.String()), 0o600); err != nil {
		return t, fmt.Errorf("writing the task's environment: %v", err)
	}
	return t, nil
}

// finish runs the finish hook, if prepare let the task start, and deletes the hand-off
// directory. It runs whatever became of the task and of the agent's own context.
func (t *taskHooks) finish(started bool, outcome string, exitCode int) {
	if t.dir == "" {
		return
	}
	defer os.RemoveAll(t.dir)
	_ = os.Remove(filepath.Join(t.dir, taskEnvFile))
	if !started || len(t.spec.Finish) == 0 {
		return
	}
	extra := []string{"MCC_TASK_OUTCOME=" + outcome}
	if outcome == "finished" {
		extra = append(extra, "MCC_TASK_EXIT_CODE="+strconv.Itoa(exitCode))
	}
	if _, err := t.run(context.Background(), "finish", t.spec.Finish, extra...); err != nil {
		t.lg.Error("the task's finish hook failed", "err", err)
	}
}

// taskEntry is the entry command of a task: the owner's command, each word quoted so that the
// shell the executor runs passes it on exactly as written, after the environment the run has.
// files is the shell's word for where the task finds the hand-off directory, or "" if the
// task has no hooks. Parameters are not secrets and are named here; what the prepare hook
// printed is read from a file, so that it is never an argument on the host. cache is what the
// shell does about the run's cache, after the environment, so that it finds what a hook set.
// save is the time the run has between its warning and its limit (savewindow.go), if any.
func taskEntry(spec config.Task, env []string, files, cache string, save time.Duration) string {
	var b strings.Builder
	if files != "" {
		fmt.Fprintf(&b, "MCC_TASK_FILES=%s\nexport MCC_TASK_FILES\n", files)
		fmt.Fprintf(&b, "if [ -r \"$MCC_TASK_FILES/%s\" ]; then . \"$MCC_TASK_FILES/%s\"; fi\n", taskEnvFile, taskEnvFile)
	}
	if save > 0 {
		env = append(env, fmt.Sprintf("MCC_SAVE_SECONDS=%d", int(save/time.Second)))
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(v))
	}
	words := make([]string, len(spec.Command))
	for i, w := range spec.Command {
		words[i] = shellQuote(w)
	}
	return b.String() + cache + "exec " + strings.Join(words, " ") + "\n"
}

// guestTaskFiles is where a task in a VM finds the hand-off directory.
func guestTaskFiles(platform string) string {
	if platform == "linux" {
		return shellQuote(executor.LinuxSharesDir + "/" + taskShare)
	}
	return shellQuote(macSharesDir + "/" + taskShare)
}
