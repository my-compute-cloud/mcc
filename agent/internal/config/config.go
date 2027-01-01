// Package config holds the agent's on-disk state and the owner's local policy.
//
// Files live in one directory (MCC_HOME, default ~/Library/Application Support/mcc on macOS):
//
//	identity.key  Ed25519 private key, mode 0600, created by `mcc enroll`
//	state.json    server URL and host id, written by `mcc enroll`
//	policy.json   local policy, edited only by the host owner
//	runner/       cached GitHub Actions runner, shared read-only into VMs
//
//	clouds/       other clouds the machine is enrolled in, each with a key, state and policy
//	              of its own (clouds.go)
//
// Job caches (policy cache_dir) live wherever the owner puts them, not here.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Dir returns the agent's state directory.
func Dir() (string, error) {
	if d := os.Getenv("MCC_HOME"); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "mcc"), nil
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "mcc"), nil
	}
	return filepath.Join(home, ".config", "mcc"), nil
}

// State is what enrollment records.
type State struct {
	ServerURL string `json:"server_url"`
	HostID    string `json:"host_id"`
	TenantID  string `json:"tenant_id"`
}

func LoadState(dir string) (State, error) {
	var s State
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, fmt.Errorf("this host is not enrolled; run `mcc enroll --server URL TOKEN` first")
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func SaveState(dir string, s State) error {
	b, _ := json.MarshalIndent(s, "", "  ")
	return writeFile(filepath.Join(dir, "state.json"), b, 0o600)
}

func writeFile(p string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Policy is the host owner's local policy. The control plane cannot override it: a start that
// breaks it is refused with a reason.
type Policy struct {
	// MaxVMs caps concurrent VMs. Apple's licence allows two macOS VMs per host. Left out of the
	// file it is 2, or NoLimit with VMAdmit "compute".
	MaxVMs int `json:"max_vms"`
	// VMAdmit is how the host decides whether it has room for another VM: "slots" (the default)
	// counts them, up to MaxVMs; "compute" goes by the memory and CPU the VM's size takes and the
	// machine has to give, as HostTasks.Admit does for work on the host itself, with the same
	// overcommit and reserve. Only such a host gives VMs larger than its own size.
	VMAdmit string `json:"vm_admit"`
	// KeepRoomForVMs is, where VMs and work on the host itself both go by compute, how many VMs
	// of the host's own size such work always leaves room for. A task may wait for its own CI,
	// which would never start on a host that tasks had filled. Nil means 1.
	KeepRoomForVMs *int `json:"keep_room_for_vms"`
	// AllowedImages are glob patterns (path.Match syntax, plus a trailing *) matched against
	// image sources. Empty means any image of the account.
	AllowedImages []string `json:"allowed_images"`
	// ExcludedImages are patterns of the same kind for images this host does not run, even
	// ones AllowedImages matches.
	ExcludedImages []string `json:"excluded_images"`
	// AllowedGitHubURLs restricts which repositories or organizations runners may register
	// with, for example "https://github.com/your-org". An entry ending in /*, such as
	// "https://github.com/you/*", takes every repository of that account and the account
	// itself. Empty allows any.
	AllowedGitHubURLs []string `json:"allowed_github_urls"`
	// CPUs and MemoryMB per VM. Zero means half the host's.
	CPUs     int `json:"cpus"`
	MemoryMB int `json:"memory_mb"`
	// ActiveHours like "22:00-07:00" in local time. Empty means always.
	ActiveHours string `json:"active_hours"`
	// StayAwake prevents idle sleep while any VM runs.
	StayAwake *bool `json:"stay_awake"`
	// IsolateNetwork restricts VMs to internet-only access using Tart's Softnet.
	IsolateNetwork *bool `json:"isolate_network"`
	// RequireNetworkIsolation refuses to run VMs when isolation is unavailable instead of
	// falling back to shared networking.
	RequireNetworkIsolation bool `json:"require_network_isolation"`
	// SharedRunner keeps a current GitHub Actions runner on the host and shares it into each
	// VM, instead of relying on the version baked into the image.
	SharedRunner *bool `json:"shared_runner"`
	// ImageRefreshHours re-pulls images this often. Zero disables refresh.
	ImageRefreshHours int `json:"image_refresh_hours"`
	// DiskGB is each VM's disk size. Zero, or less than the image's, keeps the image's size.
	DiskGB int `json:"disk_gb"`
	// Xcode is the path of an Xcode.app on this host to copy into macOS images, so that jobs
	// have Xcode although the image was published without it. Empty copies nothing.
	Xcode string `json:"xcode"`
	// XcodeMetalToolchain also installs Apple's Metal Toolchain, which Xcode 26 and later
	// download separately, wherever Xcode is added. Nil means yes.
	XcodeMetalToolchain *bool `json:"xcode_metal_toolchain"`
	// PreloadImages are container images to pull into Linux images on this host, so that jobs
	// start their containers and services without pulling them: for example "mysql:8.4".
	PreloadImages []string `json:"preload_images"`
	// CacheDir is a host directory where jobs keep downloads between runs. Empty gives jobs
	// no cache: nothing a job writes then outlives it.
	CacheDir string `json:"cache_dir"`
	// CacheScope is who shares a cache: "runner" (the default) gives each repository or
	// organization that runners register with its own; "host" gives every job the same one.
	CacheScope string `json:"cache_scope"`
	// CacheMaxGB is the size above which the least recently used caches are deleted. Zero
	// means no limit. Within each cache, what builds left is trimmed by age (Retention).
	CacheMaxGB int `json:"cache_max_gb"`
	// MinFreeDisk is the free space below which the host takes no new work, on any volume it
	// keeps VMs, warm VMs' slots or job caches on: a percentage of that volume ("5%") or a size
	// ("50GB", "1TB"). A VM's disk grows on the host as its guest writes, and on a full volume
	// the guest's writes fail and its job hangs. Empty means 5%.
	MinFreeDisk string `json:"min_free_disk"`
	// ResumeFreeDisk is the free space at which the host takes work again, of the same kinds.
	// Empty means half as much again as MinFreeDisk.
	ResumeFreeDisk string `json:"resume_free_disk"`
	// ShareNixStore shares this host's Nix store with each job's VM, read-only, so that
	// Nix in the VM copies what the host already has instead of building or downloading it.
	// Every job on the host can then read everything in the store.
	ShareNixStore bool `json:"share_nix_store"`
	// WarmVMs is the most VMs the host keeps booted and waiting for its pools, so that a job
	// starts without waiting for a boot: 0 for none. An image's warm VMs are shared out among
	// the hosts of its pools, and this is the most this host is given over all images, of which
	// at most two of a macOS image. A waiting VM holds one of max_vms and the memory it was
	// given. Unset means as many as max_vms.
	WarmVMs *int `json:"warm_vms"`
	// HostTasks lets work run on this host itself, without a virtual machine. Off unless the
	// owner turns it on: such work is not isolated from the host.
	HostTasks HostTasks `json:"host_tasks"`
	// Tasks are commands the control plane may ask this host to run, by name. The owner writes
	// each command here; a request can only choose one and give values for the parameters it
	// declares. Where one runs is its pool's to say: in a VM of the pool's image, or on the host
	// itself, which needs host_tasks.
	Tasks map[string]Task `json:"tasks"`
	// AllowedWorkloads are the kinds of work this host takes from the control plane:
	// "github-runner", and "script", a shell script the caller wrote, which runs only inside a
	// VM. Declared tasks need no entry: declaring one is the yes.
	//
	// Absent (or null) means GitHub runners only, so that a newer agent never does more than
	// the one before it unless the owner says so. An empty list means what it says: nothing
	// but the tasks the policy declares, so no GitHub Actions jobs and no scripts. A pointer,
	// because the two must not be confused; read it through Workloads or WorkloadAllowed.
	AllowedWorkloads *[]string `json:"allowed_workloads"`
	// ScriptTimeoutSeconds is the longest a script may run. Zero means an hour.
	ScriptTimeoutSeconds int `json:"script_timeout_seconds"`
	// LogLevel is "debug" to have the agent log everything, including each line a runner
	// prints before it takes a job. Empty or "info" is the usual amount.
	LogLevel string `json:"log_level,omitempty"`
	// UpgradeWaitMinutes is how long running work may hold back a switch to a newer agent
	// that has been installed. After it the agent switches anyway and what is left is
	// stopped. Absent means six hours; 0 means as long as it takes.
	UpgradeWaitMinutes *int `json:"upgrade_wait_minutes,omitempty"`
	// TaskOutput is how much of what tasks print is kept on this host, and for how long.
	TaskOutput TaskOutput `json:"task_output"`
	// Retention is how long what work leaves on the host is kept once nothing uses it
	// (retention.go).
	Retention Retention `json:"retention"`
	// Tailnet puts this machine on one cloud's tailnet (docs/tailnet.md). Absent: the agent
	// never touches the machine's Tailscale, and no cloud is told it may.
	Tailnet *Tailnet `json:"tailnet,omitempty"`
}

// Tailnet is what the owner lets one cloud's tailnet have of this machine. A machine runs one
// tailscaled, so it is on one tailnet, and it is the machine's policy that names it.
type Tailnet struct {
	// Cloud is the enrollment whose tailnet to join. Empty means "default".
	Cloud string `json:"cloud,omitempty"`
	// Routes are the subnets this machine offers the tailnet, such as 192.168.1.0/24. The
	// tailnet's own admin still approves each.
	Routes []string `json:"routes"`
	// ExitNode offers this machine as a way out to the internet.
	ExitNode bool `json:"exit_node"`
	// Hostname is the machine's name on the tailnet. Empty is Tailscale's choice, the OS's.
	Hostname string `json:"hostname,omitempty"`
	// Tailscale is the full path of the tailscale CLI, when it is not where the agent looks.
	Tailscale string `json:"tailscale,omitempty"`
}

// TailnetFor is the tailnet section if it names the cloud, or nil.
func (p Policy) TailnetFor(cloud string) *Tailnet {
	if p.Tailnet == nil {
		return nil
	}
	name := p.Tailnet.Cloud
	if name == "" {
		name = DefaultCloud
	}
	if name != cloud {
		return nil
	}
	return p.Tailnet
}

var tailnetHostname = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func (t *Tailnet) validate() error {
	if t.Cloud != "" {
		if err := CheckCloudName(t.Cloud); err != nil {
			return err
		}
	}
	for _, r := range t.Routes {
		pre, err := netip.ParsePrefix(r)
		if err != nil {
			return fmt.Errorf("routes: %q is not a subnet such as 192.168.1.0/24", r)
		}
		if pre != pre.Masked() {
			return fmt.Errorf("routes: %q has host bits set; did you mean %s?", r, pre.Masked())
		}
		if pre.Bits() == 0 {
			return fmt.Errorf("routes: %q is everything; use exit_node instead", r)
		}
	}
	if t.Hostname != "" && !tailnetHostname.MatchString(t.Hostname) {
		return fmt.Errorf("hostname: %q is not a host name", t.Hostname)
	}
	if t.Tailscale != "" && !filepath.IsAbs(t.Tailscale) {
		return fmt.Errorf("tailscale: give the CLI's full path")
	}
	return nil
}

// TaskOutput limits the output kept of tasks. Zero values mean the defaults.
type TaskOutput struct {
	// MaxMB is the most kept of one run. What a task prints beyond it is dropped. Default 64.
	MaxMB int `json:"max_mb"`
	// TotalMB is the most kept of all runs together; the oldest go first. Default 1024.
	TotalMB int `json:"total_mb"`
	// KeepDays is how long a run's output is kept after it ends. Default 7.
	KeepDays int `json:"keep_days"`
	// Upload lets this host send a finished task's output to the control plane, where the
	// tenant's plan keeps it for a time. Off by default: it is the one way output leaves the
	// host in a form the control plane can read.
	Upload bool `json:"upload"`
	// Listen is an address, such as "0.0.0.0:7443", on which this host gives a task's output
	// to whoever shows that task's secret. Empty, the default, means the host accepts no
	// connections at all and output is read on the host itself.
	Listen string `json:"listen"`
	// Address is the host:port callers are told to connect to, when it is not what Listen
	// says: a name others can resolve, or the outside of a port forward.
	Address string `json:"address"`
}

// Reachable is the host:port callers are told to connect to, or "" if the host does not listen.
func (o TaskOutput) Reachable() string {
	if o.Listen == "" {
		return ""
	}
	if o.Address != "" {
		return o.Address
	}
	host, port, err := net.SplitHostPort(o.Listen)
	if err != nil {
		return ""
	}
	// An address that means "every interface" is not one to connect to.
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		if name, err := os.Hostname(); err == nil {
			host = name
		}
	}
	return net.JoinHostPort(host, port)
}

func (o TaskOutput) validate() error {
	if o.MaxMB < 0 || o.TotalMB < 0 || o.KeepDays < 0 {
		return fmt.Errorf("policy: task_output values must not be negative")
	}
	for name, v := range map[string]string{"listen": o.Listen, "address": o.Address} {
		if v == "" {
			continue
		}
		if _, port, err := net.SplitHostPort(v); err != nil || port == "" {
			return fmt.Errorf("policy: task_output.%s must be host:port", name)
		}
	}
	if o.Address != "" && o.Listen == "" {
		return fmt.Errorf("policy: task_output.address means nothing without task_output.listen")
	}
	return nil
}

// Needs is what a run on the host itself is expected to use: CPUs on average, and memory at its
// peak.
type Needs struct {
	CPUCores float64 `json:"cpu_cores"`
	MemoryMB int     `json:"memory_mb"`
}

// DefaultNeeds is what a run is taken to need when neither its request nor its task says: enough
// for a build of some size, so that work of unknown weight does not crowd the host. The control
// plane assumes the same (control-plane/src/scheduler/room.ts).
var DefaultNeeds = Needs{CPUCores: 3, MemoryMB: 6144}

// Needed is what a run of the task is expected to use when its request does not say.
func (t Task) Needed() Needs {
	if t.Needs != nil {
		return *t.Needs
	}
	return DefaultNeeds
}

// Task is one command the owner lets the control plane ask for.
type Task struct {
	// Command is the program and its arguments, run as written: no shell reads it. The program
	// is named by its full path: a path in the pool's image when the task runs in a VM, and on
	// this host when it runs on the host itself.
	Command []string `json:"command"`
	// Params are the parameters a request may set, each with the pattern its value must match
	// in full. A request that sets anything else is refused. The command finds a value in the
	// environment variable MCC_PARAM_<NAME>, and never on its command line.
	Params map[string]string `json:"params"`
	// TimeoutSeconds is the longest it may run. Zero means an hour.
	TimeoutSeconds int `json:"timeout_seconds"`
	// SaveSeconds is how long before its time limit a run is told that the limit is near, with
	// SIGTERM to the command itself, so that it can save its work and exit. The time is part of
	// the limit, not added to it. Zero, the default, tells it nothing: a command that does not
	// handle SIGTERM would only end sooner.
	SaveSeconds int `json:"save_seconds"`
	// MaxConcurrent is how many runs of it there may be at once. Zero means as many as the
	// host's slots allow: its VM slots through a pool with an image, host_tasks.max otherwise.
	MaxConcurrent int `json:"max_concurrent"`
	// Needs is what a run is expected to use, for a host that admits work by compute
	// (host_tasks.admit) and a request that does not say.
	Needs *Needs `json:"needs"`
	// Stdin lets a request give the task input, which it reads on its standard input exactly
	// as the caller sent it. False means a request with input is refused.
	Stdin bool `json:"stdin"`
	// Prepare is a program this host runs, as the agent's own account, before each run of the
	// task: the place to fetch what the task needs and the caller must not choose, such as a
	// credential from a password manager. Each KEY=value line it prints becomes an environment
	// variable of the task, and each file it leaves in $MCC_HOOK_DIR is one the task finds in
	// $MCC_TASK_FILES. If it fails the task does not run.
	Prepare []string `json:"prepare"`
	// Finish is a program this host runs, as the agent's own account, after each run that
	// Prepare let start, however the run ended. It finds in $MCC_HOOK_DIR what the task left
	// in $MCC_TASK_FILES (for a task in a VM), before both are deleted.
	Finish []string `json:"finish"`
	// HookTimeoutSeconds is the longest Prepare or Finish may run. Zero means two minutes.
	HookTimeoutSeconds int `json:"hook_timeout_seconds"`
	// Cache gives each run a directory under cache_dir that outlives it, named in
	// MCC_CACHE_DIR as a job's is. Absent, the default, gives it none: a writable directory
	// is the one thing a run can leave for a later one, so the owner says who shares it.
	Cache *TaskCache `json:"cache,omitempty"`
}

// TaskCache says whose cache a task's runs use. With neither field set the task has one of
// its own, which only its runs see. With one of them it is the cache of a repository or
// organization: the very one GitHub Actions jobs get whose runners register with it, under
// cache_scope "runner". Under cache_scope "host" there is one cache, and the task shares it.
type TaskCache struct {
	// Repository names it in the policy: "owner/name", an organization's "owner", or the full
	// URL runners register with, for a GitHub that is not github.com.
	Repository string `json:"repository,omitempty"`
	// RepositoryParam is the name of a parameter of the task whose value names it, in the same
	// forms: for a task that works on whichever repository a request names. A run whose
	// request leaves the parameter out, or gives a value that names no repository, runs
	// without a cache rather than with someone else's.
	RepositoryParam string `json:"repository_param,omitempty"`
}

// Shared reports whether the cache is a repository's, not the task's own.
func (c TaskCache) Shared() bool { return c.Repository != "" || c.RepositoryParam != "" }

// repositoryName is an owner, or an owner and a repository, each a plain name: nothing a path
// reads as a way out. The policy's own pattern for a parameter may allow "owner/..".
var repositoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)?$`)

// RepositoryURL is the URL runners register with for a repository or organization named as a
// task's cache names one, or why the name is not one.
func RepositoryURL(name string) (string, error) {
	rest, full := strings.CutPrefix(name, "https://")
	if !full {
		rest = "github.com/" + name
	}
	host, repo, _ := strings.Cut(strings.TrimSuffix(rest, "/"), "/")
	if !repositoryName.MatchString(host) || strings.Contains(host, "/") || !repositoryName.MatchString(repo) {
		return "", fmt.Errorf("%q does not name a repository or organization", name)
	}
	return "https://" + host + "/" + repo, nil
}

// GitHubURL is the URL of the repository or organization whose cache a run with these
// parameters uses. Only for a cache that is Shared.
func (c TaskCache) GitHubURL(params map[string]string) (string, error) {
	if c.RepositoryParam == "" {
		return RepositoryURL(c.Repository)
	}
	v, ok := params[c.RepositoryParam]
	if !ok {
		return "", fmt.Errorf("the request has no %s to say whose cache", c.RepositoryParam)
	}
	return RepositoryURL(v)
}

// HookTimeout is the longest one of the task's hooks may run.
func (t Task) HookTimeout() time.Duration {
	if t.HookTimeoutSeconds <= 0 {
		return 2 * time.Minute
	}
	return time.Duration(t.HookTimeoutSeconds) * time.Second
}

// Hooks reports whether the task has a program the host runs around it.
func (t Task) Hooks() bool { return len(t.Prepare) > 0 || len(t.Finish) > 0 }

// Workloads are the kinds of work the owner lets run here, with the default filled in: GitHub
// runners only when the policy does not say, and nothing (other than declared tasks) when it
// says an empty list. Never nil.
func (p Policy) Workloads() []string {
	if p.AllowedWorkloads == nil {
		return []string{"github-runner"}
	}
	return append([]string{}, *p.AllowedWorkloads...)
}

// WorkloadAllowed reports whether the owner lets this kind of work run here.
func (p Policy) WorkloadAllowed(kind string) bool {
	return slices.Contains(p.Workloads(), kind)
}

// TasksOnly reports whether the host takes nothing but the tasks its policy declares: no GitHub
// Actions jobs and no scripts.
func (p Policy) TasksOnly() bool { return len(p.Workloads()) == 0 }

// ScriptTimeout is the longest a script may run.
// UpgradeWait is how long running work may hold back a switch to a newer agent. Zero means
// as long as it takes.
func (p Policy) UpgradeWait() time.Duration {
	if p.UpgradeWaitMinutes == nil {
		return 6 * time.Hour
	}
	return time.Duration(*p.UpgradeWaitMinutes) * time.Minute
}

func (p Policy) ScriptTimeout() time.Duration {
	if p.ScriptTimeoutSeconds <= 0 {
		return time.Hour
	}
	return time.Duration(p.ScriptTimeoutSeconds) * time.Second
}

// Timeout is the longest the task may run.
func (t Task) Timeout() time.Duration {
	if t.TimeoutSeconds <= 0 {
		return time.Hour
	}
	return time.Duration(t.TimeoutSeconds) * time.Second
}

// Save is how much of a run's limit is kept for saving its work: SaveSeconds, or half of a
// limit that a request made too short for that.
func (t Task) Save(limit time.Duration) time.Duration {
	return min(time.Duration(t.SaveSeconds)*time.Second, limit/2)
}

var (
	taskName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	paramName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,39}$`)
)

