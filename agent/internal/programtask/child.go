package programtask

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	maxJSON   = 128 << 10
	maxInput  = 16 << 10
	maxOutput = 32 << 10
)

type Target struct {
	Dir         string     `json:"dir"`
	Program     []string   `json:"program"`
	Container   *Container `json:"container,omitempty"`
	testFixture bool
}

func (w Target) validate() error {
	if !filepath.IsAbs(w.Dir) {
		return errors.New("target dir must be absolute")
	}
	root, err := filepath.EvalSymlinks(w.Dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return errors.New("target dir is not a directory")
	}
	if len(w.Program) == 0 || !filepath.IsAbs(w.Program[0]) {
		return errors.New("program must name an absolute executable")
	}
	hostExe := w.Program[0]
	if w.Container == nil {
		if !fixtureBuild && !w.testFixture {
			return errors.New("release workers require an isolated task container")
		}
	} else {
		if err := w.Container.validate(); err != nil {
			return err
		}
		if root != w.Dir || strings.ContainsAny(w.Dir, ",\"\n\r") || w.Dir == "/" {
			return errors.New("use a canonical, dedicated input directory")
		}
		hostExe = w.Container.Docker
	}
	p, err := filepath.EvalSymlinks(hostExe)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || !(rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return errors.New("host executable must be outside the input directory")
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return errors.New("invalid host executable")
	}
	return nil
}

type task struct {
	ID       string          `json:"id"`
	Program  string          `json:"program"`
	Stdin    *string         `json:"stdin_base64"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
	Timeout  int             `json:"timeout_seconds"`
	Deadline time.Time       `json:"deadline_at"`
}

func decoded(s string, limit int) ([]byte, error) {
	if len(s) > base64.StdEncoding.EncodedLen(limit) {
		return nil, errors.New("base64 data too large")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) > limit || base64.StdEncoding.EncodeToString(b) != s {
		return nil, errors.New("invalid or oversized base64 data")
	}
	return b, nil
}

type limitedOutput struct {
	b        bytes.Buffer
	limit    int
	overflow bool
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.b.Len() {
		w.overflow = true
		return 0, errors.New("output too large")
	}
	return w.b.Write(p)
}

// WatchGroup runs in a dedicated process group as its leader. Only the worker
// holds the writing end of stdin. Even SIGKILL of the worker closes the pipe,
// so its unacknowledged native work does not keep running after a crash.
func WatchGroup() error {
	if syscall.Getpgrp() != os.Getpid() {
		return errors.New("watchdog must be its own process group leader")
	}
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("watchdog requires a liveness pipe")
	}
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
	return syscall.Kill(-os.Getpid(), syscall.SIGKILL)
}

func watch(ctx context.Context) (int, func(), error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, nil, err
	}
	cmd := exec.Command(exe, "task-watchdog")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r, w, err := os.Pipe()
	if err != nil {
		return 0, nil, err
	}
	cmd.Stdin = r
	err = cmd.Start()
	r.Close()
	if err != nil {
		w.Close()
		return 0, nil, err
	}
	stop := context.AfterFunc(ctx, func() { w.Close() })
	return cmd.Process.Pid, func() {
		stop()
		w.Close()
		_ = cmd.Wait()
	}, nil
}

// No shell, inherited stdin, control-plane credentials, or child output in
// logs/errors. Kill the entire group even if its leader exits normally.
func child(ctx context.Context, dir string, argv []string, input []byte, env []string, container bool) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}, env...)
	cmd.Stdin = bytes.NewReader(input)
	out := limitedOutput{limit: maxOutput}
	cmd.Stdout = &out
	receipt := limitedOutput{limit: 4096}
	if container {
		cmd.Stderr = &receipt
	}
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	pgid, stop, err := watch(ctx)
	if err != nil {
		return nil, 0, errors.New("could not start process group watchdog")
	}
	defer stop()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	killGroup := func() error { return syscall.Kill(-pgid, syscall.SIGKILL) }
	cmd.Cancel = killGroup
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return nil, 0, errors.New("could not start executable")
	}
	err = cmd.Wait()
	if out.overflow {
		return nil, 0, errors.New("stdout exceeds 32 KiB")
	}
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	var exitErr *exec.ExitError
	code := cmd.ProcessState.ExitCode()
	if code < 0 || (err != nil && !errors.As(err, &exitErr)) {
		return nil, 0, errors.New("program did not exit normally")
	}
	if container && (receipt.overflow || !strings.HasSuffix("\n"+receipt.b.String(), fmt.Sprintf("\nmcc-task-exit:%d\n", code))) {
		if code == 124 {
			return nil, 0, context.DeadlineExceeded
		}
		return nil, 0, errors.New("container did not report a program exit")
	}
	return out.b.Bytes(), code, nil
}

func decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func execute(ctx context.Context, r task, target string, w Target, claim string) ([]byte, int, error) {
	if r.Program != target || r.Timeout < 1 || r.Timeout > 3600 || r.Stdin == nil || r.Deadline.IsZero() {
		return nil, 0, errors.New("invalid claimed task")
	}
	in, err := decoded(*r.Stdin, maxInput)
	if err != nil {
		return nil, 0, err
	}
	metadata := map[string]*string{}
	if r.Metadata != nil {
		if err := json.Unmarshal(r.Metadata, &metadata); err != nil || metadata == nil {
			return nil, 0, errors.New("metadata must be an object with string values")
		}
		for _, v := range metadata {
			if v == nil {
				return nil, 0, errors.New("metadata values must be strings")
			}
		}
	}
	metaJSON, _ := json.Marshal(metadata)
	env := []string{"MCC_TASK_METADATA_JSON=" + string(metaJSON), "MCC_TASK_ID=" + r.ID}
	deadline := time.Now().Add(time.Duration(r.Timeout) * time.Second)
	if r.Deadline.Before(deadline) {
		deadline = r.Deadline
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	argv := w.Program
	if w.Container != nil {
		argv = w.Container.command(w, claim, deadline)
	}
	out, code, err := child(ctx, w.Dir, argv, in, env, w.Container != nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, 0, errors.New("timeout")
	}
	return out, code, err
}
