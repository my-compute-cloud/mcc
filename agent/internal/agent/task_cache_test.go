package agent

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/cache"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
)

// rustIn runs the entry commands' Rust set-up as a guest or the host would, in a home of its
// own, and returns what the work would then find in its environment.
func rustIn(t *testing.T, home string, env []string, how string) map[string]string {
	t.Helper()
	script := "set -euo pipefail\n" + rustCache + "mcc_rust_cache " + how + "\n" +
		`for v in MCC_CARGO_HOME MCC_CARGO_TARGET_DIR SCCACHE_DIR CARGO_HOME CARGO_TARGET_DIR RUSTC_WRAPPER; do echo "$v=${!v:-}"; done` + "\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the Rust set-up failed: %v\n%s", err, out)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	return got
}

func TestRustKeepsItsDownloadsAndBuildsInTheCacheAndMovesNoBuildsOutput(t *testing.T) {
	home, cacheDir := t.TempDir(), t.TempDir()
	got := rustIn(t, home, []string{"MCC_CACHE_DIR=" + cacheDir}, "link")

	if got["MCC_CARGO_HOME"] != filepath.Join(cacheDir, "cargo") || got["SCCACHE_DIR"] != filepath.Join(cacheDir, "sccache") {
		t.Errorf("the work was told %v", got)
	}
	// Per system and architecture: a Linux guest's builds are not a Mac's.
	if dir, platform := filepath.Split(got["MCC_CARGO_TARGET_DIR"]); dir != filepath.Join(cacheDir, "cargo-target")+"/" || !strings.Contains(platform, "-") || platform != strings.ToLower(platform) {
		t.Errorf("MCC_CARGO_TARGET_DIR is %q", got["MCC_CARGO_TARGET_DIR"])
	}
	// Named, never set: a build's output stays where its own scripts look for it, cargo's home
	// keeps its programs and settings, and nothing is compiled through a wrapper unasked.
	for _, v := range []string{"CARGO_TARGET_DIR", "CARGO_HOME", "RUSTC_WRAPPER"} {
		if got[v] != "" {
			t.Errorf("%s was set to %q", v, got[v])
		}
	}
	for _, d := range []string{"registry", "git"} {
		if to, err := os.Readlink(filepath.Join(home, ".cargo", d)); err != nil || to != filepath.Join(cacheDir, "cargo", d) {
			t.Errorf("~/.cargo/%s: link to %q, %v", d, to, err)
		}
		// Cargo makes what it needs below a link, and cannot make the link's own target.
		if st, err := os.Stat(filepath.Join(cacheDir, "cargo", d)); err != nil || !st.IsDir() {
			t.Errorf("cargo/%s is not in the cache: %v", d, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".cargo")); len(entries) != 2 {
		t.Errorf("cargo's home was given more than its downloads: %v", entries)
	}
}

func TestRustLeavesAloneWhatIsAlreadyThere(t *testing.T) {
	cacheDir := t.TempDir()

	// On the host the account's own cargo home is not touched at all.
	home := t.TempDir()
	rustIn(t, home, []string{"MCC_CACHE_DIR=" + cacheDir}, "")
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("the account's home was changed on the host: %v", entries)
	}

	// An image with crates of its own keeps them, and a build that chose where sccache keeps
	// things, or where cargo's home is, keeps its choice.
	home, elsewhere := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "registry", "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := rustIn(t, home, []string{"MCC_CACHE_DIR=" + cacheDir, "CARGO_HOME=" + elsewhere, "SCCACHE_DIR=/chosen"}, "link")
	if got["SCCACHE_DIR"] != "/chosen" || got["CARGO_HOME"] != elsewhere {
		t.Errorf("a choice was overridden: %v", got)
	}
	if st, err := os.Lstat(filepath.Join(elsewhere, "registry")); err != nil || !st.IsDir() {
		t.Errorf("the image's own registry was replaced: %v", err)
	}
	if to, _ := os.Readlink(filepath.Join(elsewhere, "git")); to != filepath.Join(cacheDir, "cargo", "git") {
		t.Errorf("git downloads link to %q", to)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("the home was used although CARGO_HOME names another place: %v", entries)
	}

	// Work without a cache, or with one it cannot write, is told nothing and does not fail.
	home = t.TempDir()
	for _, env := range [][]string{nil, {"MCC_CACHE_DIR=/dev/null/none"}} {
		if got := rustIn(t, home, env, "link"); got["MCC_CARGO_HOME"] != "" || got["SCCACHE_DIR"] != "" {
			t.Errorf("with %v the work was told %v", env, got)
		}
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("a home was changed for work without a cache: %v", entries)
	}
}