// paramPattern compiles a parameter's pattern so that it must match the whole value.
func paramPattern(p string) (*regexp.Regexp, error) {
	return regexp.Compile(`\A(?:` + p + `)\z`)
}

// CheckParams says why a request's parameters are not ones the owner allows, or nil.
func (t Task) CheckParams(params map[string]string) error {
	for k, v := range params {
		pattern, ok := t.Params[k]
		if !ok {
			return fmt.Errorf("the task has no parameter %s", k)
		}
		re, err := paramPattern(pattern)
		if err != nil || !re.MatchString(v) {
			return fmt.Errorf("the value of %s is not one the task allows", k)
		}
	}
	return nil
}

func (p Policy) validateTasks() error {
	for name, t := range p.Tasks {
		if !taskName.MatchString(name) {
			return fmt.Errorf("policy: tasks: %q is not a task name", name)
		}
		for hook, argv := range map[string][]string{"prepare": t.Prepare, "finish": t.Finish} {
			if len(argv) == 0 {
				continue
			}
			if !filepath.IsAbs(argv[0]) {
				return fmt.Errorf("policy: tasks.%s.%s must start with the full path of a program", name, hook)
			}
			for _, arg := range argv {
				if strings.ContainsRune(arg, 0) {
					return fmt.Errorf("policy: tasks.%s.%s has an argument that cannot be passed to a program", name, hook)
				}
			}
		}
		if t.HookTimeoutSeconds < 0 {
			return fmt.Errorf("policy: tasks.%s.hook_timeout_seconds must not be negative", name)
		}
		if len(t.Command) == 0 || !filepath.IsAbs(t.Command[0]) {
			return fmt.Errorf("policy: tasks.%s.command must start with the full path of a program", name)
		}
		for _, arg := range t.Command {
			if strings.ContainsRune(arg, 0) {
				return fmt.Errorf("policy: tasks.%s.command has an argument that cannot be passed to a program", name)
			}
		}
		for k, pattern := range t.Params {
			if !paramName.MatchString(k) {
				return fmt.Errorf("policy: tasks.%s.params: %q must be upper-case letters, digits and _", name, k)
			}
			if _, err := paramPattern(pattern); err != nil {
				return fmt.Errorf("policy: tasks.%s.params.%s: %w", name, k, err)
			}
		}
		if t.TimeoutSeconds < 0 || t.MaxConcurrent < 0 {
			return fmt.Errorf("policy: tasks.%s: timeout_seconds and max_concurrent must not be negative", name)
		}
		if n := t.Needs; n != nil && (n.CPUCores <= 0 || n.MemoryMB <= 0) {
			return fmt.Errorf("policy: tasks.%s.needs must have cpu_cores and memory_mb, both above 0", name)
		}
		if t.SaveSeconds < 0 {
			return fmt.Errorf("policy: tasks.%s.save_seconds must not be negative", name)
		}
		if time.Duration(t.SaveSeconds)*time.Second > t.Timeout()/2 {
			return fmt.Errorf("policy: tasks.%s.save_seconds must be at most half of its time limit of %s", name, t.Timeout())
		}
		if c := t.Cache; c != nil {
			if p.CacheDir == "" {
				return fmt.Errorf("policy: tasks.%s.cache needs cache_dir, which says where caches are kept", name)
			}
			if c.Repository != "" && c.RepositoryParam != "" {
				return fmt.Errorf("policy: tasks.%s.cache has both repository and repository_param; choose one", name)
			}
			if c.Repository != "" {
				if _, err := RepositoryURL(c.Repository); err != nil {
					return fmt.Errorf("policy: tasks.%s.cache.repository: %w", name, err)
				}
			}
			if _, declared := t.Params[c.RepositoryParam]; c.RepositoryParam != "" && !declared {
				return fmt.Errorf("policy: tasks.%s.cache.repository_param %q is not a parameter of the task", name, c.RepositoryParam)
			}
		}
	}
	return nil
}

