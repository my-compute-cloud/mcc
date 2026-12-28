package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func at(h, m int) time.Time { return time.Date(2026, 11, 16, h, m, 0, 0, time.Local) }

func TestActiveHours(t *testing.T) {
	p := Policy{ActiveHours: "22:00-07:00"}
	for _, c := range []struct {
		h, m int
		want bool
	}{{23, 0, true}, {3, 30, true}, {7, 0, false}, {12, 0, false}, {22, 0, true}} {
		if got := p.Active(at(c.h, c.m)); got != c.want {
			t.Errorf("%02d:%02d = %v, want %v", c.h, c.m, got, c.want)
		}
	}
	day := Policy{ActiveHours: "09:00-17:00"}
	if !day.Active(at(9, 0)) || day.Active(at(17, 0)) {
		t.Error("daytime window")
	}
	if !(Policy{}).Active(at(3, 0)) {
		t.Error("empty means always")
	}
	if err := (Policy{ActiveHours: "25:00-1"}).Validate(); err == nil {
		t.Error("expected validation error")
	}
}

func TestImageAllowed(t *testing.T) {
	p := Policy{AllowedImages: []string{"ghcr.io/cirruslabs/*", "ghcr.io/me/exact:1"}}
	for src, want := range map[string]bool{
		"ghcr.io/cirruslabs/macos-sequoia-xcode:latest": true,
		"ghcr.io/me/exact:1":                            true,
		"ghcr.io/me/exact:2":                            false,
		"docker.io/evil:latest":                         false,
	} {
		if p.ImageAllowed(src) != want {
			t.Errorf("%s: want %v", src, want)
		}
	}
	if !(Policy{}).ImageAllowed("ghcr.io/anyone/anything:latest") {
		t.Error("empty list allows")
	}
}

func TestAnImageOnTheHostNeedsAPatternThatNamesIt(t *testing.T) {
	for _, src := range []string{"my-own-vm", "/srv/images/ubuntu", "./images/ubuntu", "/ghcr.io/me/x", ""} {
		if !LocalImage(src) {
			t.Errorf("%q names something on the host", src)
		}
		if (Policy{}).ImageAllowed(src) {
			t.Errorf("%q: allowed with no pattern", src)
		}
		if (Policy{AllowedImages: []string{"ghcr.io/me/*"}}).ImageAllowed(src) {
			t.Errorf("%q: allowed by a pattern for a registry", src)
		}
	}
	if LocalImage("ghcr.io/me/ubuntu:latest") || LocalImage("localhost:5000/ubuntu") {
		t.Error("a registry reference was taken for something on the host")
	}
	p := Policy{AllowedImages: []string{"my-own-vm", "/srv/images/*"}, ExcludedImages: []string{"/srv/images/old"}}
	for src, want := range map[string]bool{
		"my-own-vm":                   true,
		"my-other-vm":                 false,
		"/srv/images/ubuntu":          true,
		"/srv/images/old":             false,
		"/srv/other/ubuntu":           false,
		"/srv/images/../../etc":       false,
		"/srv/images//ubuntu":         false,
		"ghcr.io/me/ubuntu:latest":    false,
		"/srv/images/ubuntu/../../..": false,
	} {
		if p.ImageAllowed(src) != want {
			t.Errorf("%s: want %v", src, want)
		}
	}
}

