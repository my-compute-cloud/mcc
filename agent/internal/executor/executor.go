// Package executor is the agent's interface to whatever runs work: a virtual machine made for
// it, or a process on the host itself. Adding a platform is adding an implementation; the agent
// core does not know about Tart.
package executor

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// Handle identifies a machine this agent created.
type Handle struct {
	AssignmentID string
	Name         string
}

// Resources for one machine.
type Resources struct {
	CPUs     int
	MemoryMB int
	// DiskGB grows the machine's disk to this size. Zero, or a size below the image's, leaves
	// the image's size: a disk can grow but not shrink.
	DiskGB int
	// SwapMB is swap to give a Linux guest, on disk added to what DiskGB says, so that it takes
	// none of the work's. Zero gives none, and a macOS guest sees to its own.
	SwapMB int
}

// SwapGB is the disk to add for the swap of a guest of a platform. Tart counts disk in GB of a
// billion bytes, so that is what it is enough in.
func (r Resources) SwapGB(platform string) int {
	if platform != "linux" || r.SwapMB <= 0 {
		return 0
	}
	return int((int64(r.SwapMB)<<20 + 999_999_999) / 1_000_000_000)
}

// SwapScript gives a Linux guest its swap, or is empty when it is to have none. A guest that
// cannot have it does its work without.
func SwapScript(r Resources) string {
	if r.SwapMB <= 0 {
		return ""
	}
	return fmt.Sprintf(`if [ ! -e /mcc-swap ]; then
  { sudo -n fallocate -l %dM /mcc-swap && sudo -n chmod 600 /mcc-swap && sudo -n mkswap /mcc-swap && sudo -n swapon /mcc-swap; } >/dev/null 2>&1 ||
    { echo "mcc: this VM could not be given its swap" >&2; sudo -n rm -f /mcc-swap; }
fi
`, r.SwapMB)
}

// Machine is what a piece of work was given: the system its machine runs, and its CPUs and
// memory. For work on the host itself, it is the host.
type Machine struct {
	OS       string
	CPUs     int
	MemoryMB int
}

// Sized is an executor that can say what machine it gave a piece of work, as the machine
// itself has it rather than as it was asked for: an image may set its own size.
type Sized interface {
	Machine(h Handle) (Machine, bool)
}

// SharedDir is a host directory mounted in the guest.
type SharedDir struct {
	Path string
	// Writable lets the guest change the directory. Everything else is mounted read-only.
	Writable bool
}

// Options that apply to starting a machine.
type StartOptions struct {
	Resources Resources
	// IsolateNetwork asks for internet-only networking.
	IsolateNetwork bool
	// SharedDirs maps a share name to a host directory mounted in the guest.
	SharedDirs map[string]SharedDir
	// KeptDirs are directories that outlive the work, for an executor that runs work on the
	// host itself. A VM has nothing of the kind.
	KeptDirs []KeptDir
	// Stage, if set, is called with a stage's name as the executor begins each stage of the
	// start (clone, boot), so that a slow start can be traced to one of them.
	Stage func(name string)
}

// BeginStage tells whoever asked that a stage of the start begins.
func (o StartOptions) BeginStage(name string) {
	if o.Stage != nil {
		o.Stage(name)
	}
}

// KeptDir is a directory work finds where it left it last time: checkouts and build output
// that make the next run faster. Whoever shares a Key shares what is in it, so a Key is as
// narrow as the trust between the pieces of work that use it.
type KeptDir struct {
	// Link is where the work finds the directory, relative to its own.
	Link string
	// Key names whose directory it is. Two pieces of work with one Key never have the same
	// directory at the same time; the second gets another.
	Key string
	// Wipe are entries deleted from it before and after each piece of work.
	Wipe []string
}

// Command is the workload's entry command. Agents build it from a fixed template per workload
// kind; the control plane never supplies a command.
type Command struct {
	Script string
	// Env is extra environment for the command, as KEY=value. Only an executor that runs work
	// on the host itself sets it; a guest's environment is its image's business.
	Env []string
	// Stdin carries secrets such as the runner configuration, so they never appear in process
	// arguments on the host.
	Stdin  io.Reader
	Output io.Writer
}