// HostTasks is the owner's say on work that runs on the host itself.
type HostTasks struct {
	Enabled bool `json:"enabled"`
	// Max is how much such work runs at once. Zero means one, or with Admit "compute" as much as
	// there is room for.
	Max int `json:"max"`
	// Admit is how the host decides whether it has room for more: "slots" (the default) counts
	// what runs, up to Max; "compute" goes by the CPU and memory that work needs and the machine
	// has to give.
	Admit string `json:"admit"`
	// CPUOvercommit is, with Admit "compute", how much CPU work may be expected to use together,
	// as a multiple of what the machine has: work is seldom busy all at once. Zero means 1.5.
	CPUOvercommit float64 `json:"cpu_overcommit"`
	// MemoryReserveMB is, with Admit "compute", the memory kept free of such work. Zero means 8
	// GB or a tenth of the machine's, whichever is more.
	MemoryReserveMB int `json:"memory_reserve_mb"`
	// Dir is where each piece of work gets its directory. Empty means work/ in the agent's own
	// directory. With User set it must be a directory that user can write to.
	Dir string `json:"dir"`
	// Workspace is "fresh" (the default): a new directory for each piece of work, deleted
	// afterwards. "persistent" keeps a GitHub job's checkouts and tool downloads between jobs
	// of the same repository or organization, so that later jobs start warm. Jobs that share
	// them can affect one another.
	Workspace string `json:"workspace"`
	// GitHubRunner lets GitHub Actions jobs run on the host. A workflow is arbitrary code, so
	// this needs its own yes, and allowed_github_urls must say whose workflows.
	GitHubRunner bool `json:"github_runner"`
	// User is the account work runs as, entered with sudo. The agent's own account can read
	// the agent's key and edit this policy, so work only runs as it if AllowSameUser says so.
	User          string `json:"user"`
	AllowSameUser bool   `json:"allow_same_user"`
}

