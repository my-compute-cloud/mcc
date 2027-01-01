package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/process"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
	"github.com/my-compute-cloud/mcc/agent/internal/tasklog"
)

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// runnerShare is the share name of the runner directory. macOS guests have shares at
// /Volumes/My Shared Files/<name>, Linux guests at executor.LinuxSharesDir/<name>; how they
// get there is the executor's business.
const runnerShare = "mcc-runner"

// cacheShare is the share name of the job's cache directory, when the owner provides one.
const cacheShare = "mcc-cache"

// sameRunner is a shell function for the entry commands: whether two runner directories hold
// the very same build of the runner, judged by the runner's own programs, which differ from
// one release to the next. An image that already has the build the host offers runs its own:
// copying the host's through the share, some eleven thousand files, took seven seconds of a
// job's wait, for a runner no different from the one already there.
const sameRunner = `mcc_same_runner() {
  local f
  [ -x "$2/run.sh" ] || return 1
  for f in bin/Runner.Listener bin/Runner.Listener.dll bin/Runner.Worker.dll bin/Runner.Common.dll bin/Runner.Sdk.dll; do
    cmp -s "$1/$f" "$2/$f" || return 1
  done
}
`

// rustCache is a shell function for the entry commands: what Rust's tools need to keep
// between runs, in the cache the work was given (MCC_CACHE_DIR). It changes nothing for work
// that has no cache, and nothing a build without Rust would notice.
//
//   - cargo's downloads, the crates it takes from registries and from git, are kept in
//     cargo/registry and cargo/git, and MCC_CARGO_HOME names their directory. Cargo has no
//     setting for the two alone, and CARGO_HOME itself is not set: it also holds bin, where
//     rustup and `cargo install` put programs, and the account's config.toml. In a guest,
//     whose home goes with the VM, the two directories are linked into cargo's home if it has
//     none of its own ("link"). On the host the account's own ~/.cargo is left as it is.
//     In a Linux guest, which names where its shares are ($2), what cargo unpacks from those
//     downloads, registry/src and git/checkouts, stays on the guest's own disk: a directory of
//     the guest's is mounted over each. They are some forty thousand files for a large build,
//     and each file a guest has looked at on a share keeps a file open in the host's VM
//     process, and with it one of the host's vnodes, until the guest forgets it. macOS gives
//     a 64 GB Mac 263168 vnodes in all; two VMs each holding a build's sources, beside what the host
//     itself has open, ran out of them, and cargo and rustc in the guest were told "Too many
//     open files in system". Unpacking a crate again takes cargo a moment; the archives it
//     unpacks, registry/cache, and git's databases stay in the cache.
//   - sccache keeps what it compiled in sccache, through SCCACHE_DIR, unless that is set
//     already. It means something only to a build that runs sccache with no other store: one
//     that names a store of its own, GitHub's cache for one, uses that as before.
//   - MCC_CARGO_TARGET_DIR names a directory a build may use as CARGO_TARGET_DIR. It is only
//     named. Setting CARGO_TARGET_DIR for a build that did not ask would move its output away
//     from target/, where its own scripts look for it. It is per system and architecture: what
//     cargo builds for the machine it runs on has the same name whichever machine that is.
const rustCache = `mcc_rust_cache() {
  [ -n "${MCC_CACHE_DIR:-}" ] || return 0
  local home="$MCC_CACHE_DIR/cargo" cargo d own
  mkdir -p "$home/registry" "$home/git" "$MCC_CACHE_DIR/sccache" 2>/dev/null || return 0
  export MCC_CARGO_HOME="$home"
  export MCC_CARGO_TARGET_DIR="$MCC_CACHE_DIR/cargo-target/$(uname -s | tr '[:upper:]' '[:lower:]')-$(uname -m)"
  export SCCACHE_DIR="${SCCACHE_DIR:-$MCC_CACHE_DIR/sccache}"
  [ "${1:-}" = link ] || return 0
  cargo="${CARGO_HOME:-$HOME/.cargo}"
  mkdir -p "$cargo" 2>/dev/null || return 0
  for d in registry git; do
    if [ ! -e "$cargo/$d" ] && [ ! -L "$cargo/$d" ]; then
      ln -s "$home/$d" "$cargo/$d" 2>/dev/null || true
    fi
  done
  [ -n "${2:-}" ] || return 0
  case "$(readlink -f "$home")" in "$2"/*) ;; *) return 0 ;; esac
  sudo -n true 2>/dev/null || return 0
  for d in registry/src git/checkouts; do
    own="$HOME/.cache/mcc-cargo/$d"
    mkdir -p "$home/$d" "$own" 2>/dev/null || continue
    mountpoint -q "$home/$d" 2>/dev/null || sudo -n mount --bind "$own" "$home/$d" 2>/dev/null || true
  done
}
`

// slotShare is the share name of a VM's slot: an empty directory the VM is booted with, which
// the agent fills for the job once it has one (warm.go). In it, slotCache is the job's cache
// and slotNixState the copy of the host's Nix database.
const (
	slotShare    = "mcc-slot"
	slotCache    = "cache"
	slotNixState = "nix-state"
)

// runnerCopied marks a runner already copied into the guest, by warmUpScript.
const runnerCopied = ".mcc-copied"

// copyRunner copies the shared runner into the guest, where it can write beside itself as it
// must. It is done without extended attributes (-X): the share cannot give those of a symbolic
// link, and cp fails on each one it cannot copy. The runner needs none of them.
const copyRunner = `    rm -rf "$RUNNER.mcc"
    cp -RX "$SHARED" "$RUNNER.mcc"
`

// copyRunnerLinux is copyRunner in a Linux guest, whose share gives extended attributes as
// they are, and whose cp has no -X.
const copyRunnerLinux = `    rm -rf "$RUNNER.mcc"
    cp -R "$SHARED" "$RUNNER.mcc"
`

// warmUpScript readies a macOS VM booted before its job: the runner is copied in now, which
// otherwise takes seconds of the job's time.
const warmUpScript = `set -euo pipefail
SHARED="/Volumes/My Shared Files/` + runnerShare + `"
RUNNER="$HOME/actions-runner"
` + sameRunner + `if [ -x "$SHARED/run.sh" ] && ! mcc_same_runner "$SHARED" "$RUNNER"; then
` + copyRunner + `  touch "$RUNNER.mcc/` + runnerCopied + `"
fi
`