func TestEveryRunnersEntryCommandSetsRustUp(t *testing.T) {
	for name, script := range map[string]string{"macOS guest": githubRunnerScript, "Linux guest": githubRunnerScriptLinux, "host": hostRunnerScript} {
		setup, run := strings.Index(script, "\nmcc_rust_cache"), strings.Index(script, "./run.sh")
		if setup < 0 || setup > run {
			t.Errorf("%s: the runner starts before Rust is set up", name)
		}
		// Only a guest's home is the job's to change.
		if linked := strings.Contains(script, "\nmcc_rust_cache link"); linked == (name == "host") {
			t.Errorf("%s: links cargo's home: %v", name, linked)
		}
		// The image's own say comes first, so that it can say where cargo's home is.
		if env := strings.Index(script, "/etc/mcc/job-env"); env > setup {
			t.Errorf("%s: Rust is set up before the image's job-env is read", name)
		}
	}
}

// cachedTask is a policy with one task, "agent", that works on the repository a request names
// and records what it found, and a cache manager for the host.
func cachedTask(t *testing.T, record string, tc *config.TaskCache) (config.Policy, *cache.Manager) {
	t.Helper()
	p := taskPolicy(t, filepath.Join(t.TempDir(), "r"), "exit 0")
	p.CacheDir = t.TempDir()
	p.AllowedGitHubURLs = []string{"https://github.com/acme/*"}
	p.HostTasks.GitHubRunner = true
	p.Tasks["agent"] = config.Task{
		Command: []string{hook(t, "task", `echo "cache=${MCC_CACHE_DIR:-none} home=${MCC_CARGO_HOME:-} target=${MCC_CARGO_TARGET_DIR:-} sccache=${SCCACHE_DIR:-} moved=${CARGO_TARGET_DIR:-}${CARGO_HOME:-}" >> "`+record+`"
[ -z "${MCC_CACHE_DIR:-}" ] || echo "built by $MCC_PARAM_REPO" >> "$MCC_CACHE_DIR/built"`)},
		// The owner's pattern lets through a name that is no repository's.
		Params: map[string]string{"REPO": `acme/[A-Za-z0-9_.-]{1,100}`},
		Cache:  tc,
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p, cache.New(p.CacheDir, p.CacheScope, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestATaskOnTheHostSharesTheCacheOfTheRepositoryItsRequestNames(t *testing.T) {
	record, ran := filepath.Join(t.TempDir(), "record"), filepath.Join(t.TempDir(), "runner")
	p, jobs := cachedTask(t, record, &config.TaskCache{RepositoryParam: "REPO"})
	cp, _, _ := startHostAgent(t, p, oneRunner(stubRunner(t, ran)), func(o *Options) { o.Cache = jobs })
	<-cp.hellos

	run := func(id string, params map[string]string) {
		cp.send(taskStart(id, "agent", params, 0))
		cp.next(status(id, "finished"))
	}
	run("t1", map[string]string{"REPO": "acme/app"})
	run("t2", map[string]string{"REPO": "acme/other"})
	// Names that are no repository's, though the pattern allows them, and no name at all:
	// each runs, without a cache.
	run("t3", map[string]string{"REPO": "acme/.."})
	run("t4", map[string]string{"REPO": "acme/."})
	run("t5", nil)
	// A job of the repository, on the host too.
	cp.send(hostStart("j1", jitFor("https://github.com/Acme/App")))
	cp.next(status("j1", "finished"))

	app := filepath.Join(p.CacheDir, "data", "github.com+acme+app")
	got := lines(t, record)
	if len(got) != 5 {
		t.Fatalf("the task recorded:\n%s", strings.Join(got, "\n"))
	}
	want := "cache=" + app + " home=" + app + "/cargo target=" + app + "/cargo-target/"
	if !strings.HasPrefix(got[0], want) || !strings.Contains(got[0], " sccache="+app+"/sccache moved=") || !strings.HasSuffix(got[0], "moved=") {
		t.Errorf("the task for acme/app saw:\n%s", got[0])
	}
	if !strings.HasPrefix(got[1], "cache="+filepath.Join(p.CacheDir, "data", "github.com+acme+other")+" ") {
		t.Errorf("the task for acme/other saw:\n%s", got[1])
	}
	for _, line := range got[2:] {
		if line != "cache=none home= target= sccache= moved=" {
			t.Errorf("a run that names no repository saw:\n%s", line)
		}
	}
	if b, _ := os.ReadFile(ran); !strings.Contains(string(b), "cache="+app+"\n") {
		t.Errorf("the repository's job was not given the task's cache:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "built")); string(b) != "built by acme/app\n" {
		t.Errorf("the cache holds %q", b)
	}
	// Nothing was made outside the caches, whatever a request named.
	entries, _ := os.ReadDir(filepath.Join(p.CacheDir, "data"))
	if len(entries) != 2 {
		t.Errorf("caches: %v", entries)
	}
	if entries, _ := os.ReadDir(p.CacheDir); len(entries) != 2 {
		t.Errorf("beside the caches and their index: %v", entries)
	}
}

func TestATaskGetsNoCacheUnlessItsOwnerGivesItOneAndItsOwnUnlessToldWhose(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	p, jobs := cachedTask(t, record, nil)
	own := p.Tasks["agent"]
	own.Cache = &config.TaskCache{}
	p.Tasks["own"] = own
	fixed := p.Tasks["agent"]
	fixed.Cache = &config.TaskCache{Repository: "acme/app"}
	p.Tasks["fixed"] = fixed
	// A hook's choice of where sccache keeps things stands.
	fixed.Prepare = []string{hook(t, "prepare", `echo SCCACHE_DIR=/chosen`)}
	p.Tasks["chooses"] = fixed
	cp, _, _ := startHostAgent(t, p, oneRunner(""), func(o *Options) { o.Cache = jobs })
	<-cp.hellos

	for _, task := range []string{"agent", "own", "fixed", "chooses"} {
		cp.send(taskStart("t-"+task, task, map[string]string{"REPO": "acme/other"}, 0))
		cp.next(status("t-"+task, "finished"))
	}
	got := lines(t, record)
	data := filepath.Join(p.CacheDir, "data")
	if len(got) != 4 || got[0] != "cache=none home= target= sccache= moved=" {
		t.Fatalf("the tasks recorded:\n%s", strings.Join(got, "\n"))
	}
	if !strings.HasPrefix(got[1], "cache="+filepath.Join(data, "task=own")+" ") {
		t.Errorf("a task with a cache of its own saw:\n%s", got[1])
	}
	// The policy's repository, not the request's.
	if !strings.HasPrefix(got[2], "cache="+filepath.Join(data, "github.com+acme+app")+" ") {
		t.Errorf("a task given a repository's cache saw:\n%s", got[2])
	}
	if !strings.Contains(got[3], " sccache=/chosen ") {
		t.Errorf("a task whose hook chose saw:\n%s", got[3])
	}
}

func TestATaskInAVMIsGivenItsCacheAsAShare(t *testing.T) {
	p, jobs := cachedTask(t, filepath.Join(t.TempDir(), "record"), &config.TaskCache{RepositoryParam: "REPO"})
	f := fake.New()
	var shared executor.SharedDir
	f.During = func(h executor.Handle, _ string) {
		if h.AssignmentID != "v1" {
			return
		}
		_, _, opts := f.Given(h.AssignmentID)
		shared = opts.SharedDirs[cacheShare]
		// Held while the task runs: not to be deleted however full the caches are.
		jobs.MaxBytes = 1
		_ = os.WriteFile(filepath.Join(shared.Path, "built"), []byte("in the guest"), 0o644)
		jobs.Prune()
		if _, err := os.Stat(shared.Path); err != nil {
			t.Errorf("the cache was deleted while its task ran: %v", err)
		}
		// The agent prunes once more when the run has ended, and nothing waits for that: with
		// the limit still set, it would write in the cache while the test's directory is deleted.
		jobs.MaxBytes = 0
	}
	cp, _, _ := startAgentOpts(t, p, f, func(o *Options) { o.Cache = jobs })
	<-cp.hellos
	cp.send(vmTaskStart("v1", "agent", "", map[string]string{"REPO": "acme/app"}))
	cp.next(status("v1", "finished"))

	if !shared.Writable || shared.Path != filepath.Join(p.CacheDir, "data", "github.com+acme+app") {
		t.Fatalf("the VM was given %+v", shared)
	}
	script := f.Script("v1")
	for _, want := range []string{`ln -sfn '/Volumes/My Shared Files/mcc-cache' "$HOME/.mcc-cache"`, `export MCC_CACHE_DIR="$HOME/.mcc-cache"`, "\nmcc_rust_cache link"} {
		if !strings.Contains(script, want) {
			t.Errorf("want %q in the task's entry command:\n%s", want, script)
		}
	}
	if !strings.HasSuffix(script, "exec "+shellQuote(p.Tasks["agent"].Command[0])+"\n") {
		t.Errorf("the entry command does not end in the owner's command:\n%s", script)
	}

	// A request that names no repository still runs, with no share.
	cp.send(vmTaskStart("v2", "agent", "", map[string]string{"REPO": "acme/.."}))
	cp.next(status("v2", "finished"))
	if _, _, opts := f.Given("v2"); len(opts.SharedDirs) != 0 || strings.Contains(f.Script("v2"), "MCC_CACHE_DIR") {
		t.Errorf("a run that names no repository was given %+v", opts.SharedDirs)
	}
}

// A Linux guest keeps what cargo unpacks on its own disk, with the downloads still in the
// cache: each file a guest has looked at on a share holds one of the host's vnodes, and a
// build's unpacked sources, tens of thousands of files, ran the host out of them.
func TestALinuxGuestUnpacksCratesOntoItsOwnDisk(t *testing.T) {
	shares, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	shares, _ = filepath.EvalSymlinks(shares) // macOS's temporary directory is behind a link
	cacheDir := filepath.Join(shares, "mcc-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The guest reaches the share through a link in its home, as the entry commands make it.
	link := filepath.Join(home, ".mcc-cache")
	if err := os.Symlink(cacheDir, link); err != nil {
		t.Fatal(err)
	}
	asked := filepath.Join(bin, "asked")
	fakes := map[string]string{
		"sudo":       "#!/bin/sh\necho \"$*\" >> " + asked + "\n",
		"mountpoint": "#!/bin/sh\nexit 1\n",
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(how string) []string {
		_ = os.Remove(asked)
		script := "set -euo pipefail\n" + rustCache + "mcc_rust_cache " + how + "\n"
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "MCC_CACHE_DIR=" + link}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the Rust set-up failed: %v\n%s", err, out)
		}
		b, _ := os.ReadFile(asked)
		var mounts []string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if strings.Contains(l, "mount") {
				mounts = append(mounts, l)
			}
		}
		return mounts
	}

	mounts := run("link " + shellQuote(shares))
	want := []string{
		"-n mount --bind " + filepath.Join(home, ".cache/mcc-cargo/registry/src") + " " + filepath.Join(link, "cargo/registry/src"),
		"-n mount --bind " + filepath.Join(home, ".cache/mcc-cargo/git/checkouts") + " " + filepath.Join(link, "cargo/git/checkouts"),
	}
	if strings.Join(mounts, "\n") != strings.Join(want, "\n") {
		t.Errorf("mounted\n%s\nwant\n%s", strings.Join(mounts, "\n"), strings.Join(want, "\n"))
	}
	// The downloads themselves are still the cache's.
	if to, _ := os.Readlink(filepath.Join(home, ".cargo", "registry")); to != filepath.Join(link, "cargo", "registry") {
		t.Errorf("~/.cargo/registry links to %q", to)
	}

	// A macOS guest, which names no shares, and a cache that is not on a share are left as
	// they were.
	if mounts := run("link"); len(mounts) != 0 {
		t.Errorf("a guest naming no shares mounted %v", mounts)
	}
	if mounts := run("link " + shellQuote(filepath.Join(shares, "elsewhere"))); len(mounts) != 0 {
		t.Errorf("a cache not on the shares had %v", mounts)
	}
}