// Persistent reports whether work keeps its directories between runs.
func (h HostTasks) Persistent() bool { return h.Workspace == "persistent" }

// NoLimit is Slots for a host that sets no limit to how much runs at once.
const NoLimit = math.MaxInt32

// ByCompute reports whether the host takes work by what it needs and not by counting it.
func (h HostTasks) ByCompute() bool { return h.Enabled && h.Admit == "compute" }

// Overcommit is how much CPU work may be expected to use, as a multiple of the machine's.
func (h HostTasks) Overcommit() float64 {
	if h.CPUOvercommit > 0 {
		return h.CPUOvercommit
	}
	return 1.5
}

// MemoryReserve is the memory, in bytes, kept free on a machine with total of it.
func (h HostTasks) MemoryReserve(total uint64) uint64 {
	if h.MemoryReserveMB > 0 {
		return uint64(h.MemoryReserveMB) << 20
	}
	return max(8<<30, total/10)
}

// Slots is how much work the host runs directly at once: zero unless enabled, and NoLimit where
// only what it needs limits it.
func (h HostTasks) Slots() int {
	if !h.Enabled {
		return 0
	}
	if h.ByCompute() && h.Max == 0 {
		return NoLimit
	}
	return max(1, h.Max)
}

func boolOr(p *bool, d bool) bool {
	if p == nil {
		return d
	}
	return *p
}