// warmUpScriptLinux is the same for a Linux VM, whose shares the executor mounted at boot.
const warmUpScriptLinux = `set -euo pipefail
SHARED="` + executor.LinuxSharesDir + `/` + runnerShare + `"
RUNNER="$HOME/actions-runner"
` + sameRunner + `if [ -x "$SHARED/run.sh" ] && ! mcc_same_runner "$SHARED" "$RUNNER"; then
` + copyRunnerLinux + `  touch "$RUNNER.mcc/` + runnerCopied + `"
fi
`

// warmUpScriptFor is the warm-up script for an image's guest platform.
func warmUpScriptFor(image protocol.ImageSpec) string {
	if guestPlatform(image) == "linux" {
		return warmUpScriptLinux
	}
	return warmUpScript
}

// githubRunnerScript is the fixed entry command for the github-runner workload. The JIT
// configuration arrives on stdin so it never appears in a process list on the host.
var githubRunnerScript = `set -euo pipefail
IFS= read -r JIT
SHARES="/Volumes/My Shared Files"
SHARES_URL="/Volumes/My%20Shared%20Files"
SHARED="$SHARES/` + runnerShare + `"
RUNNER="$HOME/actions-runner"
` + sameRunner + `if [ -x "$SHARED/run.sh" ] && ! mcc_same_runner "$SHARED" "$RUNNER"; then
  # A VM booted before its job has had the runner copied in already (warmUpScript).
  if [ ! -e "$RUNNER.mcc/` + runnerCopied + `" ]; then
` + copyRunner + `  fi
  RUNNER="$RUNNER.mcc"
fi
# The owner's cache for this job, if any, and the image's own say on what to do with it:
# an image may set up the job's environment in /etc/mcc/job-env. A VM booted before its job
# arrived finds the cache, and the copy of the host's Nix database, in its slot (warm.go);
# any other VM has a share of each.
# The cache is reached through a link without spaces in its path, which some build tools
# cannot handle.
CACHE="$SHARES/` + cacheShare + `"
NIX_STATE="$SHARES/` + nixStateShare + `"
NIX_STATE_URL="$SHARES_URL/` + nixStateShare + `"
if [ -d "$SHARES/` + slotShare + `" ]; then
  CACHE="$SHARES/` + slotShare + `/` + slotCache + `"
  NIX_STATE="$SHARES/` + slotShare + `/` + slotNixState + `"
  NIX_STATE_URL="$SHARES_URL/` + slotShare + `/` + slotNixState + `"
fi
if [ -d "$CACHE" ]; then
  ln -sfn "$CACHE" "$HOME/.mcc-cache"
  export MCC_CACHE_DIR="$HOME/.mcc-cache"
fi
echo "` + stageMarker + stageNixSetup + `"
` + nixSetup + `if [ -r /etc/mcc/job-env ]; then
  . /etc/mcc/job-env
fi
# After the image's own say, which may have set where cargo's home is.
` + rustCache + `mcc_rust_cache link || true
` + gitStore + `mcc_git_store "$HOME" || true
echo "` + stageMarker + stageRunnerConnect + `"
cd "$RUNNER"
` + actionsCache + `mcc_actions_cache start "$RUNNER" "$HOME/.mcc-actions-cache" || true
# Not exec: when the job has ended, what it fetched is kept for the next one.
rc=0
./run.sh --jitconfig "$JIT" || rc=$?
mcc_actions_cache stop || true
mcc_git_keep "$RUNNER/_work" || true
mcc_nix_keep || true
exit $rc
`

// githubRunnerScriptLinux is the same for Linux guests.
var githubRunnerScriptLinux = `set -euo pipefail
IFS= read -r JIT
SHARES="` + executor.LinuxSharesDir + `"
SHARES_URL="$SHARES"
SHARED="$SHARES/` + runnerShare + `"
RUNNER="$HOME/actions-runner"
` + sameRunner + `if [ -x "$SHARED/run.sh" ] && ! mcc_same_runner "$SHARED" "$RUNNER"; then
  # A VM booted before its job has had the runner copied in already (warmUpScriptLinux).
  if [ ! -e "$RUNNER.mcc/` + runnerCopied + `" ]; then
` + copyRunnerLinux + `  fi
  RUNNER="$RUNNER.mcc"
fi
# A VM booted before its job arrived finds the cache, and the copy of the host's Nix database,
# in its slot (warm.go); any other VM has a share of each.
CACHE="$SHARES/` + cacheShare + `"
NIX_STATE="$SHARES/` + nixStateShare + `"
NIX_STATE_URL="$SHARES_URL/` + nixStateShare + `"
if [ -d "$SHARES/` + slotShare + `" ]; then
  CACHE="$SHARES/` + slotShare + `/` + slotCache + `"
  NIX_STATE="$SHARES/` + slotShare + `/` + slotNixState + `"
  NIX_STATE_URL="$SHARES_URL/` + slotShare + `/` + slotNixState + `"
fi
if [ -d "$CACHE" ]; then
  ln -sfn "$CACHE" "$HOME/.mcc-cache"
  export MCC_CACHE_DIR="$HOME/.mcc-cache"
fi
echo "` + stageMarker + stageNixSetup + `"
` + nixSetup + `if [ -r /etc/mcc/job-env ]; then
  . /etc/mcc/job-env
fi
# After the image's own say, which may have set where cargo's home is.
` + rustCache + `mcc_rust_cache link "$SHARES" || true
` + gitStore + `mcc_git_store "$HOME" || true
echo "` + stageMarker + stageRunnerConnect + `"
cd "$RUNNER"
` + actionsCache + `mcc_actions_cache start "$RUNNER" "$HOME/.mcc-actions-cache" || true
# Not exec: when the job has ended, what it fetched is kept for the next one.
rc=0
./run.sh --jitconfig "$JIT" || rc=$?
mcc_actions_cache stop || true
mcc_git_keep "$RUNNER/_work" || true
mcc_nix_keep || true
exit $rc
`

