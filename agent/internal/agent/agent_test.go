package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/my-compute-cloud/mcc/agent/internal/cache"
	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/identity"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

var image = protocol.ImageSpec{Name: "sequoia", Source: "ghcr.io/cirruslabs/macos-sequoia-base:latest", Platform: "darwin"}

// controlPlane is a scripted control plane: it authenticates the agent and records messages.
type controlPlane struct {
	t      *testing.T
	pub    ed25519.PublicKey
	srv    *httptest.Server
	mu     sync.Mutex
	conn   *websocket.Conn
	msgs   chan map[string]any
	hellos chan protocol.Hello
	// beats has the latest heartbeats, which msgs leaves out; the oldest are dropped.
	beats chan map[string]any
	// away, while set, turns the agent away before it can connect, as an unreachable control
	// plane would.
	away atomic.Bool
	// beforeWelcome, if set, is called with each hello before it is answered.
	beforeWelcome atomic.Pointer[func(protocol.Hello)]
}

func newControlPlane(t *testing.T, id *identity.Identity) *controlPlane {
	pubB, _ := base64.StdEncoding.DecodeString(id.PublicKey())
	cp := &controlPlane{t: t, pub: pubB, msgs: make(chan map[string]any, 100), hellos: make(chan protocol.Hello, 10), beats: make(chan map[string]any, 10)}
	cp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cp.away.Load() {
			http.Error(w, "away", http.StatusServiceUnavailable)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := r.Context()
		nonce := "nonce-" + newID()
		cp.write(c, map[string]any{"type": "challenge", "nonce": nonce, "versions": []int{1}})
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var h protocol.Hello
		_ = json.Unmarshal(b, &h)
		sig, _ := base64.StdEncoding.DecodeString(h.Signature)
		if !ed25519.Verify(cp.pub, []byte("mcc-hello\n"+nonce+"\n"+h.HostID), sig) {
			cp.write(c, map[string]any{"type": "reject", "reason": "authentication failed", "upgrade_required": false})
			c.Close(4003, "auth")
			return
		}
		if f := cp.beforeWelcome.Load(); f != nil {
			(*f)(h)
		}
		cp.write(c, map[string]any{
			"type": "welcome", "version": 1, "tenant_id": "t1", "heartbeat_interval_seconds": 1,
			"pools":  []protocol.PoolConfig{{Name: "mac", Label: "mcc-macos", Image: image.Name}},
			"images": []protocol.ImageSpec{image},
		})
		cp.mu.Lock()
		cp.conn = c
		cp.mu.Unlock()
		cp.hellos <- h
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if m["type"] != "heartbeat" {
				cp.msgs <- m
				continue
			}
			select {
			case cp.beats <- m:
			default:
				<-cp.beats
				cp.beats <- m
			}
		}
	}))
	t.Cleanup(cp.srv.Close)
	return cp
}

func (cp *controlPlane) write(c *websocket.Conn, m map[string]any) {
	m["v"], m["id"] = 1, newID()
	b, _ := json.Marshal(m)
	_ = c.Write(context.Background(), websocket.MessageText, b)
}

func (cp *controlPlane) send(m map[string]any) {
	cp.mu.Lock()
	c := cp.conn
	cp.mu.Unlock()
	cp.write(c, m)
}

func (cp *controlPlane) dropConnection() {
	cp.mu.Lock()
	c := cp.conn
	cp.conn = nil
	cp.mu.Unlock()
	c.CloseNow()
}

// next returns the next message matching pred, discarding others.
func (cp *controlPlane) next(pred func(map[string]any) bool) map[string]any {
	cp.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-cp.msgs:
			if pred(m) {
				return m
			}
		case <-timeout:
			cp.t.Fatal("timed out waiting for message")
		}
	}
}

func status(id, state string) func(map[string]any) bool {
	return func(m map[string]any) bool {
		return m["type"] == "status" && m["assignment_id"] == id && m["state"] == state
	}
}

func isType(t string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["type"] == t }
}

func startAgent(t *testing.T, policy config.Policy, f *fake.Fake) (*controlPlane, context.CancelFunc, chan struct{}) {
	return startAgentWith(t, policy, f, nil)
}

func startAgentWith(t *testing.T, policy config.Policy, f *fake.Fake, cacheSource CacheSource) (*controlPlane, context.CancelFunc, chan struct{}) {
	return startAgentOpts(t, policy, f, func(o *Options) { o.Cache = cacheSource })
}

func startAgentOpts(t *testing.T, policy config.Policy, f *fake.Fake, set func(*Options)) (*controlPlane, context.CancelFunc, chan struct{}) {
	cp, cancel, done, _ := startTheAgent(t, policy, f, set)
	return cp, cancel, done
}

