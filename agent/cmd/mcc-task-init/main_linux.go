// mcc-task-init is the root PID 1 of a disposable task container.
// The kernel terminates its PID namespace when it exits, including detached children.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if os.Getpid() != 1 || os.Geteuid() != 0 || len(os.Args) < 3 || !filepath.IsAbs(os.Args[2]) {
		fmt.Fprintln(os.Stderr, "mcc-task-init requires a private Linux PID namespace, deadline, and absolute program")
		os.Exit(2)
	}
	deadline, err := time.Parse(time.RFC3339Nano, os.Args[1])
	left := time.Until(deadline)
	if err != nil || left <= 0 || left > time.Hour {
		os.Exit(124)
	}
	timer := time.AfterFunc(left, func() { os.Exit(124) })
	cmd := exec.Command(os.Args[2], os.Args[3:]...)
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	_ = cmd.Run()
	if !timer.Stop() || !time.Now().Before(deadline) {
		os.Exit(124)
	}
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 {
		os.Exit(1)
	}
	// Docker and init failures overlap valid program exit codes. Only PID 1
	// writes this receipt; program stdout remains a transparent byte stream.
	code := cmd.ProcessState.ExitCode()
	fmt.Fprintf(os.Stderr, "mcc-task-exit:%d\n", code)
	os.Exit(code)
}