// hostRunnerScript is the fixed entry command for a runner on the host itself. The executor
// has copied the host's runner into the work's directory. The JIT configuration goes to the
// runner in its environment, which the runner reads and clears, and not on its command line,
// where every account on the host could read it.
var hostRunnerScript = `set -euo pipefail
IFS= read -r JIT
` + rustCache + `mcc_rust_cache || true
` + gitStore + `mcc_git_store "$MCC_JOB_DIR" || true
cd "$MCC_JOB_DIR/` + runnerShare + `"
` + actionsCache + `mcc_actions_cache start "$PWD" "$MCC_JOB_DIR/.mcc-actions-cache" || true
export ACTIONS_RUNNER_INPUT_JITCONFIG="$JIT"
unset JIT
# Not exec: when the job has ended, what it fetched is kept for the next one.
rc=0
./run.sh || rc=$?
mcc_actions_cache stop || true
mcc_git_keep "$MCC_JOB_DIR/` + runnerShare + `/_work" || true
exit $rc
`

// HostEntryScript is the fixed entry command of the github-runner workload on the host itself.
func HostEntryScript() string { return hostRunnerScript }

// EntryScript is the fixed entry command of the github-runner workload for an image's guest
// platform, for tests that run it in a real VM.
func EntryScript(image protocol.ImageSpec) string { return entryScript(image) }

// entryScript is the fixed entry command for an image's guest platform.
func entryScript(image protocol.ImageSpec) string {
	if guestPlatform(image) == "linux" {
		return githubRunnerScriptLinux
	}
	return githubRunnerScript
}

// The runner prints this when it accepts a job.
const jobTakenMarker = "Running job:"

// Codes that tell the control plane what kind of refusal a failed start was.
const (
	// The owner's rules forbid it; trying again will not help.
	codeRefusedPolicy = "refused_policy"
	// There is no room just now.
	codeRefusedCapacity = "refused_capacity"
	// A task ran past its time limit, or was stopped before it ended.
	codeTimeout = "timeout"
	codeStopped = "stopped"
)

const (
	workloadGitHubRunner = "github-runner"
	workloadTask         = "task"
	workloadScript       = "script"
)

// scriptEntry is the fixed entry command of a script. The script itself arrives on stdin, so
// that it is never an argument on the host: an argument can be read by every account there,
// and a caller's script may hold what the caller would not want read.
const scriptEntry = "exec /bin/bash -s\n"

// policyCheck returns why a start must be refused, with its code, or "".
func (c *cloud) policyCheck(m protocol.Start) (reason, code string) {
	if m.Isolation == protocol.IsolationHost {
		return c.hostPolicyCheck(m)
	}
	p := c.policy()
	if !p.Active(c.o.Now()) {
		return "outside active hours", codeRefusedCapacity
	}
	if p.RequireNetworkIsolation && !c.isolationOK {
		return "network isolation required by policy but unavailable", codeRefusedPolicy
	}
	if !p.ImageAllowed(m.Image.Source) {
		return fmt.Sprintf("image %s not allowed by local policy", m.Image.Source), codeRefusedPolicy
	}
	c.mu.Lock()
	known, ok := c.images[m.Image.Name]
	c.mu.Unlock()
	if !ok || known.Source != m.Image.Source {
		return fmt.Sprintf("image %s is not in this host's pool configuration", m.Image.Name), codeRefusedPolicy
	}
	switch m.Workload.Kind {
	case workloadGitHubRunner:
		if !p.WorkloadAllowed(workloadGitHubRunner) {
			return "GitHub Actions jobs are not allowed on this host (allowed_workloads in its policy)", codeRefusedPolicy
		}
		// The runner writes each entry of its configuration as a file, under the entry's name.
		if _, err := jitRunner(m.Workload.JITConfig); errors.Is(err, errRunnerFiles) {
			return err.Error(), codeRefusedPolicy
		}
		if len(p.AllowedGitHubURLs) > 0 {
			r, err := jitRunner(m.Workload.JITConfig)
			if err != nil {
				return "could not read runner configuration to check allowed_github_urls", codeRefusedPolicy
			}
			if !p.GitHubURLAllowed(r.GitHubURL) {
				return fmt.Sprintf("runner for %s not allowed by local policy", r.GitHubURL), codeRefusedPolicy
			}
		}
	case workloadScript:
		// The one kind of work whose command the owner did not write. It is confined to a VM,
		// and still needs the owner's yes.
		if !p.WorkloadAllowed(workloadScript) {
			return "scripts are not allowed on this host (allowed_workloads in its policy)", codeRefusedPolicy
		}
		if strings.TrimSpace(m.Workload.Script) == "" {
			return "the script is empty", codeRefusedPolicy
		}
	case workloadTask:
		if reason, code := c.taskPolicyCheck(m.Workload); reason != "" {
			return reason, code
		}
		if why := c.taskFull(m.Workload.Task); why != "" {
			return why, codeRefusedCapacity
		}
	default:
		return fmt.Sprintf("unsupported workload %q", m.Workload.Kind), codeRefusedPolicy
	}
	if c.freeSlots() <= 0 {
		return "no free slot", codeRefusedCapacity
	}
	platform := guestPlatform(m.Image)
	if !slices.Contains(c.o.Executor.GuestPlatforms(), platform) {
		return fmt.Sprintf("this host cannot run %s guests", platform), codeRefusedPolicy
	}
	if lim := c.guestLimit(platform); lim > 0 && c.activeOn(platform) >= lim {
		return fmt.Sprintf("this host already runs %d %s guests, the most allowed", lim, platform), codeRefusedCapacity
	}
	size := c.a.vmResources(m.Size)
	if why := c.a.tooLarge(size); why != "" {
		return why, codeRefusedPolicy
	}
	if why := c.a.noVMRoom(size); why != "" {
		return why, codeRefusedCapacity
	}
	return "", ""
}