func (p Policy) StayAwakeEnabled() bool    { return boolOr(p.StayAwake, true) }
func (p Policy) NetworkIsolation() bool    { return boolOr(p.IsolateNetwork, true) }
func (p Policy) SharedRunnerEnabled() bool { return boolOr(p.SharedRunner, true) }
func (p Policy) MetalToolchainEnabled() bool {
	return p.Xcode != "" && boolOr(p.XcodeMetalToolchain, true)
}

// VMsByCompute reports whether the host takes VMs by what they need and not by counting them.
func (p Policy) VMsByCompute() bool { return p.VMAdmit == "compute" }

// VMsKept is how many VMs work on the host itself always leaves room for.
func (p Policy) VMsKept() int {
	if !p.VMsByCompute() {
		return 0
	}
	if p.KeepRoomForVMs == nil {
		return 1
	}
	return *p.KeepRoomForVMs
}

// WarmVMsMax is the most warm VMs the owner allows: never more than max_vms.
func (p Policy) WarmVMsMax() int {
	if p.WarmVMs == nil {
		return p.MaxVMs
	}
	return max(0, min(*p.WarmVMs, p.MaxVMs))
}
func (p Policy) ImageRefresh() time.Duration { return time.Duration(p.ImageRefreshHours) * time.Hour }

