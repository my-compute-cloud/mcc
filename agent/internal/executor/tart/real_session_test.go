package tart

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// TestRealTartLostSession restarts a real Linux guest's tart-guest-agent under a long command,
// as an upgrade of systemd in the guest did to jobs, and checks that Exec gives up on the
// command instead of waiting for ever. It also checks that the guest was booted with its own
// upgrades off. The image must be prepared already, as the host's agent prepares it; the test
// deletes nothing but its own VM:
//
//	MCC_TART_LINUX_IMAGE=ghcr.io/my-compute-cloud/ubuntu-runner:24.04 \
//	  go test -run RealTartLostSession -v -timeout 10m ./internal/executor/tart
func TestRealTartLostSession(t *testing.T) {
	source := os.Getenv("MCC_TART_LINUX_IMAGE")
	if source == "" {
		t.Skip("MCC_TART_LINUX_IMAGE is not set")
	}
	tt := New(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	tt.ExecCheckEvery = 5 * time.Second
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "ubuntu", Source: source, Platform: "linux"}
	if !tt.Ready(ctx, img) {
		t.Fatal("the image is not prepared; let the agent prepare it first")
	}
	h, err := tt.Start(ctx, "lost-session-test", img, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tt.Stop(context.Background(), h) }()

	var out bytes.Buffer
	if _, err := tt.Exec(ctx, h, executor.Command{Script: "systemctl is-enabled apt-daily-upgrade.timer unattended-upgrades.service || true", Output: &out}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "masked") != 2 {
		t.Errorf("the guest's own upgrades are not off: %q", out.String())
	}

	type result struct {
		code int
		err  error
	}
	ended := make(chan result, 1)
	began := time.Now()
	// Given stdin, as a runner is given its configuration: that is the tart exec that waited
	// for ever.
	go func() {
		code, err := tt.Exec(ctx, h, executor.Command{Script: "read -r line; sleep 600", Stdin: strings.NewReader("jit\n")})
		ended <- result{code, err}
	}()
	time.Sleep(3 * time.Second)
	// The restart kills the session that asks for it too, so that one is not waited on.
	restart, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, _ = tt.Exec(restart, h, executor.Command{Script: "sudo systemctl restart tart-guest-agent"})
	cancel()
	select {
	case r := <-ended:
		t.Logf("Exec gave up after %s: %v", time.Since(began).Round(time.Second), r.err)
		if !errors.Is(r.err, ErrSessionLost) {
			t.Fatalf("Exec: code %d, %v", r.code, r.err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("Exec still waits on a command the guest agent's restart killed")
	}
}