// hostPolicyCheck is policyCheck for work that runs on the host itself. Such work is not
// isolated from the host, so each thing it needs is something the owner said yes to.
func (c *cloud) hostPolicyCheck(m protocol.Start) (reason, code string) {
	p := c.policy()
	if c.o.HostExecutor == nil || !p.HostTasks.Enabled {
		return "this host does not run work without a VM (host_tasks in its policy)", codeRefusedPolicy
	}
	if p.RequireNetworkIsolation {
		return "network isolation is required by policy, and work on the host itself has none", codeRefusedPolicy
	}
	if !p.Active(c.o.Now()) {
		return "outside active hours", codeRefusedCapacity
	}
	if m.Workload.Kind == workloadTask {
		if reason, code := c.taskPolicyCheck(m.Workload); reason != "" {
			return reason, code
		}
		why := cmp.Or(c.taskFull(m.Workload.Task), c.noHostRoom(m.Workload))
		if why != "" && !c.takesUrgent(m.Workload) {
			return why, codeRefusedCapacity
		}
		return "", ""
	}
	if m.Workload.Kind == workloadScript {
		return "a script runs only in a VM, never on the host itself", codeRefusedPolicy
	}
	if m.Workload.Kind != workloadGitHubRunner {
		return fmt.Sprintf("unsupported workload %q", m.Workload.Kind), codeRefusedPolicy
	}
	if !p.WorkloadAllowed(workloadGitHubRunner) {
		return "GitHub Actions jobs are not allowed on this host (allowed_workloads in its policy)", codeRefusedPolicy
	}
	if !p.HostTasks.GitHubRunner {
		return "GitHub Actions jobs may not run on this host itself (host_tasks.github_runner in its policy)", codeRefusedPolicy
	}
	r, err := jitRunner(m.Workload.JITConfig)
	if errors.Is(err, errRunnerFiles) {
		return err.Error(), codeRefusedPolicy
	}
	if err != nil {
		return "could not read runner configuration to check allowed_github_urls", codeRefusedPolicy
	}
	// An empty list allows anything in a VM. Here it allows nothing.
	if len(p.AllowedGitHubURLs) == 0 || !p.GitHubURLAllowed(r.GitHubURL) {
		return fmt.Sprintf("runner for %s not allowed by local policy", r.GitHubURL), codeRefusedPolicy
	}
	// The control plane chooses the runner's work folder. On the host it stays inside the
	// work's own directory.
	if r.WorkFolder != "" && r.WorkFolder != "_work" {
		return fmt.Sprintf("runner work folder %q is not allowed on the host", r.WorkFolder), codeRefusedPolicy
	}
	if c.hostRunner() == "" {
		return "this host has no Actions runner yet", codeRefusedCapacity
	}
	if why := c.noHostRoom(m.Workload); why != "" {
		return why, codeRefusedCapacity
	}
	return "", ""
}

// taskPolicyCheck is what a task must pass wherever its pool runs it. The control plane sends a
// name, parameters and perhaps input; whether there is such a task, what its parameters may be
// and whether it reads input is the owner's policy alone. Room for it is the caller's to
// check: taskFull, and a VM slot or a host slot.
func (c *cloud) taskPolicyCheck(w protocol.Workload) (reason, code string) {
	spec, ok := c.policy().Tasks[w.Task]
	if !ok {
		return fmt.Sprintf("task %q is not declared in this host's policy", w.Task), codeRefusedPolicy
	}
	params, err := taskParams(w.Params)
	if err == nil {
		err = spec.CheckParams(params)
	}
	if err != nil {
		return fmt.Sprintf("task %s: %v", w.Task, err), codeRefusedPolicy
	}
	if w.StdinBase64 != "" {
		if !spec.Stdin {
			return fmt.Sprintf("task %s takes no input (stdin in its policy)", w.Task), codeRefusedPolicy
		}
		if _, err := base64.StdEncoding.Strict().DecodeString(w.StdinBase64); err != nil {
			return fmt.Sprintf("task %s: its input is not base64", w.Task), codeRefusedPolicy
		}
	}
	return "", ""
}

// taskFull says why there may be no more runs of a task beside those there are, or "".
func (c *cloud) taskFull(name string) string {
	most := c.policy().Tasks[name].MaxConcurrent
	if most > 0 && c.activeTask(name) >= most {
		return fmt.Sprintf("task %s already has %d runs, the most allowed", name, most)
	}
	return ""
}

// taskParams turns the parameters of a request into a map, refusing one named twice.
func taskParams(list []protocol.TaskParam) (map[string]string, error) {
	out := make(map[string]string, len(list))
	for _, p := range list {
		if _, dup := out[p.Key]; dup {
			return nil, fmt.Errorf("parameter %s is given twice", p.Key)
		}
		out[p.Key] = p.Value
	}
	return out, nil
}

// taskCommand is what a task runs: its owner's command with the request's parameters in its
// environment, reading the request's input if it has any. files is where the task finds the
// hand-off directory, as the shell reads it, and cache what the entry command does about the
// run's cache, or "" for a run without one.
func taskCommand(m protocol.Workload, spec config.Task, hooks *taskHooks, files, cache string, limits runLimits) executor.Command {
	params, _ := taskParams(m.Params)
	env := []string{"MCC_TASK=" + m.Task}
	for k, v := range params {
		env = append(env, "MCC_PARAM_"+k+"="+v)
	}
	slices.Sort(env)
	if hooks.dir == "" {
		files = ""
	}
	cmd := executor.Command{Script: taskEntry(spec, env, files, cache, limits.save)}
	if m.StdinBase64 != "" {
		// Checked when the start was admitted.
		input, _ := base64.StdEncoding.Strict().DecodeString(m.StdinBase64)
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd
}

// taskCache is the cache the owner gave a task's runs, held until release is called: the
// task's own, or that of the repository or organization the policy or a parameter names,
// which is the one that repository's jobs get. The name is checked twice, here and where it
// becomes a directory (cache.Manager), because a parameter's own pattern may let through what
// names no repository. ok is false for a task or a host without a cache, and for a run that
// cannot be placed in one, which runs without rather than with someone else's.
func (c *cloud) taskCache(spec config.Task, w protocol.Workload, lg *slog.Logger) (dir string, release func(), ok bool) {
	if spec.Cache == nil || c.o.Cache == nil {
		return "", nil, false
	}
	var err error
	if spec.Cache.Shared() {
		params, _ := taskParams(w.Params)
		var url string
		if url, err = spec.Cache.GitHubURL(params); err == nil {
			dir, release, err = c.o.Cache.Acquire(url)
		}
	} else {
		dir, release, err = c.o.Cache.AcquireTask(w.Task)
	}
	if err != nil {
		lg.Warn("running without a cache", "err", err)
		return "", nil, false
	}
	held := release
	return dir, func() {
		held()
		go c.o.Cache.Prune()
	}, true
}

// hostTaskCache is what a task's entry command does about its cache on the host itself: the
// directory is the cache, as for a job on the host.
func hostTaskCache(dir string) string {
	return "export MCC_CACHE_DIR=" + shellQuote(dir) + "\n" + rustCache + "mcc_rust_cache || true\n"
}

// guestTaskCache is the same in a VM, where the cache is a share, reached through a link
// without spaces in its path as a job's is.
func guestTaskCache(platform string) string {
	share, shares := macSharesDir+"/"+cacheShare, ""
	if platform == "linux" {
		share = executor.LinuxSharesDir + "/" + cacheShare
		shares = " " + shellQuote(executor.LinuxSharesDir)
	}
	return "if [ -d " + shellQuote(share) + " ]; then\n" +
		"  ln -sfn " + shellQuote(share) + ` "$HOME/.mcc-cache"` + "\n" +
		`  export MCC_CACHE_DIR="$HOME/.mcc-cache"` + "\nfi\n" +
		rustCache + "mcc_rust_cache link" + shares + " || true\n"
}

// taskOutcome is how a task ended, in the words a finish hook is told.
func (c *cloud) taskOutcome(as *assignment, ran bool) (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case as.code != "":
		return as.code, 0
	case ran:
		return "finished", as.exitCode
	}
	return "failed", 0
}