// DefaultPolicy is used when policy.json does not exist.
func DefaultPolicy() Policy {
	return Policy{MaxVMs: 2, ImageRefreshHours: 24}
}

// PolicyPath is policy.json in dir, unless MCC_POLICY_FILE names another file (the nix-darwin
// module points it at a file generated from the host configuration).
func PolicyPath(dir string) string {
	if p := os.Getenv("MCC_POLICY_FILE"); p != "" {
		return p
	}
	return filepath.Join(dir, "policy.json")
}

func LoadPolicy(dir string) (Policy, error) {
	p := DefaultPolicy()
	b, err := os.ReadFile(PolicyPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("policy.json: %w", err)
	}
	if p.VMsByCompute() {
		var said struct {
			MaxVMs *int `json:"max_vms"`
		}
		if err := json.Unmarshal(b, &said); err == nil && said.MaxVMs == nil {
			p.MaxVMs = NoLimit
		}
	}
	return p, p.Validate()
}

func (p Policy) Validate() error {
	if p.Tailnet != nil {
		if err := p.Tailnet.validate(); err != nil {
			return fmt.Errorf("policy: tailnet: %w", err)
		}
	}
	if p.WarmVMs != nil && *p.WarmVMs < 0 {
		return fmt.Errorf("policy: warm_vms must not be negative")
	}
	if p.MaxVMs < 0 {
		return fmt.Errorf("policy: max_vms must not be negative")
	}
	if p.VMAdmit != "" && p.VMAdmit != "slots" && p.VMAdmit != "compute" {
		return fmt.Errorf("policy: vm_admit must be slots or compute")
	}
	if n := p.KeepRoomForVMs; n != nil && (*n < 0 || !p.VMsByCompute()) {
		return fmt.Errorf("policy: keep_room_for_vms must not be negative, and means nothing without \"vm_admit\": \"compute\"")
	}
	if p.LogLevel != "" && p.LogLevel != "info" && p.LogLevel != "debug" {
		return fmt.Errorf("policy: log_level must be info or debug")
	}
	if p.UpgradeWaitMinutes != nil && *p.UpgradeWaitMinutes < 0 {
		return fmt.Errorf("policy: upgrade_wait_minutes must not be negative")
	}
	if p.ActiveHours != "" {
		if _, _, err := parseHours(p.ActiveHours); err != nil {
			return fmt.Errorf("policy: active_hours: %w", err)
		}
	}
	for _, g := range p.AllowedImages {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("policy: allowed_images %q: %w", g, err)
		}
	}
	for _, g := range p.ExcludedImages {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("policy: excluded_images %q: %w", g, err)
		}
	}
	for _, a := range p.AllowedGitHubURLs {
		if err := validGitHubPattern(a); err != nil {
			return fmt.Errorf("policy: allowed_github_urls %q: %w", a, err)
		}
	}
	if p.DiskGB < 0 || p.CacheMaxGB < 0 {
		return fmt.Errorf("policy: disk_gb and cache_max_gb must not be negative")
	}
	if _, err := ParseDiskSpace(p.MinFreeDisk); p.MinFreeDisk != "" && err != nil {
		return fmt.Errorf("policy: min_free_disk: %w", err)
	}
	if _, err := ParseDiskSpace(p.ResumeFreeDisk); p.ResumeFreeDisk != "" && err != nil {
		return fmt.Errorf("policy: resume_free_disk: %w", err)
	}
	if p.Xcode != "" && (!filepath.IsAbs(p.Xcode) || !strings.HasSuffix(strings.TrimSuffix(p.Xcode, "/"), ".app")) {
		return fmt.Errorf("policy: xcode must be the full path of an Xcode.app")
	}
	for _, ref := range p.PreloadImages {
		if !containerImage.MatchString(ref) {
			return fmt.Errorf("policy: preload_images %q is not a container image reference", ref)
		}
	}
	if p.CacheDir != "" && !filepath.IsAbs(p.CacheDir) {
		return fmt.Errorf("policy: cache_dir must be a full path")
	}
	if p.CacheScope != "" && p.CacheScope != "runner" && p.CacheScope != "host" {
		return fmt.Errorf("policy: cache_scope must be runner or host")
	}
	if err := p.HostTasks.validate(p); err != nil {
		return err
	}
	if err := p.TaskOutput.validate(); err != nil {
		return err
	}
	if err := p.Retention.validate(); err != nil {
		return err
	}
	for _, k := range p.Workloads() {
		if k != "github-runner" && k != "script" {
			return fmt.Errorf("policy: allowed_workloads %q is not github-runner or script", k)
		}
	}
	if p.ScriptTimeoutSeconds < 0 {
		return fmt.Errorf("policy: script_timeout_seconds must not be negative")
	}
	return p.validateTasks()
}