// startTheAgent is startAgentOpts, and the agent too.
func startTheAgent(t *testing.T, policy config.Policy, f *fake.Fake, set func(*Options)) (*controlPlane, context.CancelFunc, chan struct{}, *Agent) {
	id := identity.FromSeed(make([]byte, 32))
	cp := newControlPlane(t, id)
	o := Options{
		ServerURL: cp.srv.URL, HostID: "host-1", Identity: id, Policy: policy, Executor: f,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	}
	set(&o)
	a := New(o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = a.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cp, cancel, done, a
}

func startMsg(id string) map[string]any {
	return map[string]any{
		"type": "start", "assignment_id": id, "image": image,
		"workload": map[string]any{"kind": "github-runner", "runner_name": "mcc-" + id, "jit_config": "secret-jit"},
	}
}

func TestTheAgentTellsTheControlPlaneItsPolicy(t *testing.T) {
	policy := config.DefaultPolicy()
	policy.AllowedImages = []string{"ghcr.io/me/*"}
	policy.ExcludedImages = []string{"ghcr.io/me/big"}
	policy.AllowedGitHubURLs = []string{"https://github.com/me/repo"}
	policy.CacheDir = t.TempDir()
	policy.Xcode = "/Applications/Xcode.app"
	cp, _, _ := startAgent(t, policy, fake.New())

	got := (<-cp.hellos).Policy
	if got.MaxVms != 2 || !slices.Equal(got.AllowedImages, policy.AllowedImages) ||
		!slices.Equal(got.ExcludedImages, policy.ExcludedImages) ||
		!slices.Equal(got.AllowedGithubUrls, policy.AllowedGitHubURLs) {
		t.Fatalf("what the host accepts: %+v", got)
	}
	// Defaults are reported as what they are, not as nothing.
	if !slices.Equal(got.AllowedWorkloads, []string{"github-runner"}) || !got.IsolateNetwork ||
		!got.SharedRunner || got.Cache != "runner" || got.UpgradeWaitMinutes != 360 {
		t.Fatalf("defaults: %+v", got)
	}
	// What the host does, not what its file asks for: one that cannot confine a VM's network
	// does not say that it does.
	if policyReport(policy, false).IsolateNetwork {
		t.Fatal("isolation is reported although the host cannot do it")
	}
	// Paths on the host stay on the host.
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), policy.CacheDir) || strings.Contains(string(b), "Xcode") {
		t.Fatalf("the report holds a path: %s", b)
	}
}

func TestJobLifecycle(t *testing.T) {
	f := fake.New()
	f.Leave("stale") // from a previous crash
	cp, _, _ := startAgent(t, config.DefaultPolicy(), f)

	h := <-cp.hellos
	if h.HostID != "host-1" || len(h.Assignments) != 0 {
		t.Fatalf("unexpected hello %+v", h)
	}
	if _, stopped := f.Snapshot(); len(stopped) != 1 || stopped[0] != "stale" {
		t.Fatalf("leftover VM not deleted: %v", stopped)
	}
	c := cp.next(func(m map[string]any) bool {
		imgs, _ := m["images_ready"].([]any)
		return m["type"] == "capacity" && len(imgs) == 1
	})
	if c["slots_total"].(float64) != 2 || c["accepting"] != true {
		t.Fatalf("capacity %v", c)
	}

	cp.send(startMsg("a1"))
	cp.next(status("a1", "starting"))
	cp.next(status("a1", "running"))
	cp.next(status("a1", "finished"))
	started, stopped := f.Snapshot()
	if len(started) != 1 || stopped[len(stopped)-1] != "a1" || f.Running() != 0 {
		t.Fatalf("VM not cleaned up: started=%v stopped=%v", started, stopped)
	}
	if _, stdin, _ := f.Given("a1"); stdin != "secret-jit\n" {
		t.Fatalf("JIT config not passed on stdin: %q", stdin)
	}
}

func TestRefusals(t *testing.T) {
	f := fake.New()
	f.Block = true
	policy := config.DefaultPolicy()
	policy.MaxVMs = 1
	cp, _, _ := startAgent(t, policy, f)
	<-cp.hellos

	bad := startMsg("b1")
	bad["image"] = protocol.ImageSpec{Name: "evil", Source: "docker.io/evil:latest", Platform: "darwin"}
	cp.send(bad)
	m := cp.next(status("b1", "failed"))
	if !strings.Contains(m["reason"].(string), "not in this host's pool configuration") {
		t.Fatalf("reason %v", m["reason"])
	}

	cp.send(startMsg("b2"))
	cp.next(status("b2", "running"))
	cp.send(startMsg("b3"))
	m = cp.next(status("b3", "failed"))
	if m["reason"] != "refused: no free slot" {
		t.Fatalf("reason %v", m["reason"])
	}

	// A repeated start has no further effect.
	cp.send(startMsg("b2"))
	cp.next(status("b2", "running"))
	if started, _ := f.Snapshot(); len(started) != 1 {
		t.Fatalf("duplicate start launched a VM: %v", started)
	}

	cp.send(map[string]any{"type": "stop", "assignment_id": "b2", "reason": "no queued job"})
	m = cp.next(status("b2", "finished"))
	if m["reason"] != "stopped by control plane: no queued job" || f.Running() != 0 {
		t.Fatalf("stop: %v running=%d", m, f.Running())
	}
}