// executeTask runs a declared task on the host itself, in a directory made for it and gone
// afterwards. The run ends at the sooner of the owner's time limit and the request's.
func (c *cloud) executeTask(ctx context.Context, as *assignment, m protocol.Start, lg *slog.Logger) (bool, string) {
	spec := c.policy().Tasks[m.Workload.Task]
	hooks, err := c.prepareTask(ctx, m, spec, lg)
	started, ran := false, false
	// Registered first, so it runs last: after the task's directory has gone.
	defer func() {
		outcome, code := c.taskOutcome(as, ran)
		hooks.finish(started, outcome, code)
	}()
	if err != nil {
		return false, err.Error()
	}
	opts := executor.StartOptions{}
	if hooks.dir != "" {
		// On the host the task gets a copy, in its own directory and its own account's hands.
		opts.SharedDirs = map[string]executor.SharedDir{taskShare: {Path: hooks.dir}}
	}
	cache := ""
	if dir, release, ok := c.taskCache(spec, m.Workload, lg); ok {
		// Registered before the directory's own cleanup, so it runs after the task has gone.
		defer release()
		cache = hostTaskCache(dir)
	}

	ex := c.o.HostExecutor
	h, err := ex.Start(ctx, m.AssignmentID, protocol.ImageSpec{}, opts)
	c.meter(as, ex, h, false)
	defer func() {
		c.measure(as)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := ex.Stop(stopCtx, h); err != nil {
			lg.Error("cleaning up after the task failed", "name", h.Name, "err", err)
		}
	}()
	if err != nil {
		return false, fmt.Sprintf("preparing the task's directory: %v", err)
	}

	started = true
	var reason string
	limits := taskLimits(spec, m.Workload)
	ran, reason = c.runToExit(ctx, as, m, lg, ex, h, taskCommand(m.Workload, spec, hooks, `"$`+process.JobDirEnv+`/`+taskShare+`"`, cache, limits), limits, false)
	return ran, reason
}

// runToExit runs a task's or a script's command where the executor has made room for it, until
// it exits, is stopped, or reaches its time limit, of which it is warned first if limits says so
// (savewindow.go). guest is true when that is a VM, whose disk it then watches (guestdisk.go).
func (c *cloud) runToExit(ctx context.Context, as *assignment, m protocol.Start, lg *slog.Logger, ex executor.Executor, h executor.Handle, cmd executor.Command, limits runLimits, guest bool) (bool, string) {
	tctx, cancel := context.WithTimeout(ctx, limits.limit)
	defer cancel()

	// What the task prints stays on this host: in a file a caller can read from here, if the
	// owner keeps any. None of it goes to the control plane.
	var out io.Writer = io.Discard
	var kept *tasklog.Log
	if c.o.TaskOutput != nil {
		id := m.Workload.TaskID
		if id == "" {
			id = m.AssignmentID
		}
		l, err := c.o.TaskOutput.Create(tasklog.Meta{ID: id, Cloud: c.name, AssignmentID: m.AssignmentID, Task: cmp.Or(m.Workload.Task, m.Workload.Kind), SecretHash: m.Workload.OutputSecretHash})
		if err != nil {
			lg.Warn("the task's output will not be kept", "err", err)
		} else {
			out, kept = l, l
			go c.o.TaskOutput.Prune()
		}
	}
	end := func(exitCode *int, code string) {
		if kept == nil {
			return
		}
		kept.Close(exitCode, code)
		// Kept by the control plane too, if the tenant's plan asks and this host's owner agrees.
		if m.Workload.StoreOutput && c.policy().TaskOutput.Upload && m.Workload.TaskID != "" {
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				c.uploadOutput(m.Workload.TaskID, lg)
			}()
		}
	}

	c.setState(as.id, protocol.AgentAssignmentStateRunning, "")
	cmd.Output = out
	if guest {
		defer c.watchGuestDisk(tctx, as, ex, h, lg)()
	}
	warned := c.warnBeforeLimit(tctx, ex, h, limits, lg)
	code, err := ex.Exec(tctx, h, cmd)
	told := warned()

	switch {
	case c.fault(as) != "":
		end(nil, "failed")
		return false, c.fault(as)
	case c.stopReason(as) != "":
		c.setOutcome(as, codeStopped, 0)
		end(nil, codeStopped)
		return false, c.stopReason(as)
	case tctx.Err() == context.DeadlineExceeded:
		c.setOutcome(as, codeTimeout, 0)
		end(nil, codeTimeout)
		return false, fmt.Sprintf("stopped after its time limit of %s", limits.limit)
	case told && (err != nil || code == -1 || code == signalledTERM):
		// The warning ended it, or its connection with it: it did not get to choose an exit
		// code, so this is the time limit's doing and not a result.
		c.setOutcome(as, codeTimeout, 0)
		end(nil, codeTimeout)
		return false, fmt.Sprintf("ended when it was told that its time limit of %s was near", limits.limit)
	case err != nil:
		end(nil, "failed")
		return false, fmt.Sprintf("running task: %v", err)
	}
	// It ran to an exit. That is "finished" whatever the exit code, which goes with it.
	c.setOutcome(as, "", code)
	end(&code, "")
	if code != 0 {
		return true, fmt.Sprintf("exited with code %d", code)
	}
	return true, ""
}

// setOutcome records how a task ended, to go out with its last status.
func (c *cloud) setOutcome(as *assignment, code string, exitCode int) {
	c.mu.Lock()
	as.code, as.exitCode = code, exitCode
	c.mu.Unlock()
}