// userName is the shape of an account name: it starts with a letter or underscore, so it can
// never be read as an option to sudo.
var userName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,31}$`)

func (h HostTasks) validate(p Policy) error {
	if !h.Enabled {
		return nil
	}
	if h.Max < 0 {
		return fmt.Errorf("policy: host_tasks.max must not be negative")
	}
	if h.Admit != "" && h.Admit != "slots" && h.Admit != "compute" {
		return fmt.Errorf("policy: host_tasks.admit must be slots or compute")
	}
	if h.CPUOvercommit < 0 || h.CPUOvercommit > 16 || h.MemoryReserveMB < 0 {
		return fmt.Errorf("policy: host_tasks.cpu_overcommit must be from 0 to 16, and memory_reserve_mb must not be negative")
	}
	if h.Admit != "compute" && !p.VMsByCompute() && (h.CPUOvercommit != 0 || h.MemoryReserveMB != 0) {
		return fmt.Errorf("policy: host_tasks.cpu_overcommit and memory_reserve_mb mean nothing without \"admit\": \"compute\" or \"vm_admit\": \"compute\"")
	}
	if h.Dir != "" && !filepath.IsAbs(h.Dir) {
		return fmt.Errorf("policy: host_tasks.dir must be a full path")
	}
	if h.Workspace != "" && h.Workspace != "fresh" && h.Workspace != "persistent" {
		return fmt.Errorf("policy: host_tasks.workspace must be fresh or persistent")
	}
	switch {
	case h.User != "" && h.AllowSameUser:
		return fmt.Errorf("policy: host_tasks has both user and allow_same_user; choose one")
	case h.User == "" && !h.AllowSameUser:
		return fmt.Errorf("policy: host_tasks needs user, the account work runs as, or allow_same_user to run it as the agent's own account, which can read the agent's key and change this policy")
	case h.User != "" && !userName.MatchString(h.User):
		return fmt.Errorf("policy: host_tasks.user %q is not an account name", h.User)
	case h.User != "" && h.Dir == "":
		return fmt.Errorf("policy: host_tasks.dir is needed with host_tasks.user: a directory that user can write to")
	}
	if h.GitHubRunner && !p.WorkloadAllowed("github-runner") {
		return fmt.Errorf("policy: host_tasks.github_runner lets GitHub Actions jobs run on the host itself, but allowed_workloads does not list github-runner")
	}
	if h.GitHubRunner && len(p.AllowedGitHubURLs) == 0 {
		return fmt.Errorf("policy: host_tasks.github_runner needs allowed_github_urls, to say whose workflows may run on this host")
	}
	return nil
}

// containerImage is the shape of a container image reference: registry, path, tag or digest.
// It starts with a letter or digit, so a reference can never be read as an option.
var containerImage = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)

// ownImagePrefix starts the name of every VM the agent makes: job VMs and the bases they are
// cloned from. The executors use the same prefix.
const ownImagePrefix = "mcc-"

// LocalImage reports whether an image source names something on this host, not an image in a
// registry: a VM by its name, or a directory by its path. A registry reference starts with
// the registry's host and a slash.
func LocalImage(source string) bool {
	return strings.Index(source, "/") <= 0 || strings.HasPrefix(source, ".")
}

// ImageAllowed reports whether policy permits an image source: no excluded pattern matches
// it, and an allowed one does, or there are none. A source on this host is the owner's own,
// and the control plane may name it only when a pattern says so. What the agent made itself,
// or a job could have written, is never an image.
func (p Policy) ImageAllowed(source string) bool {
	if matchesImage(p.ExcludedImages, source) {
		return false
	}
	if !LocalImage(source) {
		return len(p.AllowedImages) == 0 || matchesImage(p.AllowedImages, source)
	}
	if strings.HasPrefix(strings.ToLower(source), ownImagePrefix) {
		return false
	}
	if filepath.IsAbs(source) {
		// A pattern is matched against the text, so the text must be the path it reads as.
		if filepath.Clean(source) != source || within(p.CacheDir, source) {
			return false
		}
	}
	return matchesImage(p.AllowedImages, source)
}

// within reports whether a path is a directory or inside it, also once links are followed.
func within(dir, path string) bool {
	if dir == "" {
		return false
	}
	inside := func(dir, path string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if inside(filepath.Clean(dir), path) {
		return true
	}
	realDir, err1 := filepath.EvalSymlinks(dir)
	realPath, err2 := filepath.EvalSymlinks(path)
	return err1 == nil && err2 == nil && inside(realDir, realPath)
}

// matchesImage reports whether any of the patterns matches an image source. A trailing *
// matches the rest of the source, slashes included, which path.Match's * does not.
func matchesImage(globs []string, source string) bool {
	for _, g := range globs {
		if strings.HasSuffix(g, "*") && strings.HasPrefix(source, strings.TrimSuffix(g, "*")) {
			return true
		}
		if ok, _ := path.Match(g, source); ok {
			return true
		}
	}
	return false
}

// GitHubURLAllowed reports whether a runner may register with this GitHub URL.
func (p Policy) GitHubURLAllowed(u string) bool {
	if len(p.AllowedGitHubURLs) == 0 {
		return true
	}
	u = strings.TrimSuffix(strings.ToLower(u), "/")
	for _, a := range p.AllowedGitHubURLs {
		a = strings.TrimSuffix(strings.ToLower(a), "/")
		account, all := strings.CutSuffix(a, "/*")
		if !all {
			if a == u {
				return true
			}
			continue
		}
		// Everything of one account: the account itself, where an organization's runners
		// register, and each repository directly under it.
		if repo, ok := strings.CutPrefix(u, account+"/"); u == account || (ok && repo != "" && !strings.Contains(repo, "/")) {
			return true
		}
	}
	return false
}

// validGitHubPattern refuses a * anywhere but as the whole repository name after an account,
// so that an entry always names whose workflows it lets in.
func validGitHubPattern(a string) error {
	if !strings.Contains(a, "*") {
		return nil
	}
	account, all := strings.CutSuffix(strings.TrimSuffix(a, "/"), "/*")
	rest := account
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	// What is left must be host/account.
	parts := strings.Split(rest, "/")
	if !all || strings.Contains(account, "*") || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("a * may only stand for every repository of one account, as in https://github.com/you/*")
	}
	return nil
}

// Active reports whether t falls within the active hours.
func (p Policy) Active(t time.Time) bool {
	if p.ActiveHours == "" {
		return true
	}
	from, to, err := parseHours(p.ActiveHours)
	if err != nil {
		return false
	}
	m := t.Hour()*60 + t.Minute()
	if from <= to {
		return m >= from && m < to
	}
	return m >= from || m < to // spans midnight
}

func parseHours(s string) (int, int, error) {
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected HH:MM-HH:MM")
	}
	a, err := parseClock(parts[0])
	if err != nil {
		return 0, 0, err
	}
	b, err := parseClock(parts[1])
	return a, b, err
}

func parseClock(s string) (int, error) {
	hm := strings.Split(strings.TrimSpace(s), ":")
	if len(hm) != 2 {
		return 0, fmt.Errorf("bad time %q", s)
	}
	h, err1 := strconv.Atoi(hm[0])
	m, err2 := strconv.Atoi(hm[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("bad time %q", s)
	}
	return h*60 + m, nil
}
