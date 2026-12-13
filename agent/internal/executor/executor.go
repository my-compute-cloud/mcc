// Package executor is the agent's interface to whatever runs work: a virtual machine made for
// it, or a process on the host itself. Adding a platform is adding an implementation; the agent
// core does not know about Tart.
package executor

import (
	"context"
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

// Usage is what a machine, or the processes of work on the host, have used so far.
type Usage struct {
	// CPU is the CPU time used, summed over all CPUs. For a VM it is all the guest did.
	CPU time.Duration
	// Memory is what is resident now: for a VM, the guest memory the host has given it.
	Memory uint64
	// MemoryPeak is the most that was resident at once, where the executor knows it. Zero
	// leaves it to whoever asks often enough to see it.
	MemoryPeak uint64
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