// runnerSettings is what the agent reads of a just-in-time runner configuration.
type runnerSettings struct {
	// GitHubURL is the repository or organization the runner registers with.
	GitHubURL  string `json:"gitHubUrl"`
	WorkFolder string `json:"workFolder"`
}

// runnerFiles are the files a just-in-time runner configuration holds. The runner writes each
// entry under its name, so a name that is none of these could be a file anywhere.
var runnerFiles = map[string]bool{".runner": true, ".credentials": true, ".credentials_rsaparams": true}

// errRunnerFiles is a runner configuration refused for a file it names.
var errRunnerFiles = errors.New("the runner configuration names a file that is not part of a runner's configuration")

// jitRunner reads the runner's settings from a just-in-time runner configuration: base64 JSON
// mapping runner file names to base64 file contents.
func jitRunner(encoded string) (runnerSettings, error) {
	var settings runnerSettings
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return settings, err
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil {
		return settings, err
	}
	for name := range files {
		if !runnerFiles[name] {
			return settings, errRunnerFiles
		}
	}
	runner, err := base64.StdEncoding.DecodeString(files[".runner"])
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(runner), "\uFEFF")), &settings); err != nil {
		return settings, err
	}
	if settings.GitHubURL == "" {
		return settings, fmt.Errorf("no gitHubUrl")
	}
	return settings, nil
}

// jobCache is the cache directory for the repository or organization this job's runner
// registers with.
func (c *cloud) jobCache(m protocol.Start) (string, func(), error) {
	r, err := jitRunner(m.Workload.JITConfig)
	if err != nil {
		return "", nil, fmt.Errorf("could not read the runner configuration to choose a cache: %w", err)
	}
	return c.o.Cache.Acquire(r.GitHubURL)
}

// idPattern is what an id from the control plane may be: one file name, with nothing in it
// that a path reads as a way out. The ids become names of directories, state files and VMs.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

func (c *cloud) handleStart(ctx context.Context, m protocol.Start) {
	// Before anything is done with them: every later step trusts these to be plain names.
	if !idPattern.MatchString(m.AssignmentID) || (m.Workload.TaskID != "" && !idPattern.MatchString(m.Workload.TaskID)) {
		c.log.Warn("refusing start: malformed id", "assignment", m.AssignmentID, "task", m.Workload.TaskID)
		c.send(&protocol.Status{Type: protocol.TypeStatus, AssignmentID: m.AssignmentID, State: protocol.AgentAssignmentStateFailed, Reason: "refused: the assignment or task id is not a plain name", Code: codeRefusedPolicy})
		return
	}
	c.mu.Lock()
	if existing, ok := c.assignments[m.AssignmentID]; ok {
		// Repeated start: no further effect beyond restating where it is.
		state, reason := existing.state, existing.reason
		c.mu.Unlock()
		c.send(&protocol.Status{Type: protocol.TypeStatus, AssignmentID: m.AssignmentID, State: state, Reason: reason})
		return
	}
	c.mu.Unlock()

	// A start that was already on its way when the agent began to drain. Refused for want of
	// capacity, which is the refusal the control plane takes elsewhere.
	// Only a job that what it drains for may be waiting for is taken (drain.go).
	if why := c.Draining(); why != "" && !c.takesNow(m) {
		c.log.Info("refusing start: draining", "assignment", m.AssignmentID, "why", why)
		c.send(&protocol.Status{Type: protocol.TypeStatus, AssignmentID: m.AssignmentID, State: protocol.AgentAssignmentStateFailed, Reason: "refused: this host is draining (" + why + ")", Code: codeRefusedCapacity})
		return
	}

	// Checked and counted as one step: another cloud may be asking for the same slot.
	c.a.admit.Lock()
	if reason, code := c.policyCheck(m); reason != "" {
		c.a.admit.Unlock()
		c.log.Warn("refusing start", "assignment", m.AssignmentID, "reason", reason)
		if code == codeRefusedCapacity && (c.byCompute() || c.a.vmsByCompute() || m.Workload.Urgent) {
			// The control plane sent it by an older reading, and is about to place it again.
			c.sendCapacity()
		}
		c.send(&protocol.Status{Type: protocol.TypeStatus, AssignmentID: m.AssignmentID, State: protocol.AgentAssignmentStateFailed, Reason: "refused: " + reason, Code: code})
		return
	}

	wctx, cancel := context.WithCancel(ctx)
	as := &assignment{id: m.AssignmentID, state: protocol.AgentAssignmentStateStarting, cancel: cancel, tl: newTimeline()}
	if m.Isolation == protocol.IsolationHost {
		as.host = true
		as.needs = c.needed(m.Workload)
		as.urgent = c.smallUrgent(m.Workload)
	} else {
		as.platform = guestPlatform(m.Image)
		as.vm = c.a.vmResources(m.Size)
		as.script = m.Workload.Kind == workloadScript
	}
	if m.Workload.Kind == workloadTask {
		as.task = m.Workload.Task
	}
	c.mu.Lock()
	leaving := c.a.leaving
	if !leaving {
		c.assignments[m.AssignmentID] = as
	}
	c.mu.Unlock()
	c.a.admit.Unlock()
	if leaving {
		cancel()
		c.log.Info("refusing start: switching to another agent", "assignment", m.AssignmentID)
		c.send(&protocol.Status{Type: protocol.TypeStatus, AssignmentID: m.AssignmentID, State: protocol.AgentAssignmentStateFailed, Reason: "refused: this host is switching to another agent", Code: codeRefusedCapacity})
		return
	}
	// What this cloud took, the others no longer have. Where room goes by compute, this cloud is
	// told what is left too, and so it is after an urgent run: it cannot count that for itself.
	for _, other := range c.a.clouds {
		if other != c || c.byCompute() || c.a.vmsByCompute() || as.urgent {
			other.sendCapacity()
		}
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer cancel()
		c.runAssignment(wctx, as, m)
	}()
}

func (c *cloud) handleStop(m protocol.Stop) {
	c.mu.Lock()
	as := c.assignments[m.AssignmentID]
	if as != nil && as.cancel != nil {
		as.stopReason = "stopped by control plane"
		if m.Reason != "" {
			as.stopReason += ": " + m.Reason
		}
		as.cancel()
	}
	c.mu.Unlock()
	if as == nil {
		c.log.Info("stop for unknown assignment", "assignment", m.AssignmentID)
	}
}

func (c *cloud) stopReason(as *assignment) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return as.stopReason
}