func TestPolicyImagesAndHours(t *testing.T) {
	f := fake.New()
	policy := config.DefaultPolicy()
	policy.AllowedImages = []string{"ghcr.io/other/*"}
	cp, _, _ := startAgent(t, policy, f)
	<-cp.hellos
	cp.send(startMsg("c1"))
	m := cp.next(status("c1", "failed"))
	if !strings.Contains(m["reason"].(string), "not allowed by local policy") {
		t.Fatalf("reason %v", m["reason"])
	}
	if f.Ready(context.Background(), image) {
		t.Fatal("disallowed image was prepared")
	}
}

// waitFor waits a few seconds at most for ok.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStatusSurvivesDisconnect(t *testing.T) {
	f := fake.New()
	f.JobDuration = 300 * time.Millisecond
	cp, _, _, a := startTheAgent(t, config.DefaultPolicy(), f, func(*Options) {})
	<-cp.hellos
	cp.send(startMsg("d1"))
	cp.next(status("d1", "running"))

	// The job finishes while the control plane cannot be reached...
	cp.away.Store(true)
	cp.dropConnection()
	waitFor(t, "the job to finish", func() bool {
		w := a.Activity().Work
		return len(w) == 1 && w[0].State == protocol.AgentAssignmentStateFinished
	})
	// ...and the next hello reports it.
	cp.away.Store(false)
	h := <-cp.hellos
	if len(h.Assignments) != 1 || h.Assignments[0].AssignmentID != "d1" || h.Assignments[0].State != protocol.AgentAssignmentStateFinished {
		t.Fatalf("hello after reconnect: %+v", h)
	}
	// It is no longer work in hand, but is told again in case it was not recorded.
	waitFor(t, "the agent to be idle", a.Idle)
	cp.dropConnection()
	if h := <-cp.hellos; len(h.Assignments) != 1 || h.Assignments[0].State != protocol.AgentAssignmentStateFinished {
		t.Fatalf("second hello after reconnect: %+v", h)
	}
}

func TestRunnerExitBeforeJobIsAFailure(t *testing.T) {
	f := fake.New()
	f.TakeJob = false
	f.ExitCode = 1
	cp, _, _ := startAgent(t, config.DefaultPolicy(), f)
	<-cp.hellos
	cp.send(startMsg("e1"))
	m := cp.next(status("e1", "failed"))
	// The reason carries what the runner said last, which is what tells its owner why.
	if m["reason"] != "runner exited with code 1 before taking a job; it said: √ Connected to GitHub" {
		t.Fatalf("reason %v", m["reason"])
	}
}

func TestIdleTimeoutStopsUnusedRunner(t *testing.T) {
	f := fake.New()
	f.Block = true
	cp, _, _ := startAgent(t, config.DefaultPolicy(), f)
	<-cp.hellos
	s := startMsg("f1")
	s["workload"].(map[string]any)["idle_timeout_seconds"] = 1
	cp.send(s)
	m := cp.next(status("f1", "finished"))
	if m["reason"] != "idle timeout" {
		t.Fatalf("reason %v", m["reason"])
	}
}

func TestLinuxGuestsHaveTheirOwnEntryAndLimit(t *testing.T) {
	f := fake.New()
	f.Block = true // VMs stay up until stopped
	policy := config.DefaultPolicy()
	policy.MaxVMs = 5
	cp, _, _ := startAgent(t, policy, f)
	<-cp.hellos
	c := cp.next(isType("capacity"))
	guests, _ := json.Marshal(c["guests"])
	if string(guests) != `[{"limit":2,"platform":"darwin"},{"limit":0,"platform":"linux"}]` || c["slots_total"].(float64) != 5 {
		t.Fatalf("capacity %v", c)
	}

	linux := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux"}
	cp.send(map[string]any{"type": "config", "pools": []protocol.PoolConfig{}, "images": []protocol.ImageSpec{image, linux}})
	start := func(id string, img protocol.ImageSpec) {
		m := startMsg(id)
		m["image"] = img
		cp.send(m)
	}
	// Two macOS guests is the most; Linux guests use the remaining slots.
	for _, id := range []string{"m1", "m2"} {
		start(id, image)
		cp.next(status(id, "running"))
	}
	start("m3", image)
	if m := cp.next(status("m3", "failed")); !strings.Contains(m["reason"].(string), "2 darwin guests") {
		t.Fatalf("reason %v", m["reason"])
	}
	for _, id := range []string{"l1", "l2", "l3"} {
		start(id, linux)
		cp.next(status(id, "running"))
	}
	start("l4", linux)
	if m := cp.next(status("l4", "failed")); !strings.Contains(m["reason"].(string), "no free slot") {
		t.Fatalf("reason %v", m["reason"])
	}
	if !strings.Contains(f.Script("l1"), executor.LinuxSharesDir) || strings.Contains(f.Script("m1"), executor.LinuxSharesDir) {
		t.Fatal("guests were not given the entry command for their platform")
	}
}

