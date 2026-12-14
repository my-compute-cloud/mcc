package agent

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
)

// When a guest's writes fail, as they do once the host's volume is full, Linux remounts the
// guest's filesystem read-only. The work in it does not end: the runner and its job wait on
// writes that will never happen, and GitHub shows a step that never finishes. So while work
// runs in a VM, the agent asks the guest every guestDiskCheckEvery to write a file, and ends
// the work as failed, with a reason that says so, once the guest says it cannot.
const (
	guestDiskCheckEvery = 30 * time.Second
	guestDiskCheckLimit = 30 * time.Second
)

// guestDiskProbe writes and removes a file in the guest's home directory. Where the guest's
// filesystem is read-only, it, or the executor's own wrapper around it, says so in the
// system's words, which are the same on Linux and macOS.
const guestDiskProbe = `f="$HOME/.mcc-disk-probe"; : > "$f" && rm -f "$f"`

// readOnlyFS is what a write to a read-only filesystem fails with (EROFS).
const readOnlyFS = "Read-only file system"

// guestDiskFault is the reason a job ends with when its guest's disk became read-only.
const guestDiskFault = "the VM's disk became read-only, so its work could not go on; the host's volume may have run out of space"

// watchGuestDisk checks the guest's disk until ctx ends or the returned function is called.
// Once the guest cannot write, it records the fault on the assignment and cancels it. A check
// that does not answer in time, or fails for another reason, says nothing either way: a busy
// guest is not a broken one.
func (c *cloud) watchGuestDisk(ctx context.Context, as *assignment, ex executor.Executor, h executor.Handle, lg *slog.Logger) (stop func()) {
	every := c.o.GuestDiskCheckEvery
	if every == 0 {
		every = guestDiskCheckEvery
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if !guestCanWrite(ctx, ex, h) && ctx.Err() == nil {
				lg.Error("the VM's filesystem is read-only: ending its work", "vm", h.Name)
				c.mu.Lock()
				if as.stopReason == "" && as.fault == "" {
					as.fault = guestDiskFault
				}
				c.mu.Unlock()
				as.cancel()
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// guestCanWrite is false only when the guest said its filesystem is read-only.
func guestCanWrite(ctx context.Context, ex executor.Executor, h executor.Handle) bool {
	cctx, cancel := context.WithTimeout(ctx, guestDiskCheckLimit)
	defer cancel()
	out := &limitedBuffer{max: 4 << 10}
	_, _ = ex.Exec(cctx, h, executor.Command{Script: guestDiskProbe, Output: out})
	return !strings.Contains(out.String(), readOnlyFS)
}

// fault is why the assignment's machine could not do its work, or "".
func (c *cloud) fault(as *assignment) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return as.fault
}