// runAssignment runs one assignment to completion. The final status is sent only after the
// VM has been deleted, or the work's directory on the host.
func (c *cloud) runAssignment(ctx context.Context, as *assignment, m protocol.Start) {
	lg := c.log.With("assignment", m.AssignmentID)
	if as.host {
		lg = lg.With("isolation", "host")
	} else {
		lg = lg.With("image", m.Image.Name)
	}
	c.setState(as.id, protocol.AgentAssignmentStateStarting, "")
	if c.policy().StayAwakeEnabled() {
		c.awake.Acquire()
		defer c.awake.Release()
	}
	var ok bool
	var reason string
	if as.task != "" {
		lg = lg.With("task", as.task)
	}
	if as.task != "" && as.host {
		ok, reason = c.executeTask(ctx, as, m, lg)
	} else if as.host {
		ok, reason = c.executeOnHost(ctx, as, m, lg)
	} else {
		ok, reason = c.execute(ctx, as, m, lg)
	}
	c.finish(as, lg, ok, reason)
	if !as.host {
		// Its VM is gone, and a warm one may take its place.
		c.a.refillWarm()
	}
}

// executeOnHost runs a runner on the host itself: in a directory made for it, holding a copy
// of the host's runner, both gone afterwards.
func (c *cloud) executeOnHost(ctx context.Context, as *assignment, m protocol.Start, lg *slog.Logger) (bool, string) {
	ex := c.o.HostExecutor
	runner := c.hostRunner()
	if runner == "" {
		return false, "this host has no Actions runner yet"
	}
	opts := executor.StartOptions{SharedDirs: map[string]executor.SharedDir{runnerShare: {Path: runner}}}
	if c.policy().HostTasks.Persistent() {
		// The runner is new for every job; only its work folder is kept, for the repository or
		// organization the runner registers with and no one else. Downloaded actions and
		// temporary files are not kept: the next job would run a cached action as it found it.
		r, err := jitRunner(m.Workload.JITConfig)
		if err != nil {
			return false, "could not read the runner configuration to choose a workspace"
		}
		opts.KeptDirs = []executor.KeptDir{{
			Link: runnerShare + "/_work",
			Key:  strings.TrimPrefix(strings.ToLower(r.GitHubURL), "https://"),
			Wipe: []string{"_actions", "_temp"},
		}}
	}
	var env []string
	as.tl.stage(stageShares)
	if c.o.Cache != nil {
		if dir, release, err := c.jobCache(m); err != nil {
			lg.Warn("running without a cache", "err", err)
		} else {
			env = append(env, "MCC_CACHE_DIR="+dir)
			defer func() {
				release()
				go c.o.Cache.Prune()
			}()
		}
	}
	as.tl.stage(stageRunnerCopy)
	h, err := ex.Start(ctx, m.AssignmentID, protocol.ImageSpec{}, opts)
	c.meter(as, ex, h, false)
	defer func() {
		c.measure(as)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := ex.Stop(stopCtx, h); err != nil {
			lg.Error("cleaning up after the work failed", "name", h.Name, "err", err)
		} else {
			lg.Info("work directory deleted", "name", h.Name)
		}
	}()
	if err != nil {
		return false, fmt.Sprintf("preparing the work's directory: %v", err)
	}
	return c.runRunner(ctx, as, m, lg, ex, h, hostRunnerScript, env, stageRunnerConnect, false)
}

func (c *cloud) execute(ctx context.Context, as *assignment, m protocol.Start, lg *slog.Logger) (bool, string) {
	// taskRan tells a task's finish hook that the task started, and whether it ran to an exit.
	taskRan := func(bool) {}

	as.tl.stage(stagePrepare)
	if !c.o.Executor.Ready(ctx, m.Image) {
		lg.Info("preparing image before start")
		if err := c.o.Executor.Prepare(ctx, m.Image); err != nil {
			return false, fmt.Sprintf("preparing image: %v", err)
		}
		c.mu.Lock()
		c.ready[m.Image.Name] = true
		c.mu.Unlock()
	}

	// A script is not a GitHub job: it gets no runner and no job cache, only the VM.
	runner := m.Workload.Kind == workloadGitHubRunner
	if runner && c.usesSlot(m.Image) {
		return c.executeInSlot(ctx, as, m, lg)
	}
	opts := executor.StartOptions{
		Resources:      as.vm,
		IsolateNetwork: c.policy().NetworkIsolation() && c.isolationOK,
	}
	opts.SharedDirs = map[string]executor.SharedDir{}
	opts.Stage = as.tl.stage
	as.tl.stage(stageShares)
	// A task gets no runner: it gets what its owner's hooks hand it, and a cache if its owner
	// gave it one.
	var spec config.Task
	hooks := &taskHooks{}
	taskCache := ""
	if m.Workload.Kind == workloadTask {
		spec = c.policy().Tasks[m.Workload.Task]
		var err error
		hooks, err = c.prepareTask(ctx, m, spec, lg)
		started, ran := false, false
		// Registered before the VM's own cleanup, so it runs after the VM is gone and can no
		// longer change what the finish hook reads.
		defer func() {
			outcome, code := c.taskOutcome(as, ran)
			hooks.finish(started, outcome, code)
		}()
		if err != nil {
			return false, err.Error()
		}
		if hooks.dir != "" {
			opts.SharedDirs[taskShare] = executor.SharedDir{Path: hooks.dir, Writable: true}
		}
		taskRan = func(r bool) { started, ran = true, r }
		if dir, release, ok := c.taskCache(spec, m.Workload, lg); ok {
			opts.SharedDirs[cacheShare] = executor.SharedDir{Path: dir, Writable: true}
			// Registered before the VM's own cleanup, so it runs after the VM is gone.
			defer release()
			taskCache = guestTaskCache(guestPlatform(m.Image))
		}
	}
	if runner && c.policy().SharedRunnerEnabled() && c.o.Runner != nil {
		if dir := c.o.Runner.Current(guestPlatform(m.Image)); dir != "" {
			opts.SharedDirs[runnerShare] = executor.SharedDir{Path: dir}
		}
	}
	if runner && c.o.Cache != nil {
		// A job that cannot be placed in a cache runs without one rather than sharing
		// someone else's.
		if dir, release, err := c.jobCache(m); err != nil {
			lg.Warn("running without a cache", "err", err)
		} else {
			opts.SharedDirs[cacheShare] = executor.SharedDir{Path: dir, Writable: true}
			// Registered before the VM's own cleanup, so it runs after the VM is gone.
			defer func() {
				release()
				go c.o.Cache.Prune()
			}()
		}
	}
	if runner && c.o.HostNix != nil {
		// A job that cannot have the host's store runs without it, as on any other host.
		if dir, remove, err := c.o.HostNix.Snapshot(ctx, m.AssignmentID); err != nil {
			lg.Warn("running without the host's Nix store", "err", err)
		} else {
			opts.SharedDirs[nixStoreShare] = executor.SharedDir{Path: c.o.HostNix.Store()}
			opts.SharedDirs[nixStateShare] = executor.SharedDir{Path: dir}
			defer remove()
		}
	}
	// A warm VM holds no slot of its own, so this VM may need one stopped first, as a job given
	// a slot does (executeInSlot): to stay within max_vms, and within Apple's two macOS guests.
	if w := c.a.warm; w != nil {
		w.makeRoom(guestPlatform(m.Image), as.vm)
	}
	started := time.Now()
	as.tl.stage(stageStart)
	h, err := c.o.Executor.Start(ctx, m.AssignmentID, m.Image, opts)
	as.tl.stage("")
	if err != nil {
		return false, fmt.Sprintf("starting VM: %v", err)
	}
	c.meter(as, c.o.Executor, h, false)
	defer func() {
		c.measure(as)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := c.o.Executor.Stop(stopCtx, h); err != nil {
			lg.Error("deleting VM failed", "vm", h.Name, "err", err)
		} else {
			lg.Info("VM deleted", "vm", h.Name)
		}
	}()
	lg.Info("VM started", "vm", h.Name, "boot", time.Since(started).Round(time.Millisecond))

	if m.Workload.Kind == workloadTask {
		taskRan(false)
		limits := taskLimits(spec, m.Workload)
		if limits.save > 0 {
			taskCache += writeTaskPID
		}
		ran, reason := c.runToExit(ctx, as, m, lg, c.o.Executor, h,
			taskCommand(m.Workload, spec, hooks, guestTaskFiles(guestPlatform(m.Image)), taskCache, limits), limits, true)
		taskRan(ran)
		return ran, reason
	}
	if !runner {
		return c.runToExit(ctx, as, m, lg, c.o.Executor, h,
			executor.Command{Script: scriptEntry, Stdin: strings.NewReader(m.Workload.Script)}, runLimits{limit: soonerLimit(c.policy().ScriptTimeout(), m.Workload)}, true)
	}
	return c.runRunner(ctx, as, m, lg, c.o.Executor, h, entryScript(m.Image), nil, stageRunnerCopy, true)
}