// jitFor is a just-in-time configuration for a runner registered with a repository.
func jitFor(githubURL string) string {
	runner := base64.StdEncoding.EncodeToString([]byte(`{"gitHubUrl":"` + githubURL + `"}`))
	files, _ := json.Marshal(map[string]string{".runner": runner})
	return base64.StdEncoding.EncodeToString(files)
}

func TestJobsGetTheirRepositorysCache(t *testing.T) {
	f := fake.New()
	c := cache.New(t.TempDir(), "", 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	policy := config.DefaultPolicy()
	policy.DiskGB = 150
	cp, _, _ := startAgentWith(t, policy, f, c)
	<-cp.hellos
	cp.next(isType("capacity"))

	run := func(id, jit string) executor.StartOptions {
		m := startMsg(id)
		m["workload"].(map[string]any)["jit_config"] = jit
		cp.send(m)
		cp.next(status(id, "finished"))
		_, _, opts := f.Given(id)
		return opts
	}
	one := run("c1", jitFor("https://github.com/acme/one"))
	two := run("c2", jitFor("https://github.com/acme/two"))
	again := run("c3", jitFor("https://github.com/acme/one"))

	share := one.SharedDirs["mcc-cache"]
	if !share.Writable || !strings.HasSuffix(share.Path, "github.com+acme+one") {
		t.Fatalf("cache share %+v", share)
	}
	if two.SharedDirs["mcc-cache"].Path == share.Path {
		t.Fatal("two repositories were given the same cache")
	}
	if again.SharedDirs["mcc-cache"].Path != share.Path {
		t.Fatal("a repository's second job got a different cache")
	}
	// A job whose repository cannot be told runs, without a cache.
	if unknown := run("c4", "secret-jit"); len(unknown.SharedDirs) != 0 {
		t.Fatalf("a job of unknown origin was given %+v", unknown.SharedDirs)
	}
}

func TestARunnerConfigurationHoldsOnlyARunnersFiles(t *testing.T) {
	runner := base64.StdEncoding.EncodeToString([]byte(`{"gitHubUrl":"https://github.com/acme/builds"}`))
	jit := func(names ...string) string {
		files := map[string]string{}
		for _, n := range names {
			files[n] = runner
		}
		b, _ := json.Marshal(files)
		return base64.StdEncoding.EncodeToString(b)
	}
	if _, err := jitRunner(jit(".runner", ".credentials", ".credentials_rsaparams")); err != nil {
		t.Fatalf("a runner's own files were refused: %v", err)
	}
	for _, name := range []string{"../../.ssh/authorized_keys", "/etc/cron.d/job", ".env", ".Runner", ""} {
		if _, err := jitRunner(jit(".runner", name)); !errors.Is(err, errRunnerFiles) {
			t.Fatalf("%q: %v", name, err)
		}
	}

	// In a VM, whatever else the policy says.
	cp, _, _ := startAgentWith(t, config.DefaultPolicy(), fake.New(), nil)
	<-cp.hellos
	cp.next(isType("capacity"))
	m := startMsg("f1")
	m["workload"].(map[string]any)["jit_config"] = jit(".runner", "../../.ssh/authorized_keys")
	cp.send(m)
	st := cp.next(status("f1", "failed"))
	if st["code"] != "refused_policy" || !strings.Contains(st["reason"].(string), "names a file") {
		t.Fatalf("got %v", st)
	}
}

func TestJITGitHubURL(t *testing.T) {
	runner := base64.StdEncoding.EncodeToString([]byte("\uFEFF" + `{"agentName":"x","gitHubUrl":"https://github.com/acme/builds"}`))
	files, _ := json.Marshal(map[string]string{".runner": runner, ".credentials": "e30="})
	r, err := jitRunner(base64.StdEncoding.EncodeToString(files))
	if err != nil || r.GitHubURL != "https://github.com/acme/builds" {
		t.Fatalf("got %+v %v", r, err)
	}
	if _, err := jitRunner("not base64!"); err == nil {
		t.Fatal("expected error")
	}
}