type Executor interface {
	// Prepare makes an image available locally. It may take a long time on first use.
	Prepare(ctx context.Context, image protocol.ImageSpec) error
	// Refresh pulls a newer version of a prepared image, if there is one.
	Refresh(ctx context.Context, image protocol.ImageSpec) error
	// Ready reports whether Prepare has completed for the image.
	Ready(ctx context.Context, image protocol.ImageSpec) bool
	// Start creates and boots an isolated machine from a prepared image.
	Start(ctx context.Context, assignmentID string, image protocol.ImageSpec, opts StartOptions) (Handle, error)
	// Exec runs the command in the machine and returns its exit code once it exits.
	Exec(ctx context.Context, h Handle, cmd Command) (int, error)
	// Stop shuts the machine down and deletes it.
	Stop(ctx context.Context, h Handle) error
	// List returns machines this agent owns, for crash recovery.
	List(ctx context.Context) ([]Handle, error)
	// NetworkIsolationAvailable reports whether IsolateNetwork can be honoured.
	NetworkIsolationAvailable() bool
	// MaxVMs is the platform's own limit on concurrent machines (0 for none).
	MaxVMs(image protocol.ImageSpec) int
	// GuestPlatforms are the ImageSpec platforms this executor can run on this host.
	GuestPlatforms() []string
}

// Warner is an executor that can itself ask the command Exec is running to end, with SIGTERM
// to that process and none of those it started. Without it the agent asks from inside the
// machine, with a command of its own.
type Warner interface {
	Warn(ctx context.Context, h Handle) error
}

// Usage is what a machine, or the processes of work on the host, have used so far.
type Usage struct {
	// CPU is the CPU time used, summed over all CPUs. For a VM it is all the guest did.
	CPU time.Duration
	// Memory is what is resident now: for a VM, the guest memory the host has given it.
	Memory uint64
	// MemoryPeak is the most that was resident at once, where the executor knows it. Zero
	// leaves it to whoever asks often enough to see it.
	MemoryPeak uint64
	// Whole is true for work on the host whose figures are of every process it started, however
	// far that got from its first one.
	Whole bool
	// Ran is how long the work's first process has run, or ran in all, where the executor knows.
	Ran time.Duration
}

// Metered is an executor that can say what a machine of its own, or work it runs on the host,
// uses. ok is false when it cannot, as for a machine that has gone.
type Metered interface {
	Usage(h Handle) (u Usage, ok bool)
}

// LateShares is an executor whose guests see what the host puts in a shared directory after
// the machine has booted. Shares are fixed when a machine boots, so on such an executor a
// machine can be booted before anyone knows whose work it will run, given an empty directory
// to share, and handed what one job needs only once there is a job: its cache, and what else
// the agent fills in for it.
type LateShares interface {
	LateShares(image protocol.ImageSpec) bool
}

// BaseVersions is an executor that can say which version of an image a new machine would be
// made from. A machine booted from an older version is not given work once there is a newer.
type BaseVersions interface {
	BaseVersion(ctx context.Context, image protocol.ImageSpec) string
}

// Retainer is an executor that can delete the VMs it no longer needs: a job's VM whose work
// has ended, and what it made VMs from that nothing uses any more. See the agent's retention.go.
type Retainer interface {
	RetainVMs(ctx context.Context, r VMRetention) ([]VMReport, error)
}

// VMRetention says what a pass over an executor's VMs must keep.
type VMRetention struct {
	// Held says whether work has, or is about to have, the VM it was started under this id (as
	// Start was given it): such a VM is kept whatever state it is in. It is asked at the moment
	// of deciding, after the VM was seen, so that work which started meanwhile is not missed.
	Held func(id string) bool
	// Images are those any cloud names now, whose bases are kept. Nil when a cloud has not yet
	// said which it names: then no base is deleted.
	Images []protocol.ImageSpec
	// BaseUnusedFor is how long a base of no image in Images is kept after a VM was last
	// cloned from it; zero keeps it for good.
	BaseUnusedFor time.Duration
	// OwnerVMs are patterns of VMs the executor did not make that the owner lets it delete once
	// they have been stopped and unused for OwnerVMUnusedFor.
	OwnerVMs         []string
	OwnerVMUnusedFor time.Duration
	Now              time.Time
}

// VMReport is one VM as a pass found it, and what became of it.
type VMReport struct {
	Name string `json:"name"`
	// Kind is "job" (a VM made for work), "base" (one jobs' VMs are cloned from), "owner" (one
	// of the owner's that the policy lets the agent delete) or "other".
	Kind string `json:"kind"`
	// SizeGB is what it takes on the disk, and DiskGB how large its disk may grow.
	SizeGB   int        `json:"size_gb"`
	DiskGB   int        `json:"disk_gb"`
	LastUsed *time.Time `json:"last_used,omitempty"`
	Running  bool       `json:"running"`
	Removed  bool       `json:"removed"`
	// Reason says why it was removed or kept.
	Reason string `json:"reason"`
}