// runRunner runs the runner's entry command where the executor has made room for it, and
// watches its output for the job being taken, and until then for the stages on the way to it.
// first is the stage the entry command begins with. guest is true when it runs in a VM, whose
// disk it then watches (guestdisk.go).
func (c *cloud) runRunner(ctx context.Context, as *assignment, m protocol.Start, lg *slog.Logger, ex executor.Executor, h executor.Handle, script string, env []string, first string, guest bool) (bool, string) {
	var busy atomic.Bool
	// What the runner said last before any job, kept to explain a runner that never took one.
	var last lastLines
	read := make(chan struct{})
	pr, pw := io.Pipe()
	go func() {
		defer close(read)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if strings.Contains(line, jobTakenMarker) && !busy.Swap(true) {
				as.tl.stage("")
				lg.Info("runner took a job", as.tl.attrs()...)
			}
			if !busy.Load() {
				if name, ok := strings.CutPrefix(line, stageMarker); ok && stageName.MatchString(name) {
					as.tl.stage(name)
					continue
				}
				if strings.Contains(line, listeningMarker) {
					as.tl.stage(stageJobWait)
				}
				last.add(line)
			}
			lg.Debug("runner", "line", line)
		}
		// A line too long to scan must not leave the workload blocked on a full pipe.
		_, _ = io.Copy(io.Discard, pr)
	}()

	// Stop a runner that never gets a job, even if the control plane is unreachable.
	if t := time.Duration(m.Workload.IdleTimeoutSeconds) * time.Second; t > 0 {
		timer := time.AfterFunc(t, func() {
			if !busy.Load() {
				c.mu.Lock()
				as.stopReason = "idle timeout"
				c.mu.Unlock()
				as.cancel()
			}
		})
		defer timer.Stop()
	}

	c.setState(as.id, protocol.AgentAssignmentStateRunning, "")
	as.tl.stage(first)
	if guest {
		defer c.watchGuestDisk(ctx, as, ex, h, lg)()
	}
	code, err := ex.Exec(ctx, h, executor.Command{
		Script: script,
		Env:    env,
		Stdin:  strings.NewReader(m.Workload.JITConfig + "\n"),
		Output: pw,
	})
	pw.Close()
	<-read
	as.tl.stage("")

	switch {
	case c.fault(as) != "":
		return false, c.fault(as)
	case c.stopReason(as) != "":
		return true, c.stopReason(as)
	case err != nil:
		return busy.Load(), fmt.Sprintf("running workload: %v", err)
	case code != 0 && !busy.Load():
		// Nothing of a job's is in this: no job was taken. It is the runner's own words, and
		// without them the failure says nothing anyone can act on.
		said := last.String()
		lg.Warn("the runner exited before taking a job", append([]any{"code", code, "said", said}, as.tl.attrs()...)...)
		if said == "" {
			return false, fmt.Sprintf("runner exited with code %d before taking a job", code)
		}
		return false, fmt.Sprintf("runner exited with code %d before taking a job; it said: %s", code, said)
	default:
		return true, ""
	}
}

// lastLines keeps the last few lines of output that say anything.
type lastLines struct {
	mu    sync.Mutex
	lines []string
}

const (
	keptLines     = 4
	keptLineBytes = 240
)

func (l *lastLines) add(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if len(line) > keptLineBytes {
		line = line[:keptLineBytes] + "..."
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > keptLines {
		l.lines = l.lines[len(l.lines)-keptLines:]
	}
}

func (l *lastLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, " | ")
}

func (c *cloud) finish(as *assignment, lg interface{ Info(string, ...any) }, ok bool, reason string) {
	state := protocol.AgentAssignmentStateFinished
	if !ok {
		state = protocol.AgentAssignmentStateFailed
	}
	lg.Info("assignment ended", "state", state, "reason", reason)
	c.setState(as.id, state, reason)
}