func TestWhatTheAgentMadeOrAJobWroteIsNeverAnImage(t *testing.T) {
	cache := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Mkdir(filepath.Join(cache, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A way into the cache from outside it.
	link := filepath.Join(elsewhere, "link")
	if err := os.Symlink(filepath.Join(cache, "repo"), link); err != nil {
		t.Fatal(err)
	}
	p := Policy{AllowedImages: []string{"*", "/*", "mcc-*"}, CacheDir: cache}
	for _, src := range []string{"mcc-a1", "mcc-base-0123456789ab", "MCC-a1", cache, filepath.Join(cache, "repo"), filepath.Join(cache, "not", "there"), link} {
		if p.ImageAllowed(src) {
			t.Errorf("%s: allowed", src)
		}
	}
	if !p.ImageAllowed("my-own-vm") || !p.ImageAllowed(elsewhere) {
		t.Error("the owner's own images were refused")
	}
}

func TestAnExcludedImageIsRefusedWhateverIsAllowed(t *testing.T) {
	p := Policy{
		AllowedImages:  []string{"ghcr.io/me/*"},
		ExcludedImages: []string{"ghcr.io/me/macos-runner:*", "ghcr.io/me/big"},
	}
	for src, want := range map[string]bool{
		"ghcr.io/me/ubuntu-runner:latest": true,
		"ghcr.io/me/macos-runner:tahoe":   false,
		"ghcr.io/me/big":                  false,
		"ghcr.io/other/ubuntu:latest":     false,
	} {
		if p.ImageAllowed(src) != want {
			t.Errorf("%s: want %v", src, want)
		}
	}
	// With nothing allowed by name, everything is, except what is excluded.
	only := Policy{ExcludedImages: []string{"ghcr.io/me/big"}}
	if !only.ImageAllowed("ghcr.io/other/ubuntu:latest") || only.ImageAllowed("ghcr.io/me/big") {
		t.Error("an exclusion alone refuses only what it matches")
	}
	bad := DefaultPolicy()
	bad.ExcludedImages = []string{"["}
	if bad.Validate() == nil {
		t.Error("a malformed pattern is refused")
	}
}

func TestGitHubURLAllowed(t *testing.T) {
	p := Policy{AllowedGitHubURLs: []string{"https://github.com/Acme/Builds/"}}
	if !p.GitHubURLAllowed("https://github.com/acme/builds") || p.GitHubURLAllowed("https://github.com/other/nix") {
		t.Error("url matching")
	}
	// An account's /* takes its repositories and the account itself, and nothing else.
	p = Policy{AllowedGitHubURLs: []string{"https://github.com/Me/*"}}
	for u, want := range map[string]bool{
		"https://github.com/me/game":       true,
		"https://github.com/ME/Nix/":       true,
		"https://github.com/me":            true,
		"https://github.com/me2/game":      false,
		"https://github.com/other/me":      false,
		"https://github.com/me/game/extra": false,
		"https://github.com/me/":           true,
	} {
		if got := p.GitHubURLAllowed(u); got != want {
			t.Errorf("%s allowed = %v, want %v", u, got, want)
		}
	}
	for pattern, valid := range map[string]bool{
		"https://github.com/me/*":    true,
		"https://github.com/me/*/":   true,
		"https://github.com/me/repo": true,
		"https://github.com/*":       false,
		"https://github.com/*/*":     false,
		"https://github.com/me/re*":  false,
		"https://github.com/m*/repo": false,
		"*":                          false,
	} {
		p := DefaultPolicy()
		p.AllowedGitHubURLs = []string{pattern}
		if err := p.Validate(); (err == nil) != valid {
			t.Errorf("%s valid = %v, want %v (%v)", pattern, err == nil, valid, err)
		}
	}
}

func TestLoadPolicyDefaultsAndFile(t *testing.T) {
	dir := t.TempDir()
	p, err := LoadPolicy(dir)
	if err != nil || p.MaxVMs != 2 || !p.NetworkIsolation() || !p.StayAwakeEnabled() || !p.SharedRunnerEnabled() {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "policy.json"), []byte(`{"max_vms":1,"isolate_network":false}`), 0o600)
	p, err = LoadPolicy(dir)
	if err != nil || p.MaxVMs != 1 || p.NetworkIsolation() || p.ImageRefreshHours != 24 {
		t.Fatalf("file: %+v %v", p, err)
	}
}

func TestMetalToolchainComesWithXcodeUnlessLeftOut(t *testing.T) {
	no := false
	for _, c := range []struct {
		p    Policy
		want bool
	}{
		{Policy{}, false},
		{Policy{Xcode: "/Applications/Xcode.app"}, true},
		{Policy{Xcode: "/Applications/Xcode.app", XcodeMetalToolchain: &no}, false},
	} {
		if got := c.p.MetalToolchainEnabled(); got != c.want {
			t.Errorf("%+v: %v", c.p, got)
		}
	}
}

func TestState(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadState(dir); err == nil {
		t.Fatal("expected not enrolled")
	}
	if err := SaveState(dir, State{ServerURL: "https://x", HostID: "h"}); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState(dir)
	if err != nil || s.HostID != "h" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestDiskXcodeAndCachePolicy(t *testing.T) {
	ok := Policy{DiskGB: 120, Xcode: "/Applications/Xcode.app", CacheDir: "/Users/me/mcc-cache", CacheScope: "host", CacheMaxGB: 50,
		PreloadImages: []string{"mysql:8.4", "ghcr.io/acme/app@sha256:0123abcd", "localhost:5000/x/y:1"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]Policy{
		"negative disk":           {DiskGB: -1},
		"relative Xcode":          {Xcode: "Xcode.app"},
		"Xcode not an app":        {Xcode: "/Applications/Xcode"},
		"relative cache":          {CacheDir: "cache"},
		"unknown cache scope":     {CacheScope: "repository"},
		"negative cache size":     {CacheMaxGB: -5},
		"image that is an option": {PreloadImages: []string{"--privileged"}},
		"image with a space":      {PreloadImages: []string{"mysql:8.4 redis:8"}},
		"empty image":             {PreloadImages: []string{""}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestATasksCacheNamesARepositoryAndNothingElse(t *testing.T) {
	for name, want := range map[string]string{
		"acme/app":                       "https://github.com/acme/app",
		"acme":                           "https://github.com/acme",
		"https://github.com/acme/app/":   "https://github.com/acme/app",
		"https://ghe.example.com/acme/x": "https://ghe.example.com/acme/x",
	} {
		if got, err := RepositoryURL(name); err != nil || got != want {
			t.Errorf("RepositoryURL(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"", "acme/..", "acme/.", "..", "../etc", "/etc", "acme/app/x", "acme//app", "acme/ app", "http://github.com/acme", "https://github.com", "https://github.com/../etc", "https://../acme"} {
		if got, err := RepositoryURL(name); err == nil {
			t.Errorf("RepositoryURL(%q) = %q; want an error", name, got)
		}
	}

	byParam := TaskCache{RepositoryParam: "REPO"}
	if got, err := byParam.GitHubURL(map[string]string{"REPO": "acme/app"}); err != nil || got != "https://github.com/acme/app" {
		t.Errorf("by parameter: %q, %v", got, err)
	}
	for _, params := range []map[string]string{nil, {"REPO": "acme/.."}, {"OTHER": "acme/app"}} {
		if got, err := byParam.GitHubURL(params); err == nil {
			t.Errorf("GitHubURL(%v) = %q; want an error", params, got)
		}
	}

	task := func(c *TaskCache) Policy {
		return Policy{CacheDir: "/Users/me/mcc-cache", Tasks: map[string]Task{"agent": {
			Command: []string{"/usr/local/bin/run-agent"}, Params: map[string]string{"REPO": "acme/.+"}, Cache: c,
		}}}
	}
	for name, c := range map[string]*TaskCache{"none": nil, "its own": {}, "a repository": {Repository: "acme/app"}, "a parameter": {RepositoryParam: "REPO"}} {
		if err := task(c).Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]*TaskCache{
		"both":                     {Repository: "acme/app", RepositoryParam: "REPO"},
		"a way out":                {Repository: "acme/.."},
		"a parameter it lacks":     {RepositoryParam: "REPOSITORY"},
		"a parameter by its value": {RepositoryParam: "acme/app"},
	} {
		if err := task(c).Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// Without cache_dir there is nowhere to keep one.
	p := task(&TaskCache{})
	p.CacheDir = ""
	if err := p.Validate(); err == nil {
		t.Error("a task's cache was accepted on a host that keeps no caches")
	}
	// A policy written before tasks had caches reads as it did.
	var old Policy
	if err := json.Unmarshal([]byte(`{"tasks":{"agent":{"command":["/bin/true"]}}}`), &old); err != nil || old.Tasks["agent"].Cache != nil || old.Validate() != nil {
		t.Errorf("an older policy: %+v, %v", old.Tasks, err)
	}
}

// A policy that leaves allowed_workloads out takes GitHub runners only, as it always did. One
// that says an empty list takes nothing but the tasks it declares: the one way to keep GitHub
// Actions jobs off a host.
func TestAnEmptyListOfWorkloadsIsTasksOnlyAndAMissingOneIsTheDefault(t *testing.T) {
	cases := []struct {
		name, body     string
		github, script bool
		tasksOnly      bool
		reported       []string
	}{
		{"missing", `{}`, true, false, false, []string{"github-runner"}},
		{"null", `{"allowed_workloads": null}`, true, false, false, []string{"github-runner"}},
		{"empty", `{"allowed_workloads": []}`, false, false, true, []string{}},
		{"scripts only", `{"allowed_workloads": ["script"]}`, false, true, false, []string{"script"}},
		{"both", `{"allowed_workloads": ["github-runner", "script"]}`, true, true, false, []string{"github-runner", "script"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, "policy.json"), []byte(c.body), 0o600)
			p, err := LoadPolicy(dir)
			if err != nil {
				t.Fatal(err)
			}
			if p.WorkloadAllowed("github-runner") != c.github || p.WorkloadAllowed("script") != c.script || p.TasksOnly() != c.tasksOnly {
				t.Fatalf("github %v, script %v, tasks only %v", p.WorkloadAllowed("github-runner"), p.WorkloadAllowed("script"), p.TasksOnly())
			}
			got := p.Workloads()
			if got == nil || !slices.Equal(got, c.reported) {
				t.Fatalf("workloads %#v, want %#v", got, c.reported)
			}
		})
	}
}

// GitHub Actions jobs on the host itself are GitHub Actions jobs: a policy cannot refuse them
// and let them run on the host in the same breath.
func TestAHostThatRefusesGitHubJobsCannotRunThemOnItself(t *testing.T) {
	p := DefaultPolicy()
	p.AllowedGitHubURLs = []string{"https://github.com/me"}
	p.HostTasks = HostTasks{Enabled: true, AllowSameUser: true, GitHubRunner: true}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.AllowedWorkloads = &[]string{}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "allowed_workloads") {
		t.Fatalf("refusing GitHub jobs while running them on the host: %v", err)
	}
}

func TestHostWorkByCompute(t *testing.T) {
	p := DefaultPolicy()
	p.HostTasks = HostTasks{Enabled: true, AllowSameUser: true}
	if p.HostTasks.ByCompute() || p.HostTasks.Slots() != 1 {
		t.Errorf("without a word on it: %d slots, by compute %v", p.HostTasks.Slots(), p.HostTasks.ByCompute())
	}
	p.HostTasks.Admit = "compute"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if h := p.HostTasks; !h.ByCompute() || h.Slots() != NoLimit || h.Overcommit() != 1.5 || h.MemoryReserve(64<<30) != 8<<30 || h.MemoryReserve(100<<30) != 10<<30 {
		t.Errorf("defaults: %+v", h)
	}
	// Another cloud has no limit of its own unless its owner gave it one.
	c := CloudPolicy{HostTasks: CloudHostTasks{Enabled: true}}
	if q, err := p.ForCloud(c); err != nil || q.HostTasks.Slots() != NoLimit || !q.HostTasks.ByCompute() {
		t.Errorf("a cloud: %+v, %v", q.HostTasks, err)
	}
	c.HostTasks.Max = 2
	if q, _ := p.ForCloud(c); q.HostTasks.Slots() != 2 {
		t.Errorf("a cloud with a limit: %d", q.HostTasks.Slots())
	}
	if n := (Task{}).Needed(); n != DefaultNeeds {
		t.Errorf("needs %+v", n)
	}
	for name, change := range map[string]func(*Policy){
		"another word":        func(p *Policy) { p.HostTasks.Admit = "all" },
		"options without it":  func(p *Policy) { p.HostTasks.Admit = ""; p.HostTasks.MemoryReserveMB = 1 },
		"too much overcommit": func(p *Policy) { p.HostTasks.CPUOvercommit = 17 },
		"a negative reserve":  func(p *Policy) { p.HostTasks.MemoryReserveMB = -1 },
		"needs without memory": func(p *Policy) {
			p.Tasks = map[string]Task{"a": {Command: []string{"/bin/true"}, Needs: &Needs{CPUCores: 1}}}
		},
	} {
		q := p
		change(&q)
		if q.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
