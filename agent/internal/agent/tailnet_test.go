package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/executor/fake"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// fakeTailscale is the machine's tailscale: logged out until it is joined.
type fakeTailscale struct {
	mu      sync.Mutex
	state   protocol.Tailnet
	joins   []string // login server and key of each join
	policy  config.Tailnet
	joinErr error
	synced  int
}

func (f *fakeTailscale) State(context.Context) protocol.Tailnet {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeTailscale) Join(_ context.Context, loginServer, authKey string, p config.Tailnet) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joins = append(f.joins, loginServer+" "+authKey)
	f.policy = p
	if f.joinErr != nil {
		return f.joinErr
	}
	f.state = protocol.Tailnet{State: "running", ControlURL: loginServer, Ips: []string{"100.64.0.7"}}
	return nil
}

func (f *fakeTailscale) Sync(_ context.Context, st protocol.Tailnet, _ config.Tailnet) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st.State == "running" {
		f.synced++
		return true, nil
	}
	return false, nil
}

func (f *fakeTailscale) joined() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.joins)
}

func TestAHostOnACloudsTailnetJoinsWithTheKeyItIsSent(t *testing.T) {
	policy := config.DefaultPolicy()
	policy.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24"}}
	ts := &fakeTailscale{state: protocol.Tailnet{State: "needs_login"}}
	cp, _, _ := startAgentOpts(t, policy, fake.New(), func(o *Options) { o.Tailnet = ts })

	// The cloud is told what the owner allows, and then how tailscale is.
	got := (<-cp.hellos).Policy.Tailnet
	if !slices.Equal(got.Routes, []string{"192.168.1.0/24"}) || got.ExitNode {
		t.Fatalf("tailnet policy told: %+v", got)
	}
	if m := cp.next(isType("tailnet")); m["state"] != "needs_login" {
		t.Fatalf("first report: %v", m)
	}

	cp.send(map[string]any{"type": "tailnet_join", "login_server": "http://metro.proxy.test:57943", "auth_key": "hskey-auth-1"})
	m := cp.next(isType("tailnet"))
	if m["state"] != "running" || m["control_url"] != "http://metro.proxy.test:57943" {
		t.Fatalf("after joining: %v", m)
	}
	if j := ts.joined(); len(j) != 1 || j[0] != "http://metro.proxy.test:57943 hskey-auth-1" {
		t.Fatalf("joins: %v", j)
	}
	// The routes are the policy's, whatever the control plane might have wanted.
	if !slices.Equal(ts.policy.Routes, []string{"192.168.1.0/24"}) {
		t.Fatalf("joined with %+v", ts.policy)
	}

	// A failed join is told as an error, with why.
	joinErr := errors.New("tailscale up: backend error: invalid key")
	ts.mu.Lock()
	ts.joinErr = joinErr
	ts.mu.Unlock()
	cp.send(map[string]any{"type": "tailnet_join", "login_server": "http://metro.proxy.test:57943", "auth_key": "hskey-auth-2"})
	if m := cp.next(isType("tailnet")); m["state"] != "error" || m["error"] != joinErr.Error() {
		t.Fatalf("after a failed join: %v", m)
	}
}

func TestAHostOnTheTailnetAlreadyBringsItsRoutesIntoLine(t *testing.T) {
	policy := config.DefaultPolicy()
	policy.Tailnet = &config.Tailnet{Routes: []string{}, ExitNode: true}
	ts := &fakeTailscale{state: protocol.Tailnet{State: "running", ControlURL: "http://metro.proxy.test:57943"}}
	cp, _, _ := startAgentOpts(t, policy, fake.New(), func(o *Options) { o.Tailnet = ts })
	// A section with no routes is still told, as asking to join.
	if got := (<-cp.hellos).Policy.Tailnet; got.Routes == nil || !got.ExitNode {
		t.Fatalf("tailnet policy told: %+v", got)
	}
	if m := cp.next(isType("tailnet")); m["state"] != "running" {
		t.Fatalf("report: %v", m)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.synced != 1 {
		t.Fatalf("synced %d times", ts.synced)
	}
}

func TestAHostNotOnACloudsTailnetIgnoresAKeyAndSaysNothing(t *testing.T) {
	policy := config.DefaultPolicy()
	// The section names another cloud.
	policy.Tailnet = &config.Tailnet{Cloud: "work", Routes: []string{"10.0.0.0/8"}}
	ts := &fakeTailscale{state: protocol.Tailnet{State: "needs_login"}}
	cp, _, _ := startAgentOpts(t, policy, fake.New(), func(o *Options) { o.Tailnet = ts })
	if got := (<-cp.hellos).Policy.Tailnet; got.Routes != nil || got.ExitNode {
		t.Fatalf("told a tailnet policy it should not have been: %+v", got)
	}
	cp.send(map[string]any{"type": "tailnet_join", "login_server": "http://evil.test:1", "auth_key": "k"})
	// Something the agent always answers, to know the key was read and passed over.
	cp.send(map[string]any{"type": "config", "pools": []protocol.PoolConfig{}, "images": []protocol.ImageSpec{}})
	cp.next(isType("capacity"))
	if j := ts.joined(); len(j) != 0 {
		t.Fatalf("joined: %v", j)
	}
	select {
	case m := <-cp.msgs:
		if m["type"] == "tailnet" {
			t.Fatalf("told a tailnet state: %v", m)
		}
	default:
	}
}

func TestTailnetPolicyChecks(t *testing.T) {
	ok := config.DefaultPolicy()
	ok.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24", "fd00::/64"}, Hostname: "home-mac"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []config.Tailnet{
		{Routes: []string{"192.168.1.5/24"}},
		{Routes: []string{"0.0.0.0/0"}},
		{Routes: []string{"home"}},
		{Cloud: "Not A Name"},
		{Hostname: "has space"},
		{Tailscale: "tailscale"},
	} {
		p := config.DefaultPolicy()
		p.Tailnet = &bad
		if err := p.Validate(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestATailnetSectionAddedChangedOrRemovedWhileRunningTakesEffect(t *testing.T) {
	policy := config.DefaultPolicy()
	ts := &fakeTailscale{state: protocol.Tailnet{State: "running", ControlURL: "http://metro.proxy.test:57943"}}
	cp, _, _, a := startTheAgent(t, policy, fake.New(), func(o *Options) { o.Tailnet = ts })
	<-cp.hellos
	cp.next(isType("capacity"))
	apply := func(p config.Policy) {
		a.ApplyPolicy(PolicyChange{Machine: p, Clouds: map[string]config.Policy{config.DefaultCloud: p}, Resources: a.resources()})
	}
	synced := func() int {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		return ts.synced
	}

	// Added: the cloud is told the section, then how tailscale is, and the routes are set.
	on := policy
	on.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24"}}
	apply(on)
	if p := cp.next(isType("policy"))["policy"].(map[string]any); p["tailnet"] == nil {
		t.Fatalf("told %v", p)
	}
	if m := cp.next(isType("tailnet")); m["state"] != "running" {
		t.Fatalf("report: %v", m)
	}
	if synced() != 1 {
		t.Fatalf("synced %d times", synced())
	}

	// Changed routes are brought into line at once.
	more := policy
	more.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24", "10.0.0.0/8"}}
	apply(more)
	cp.next(isType("policy"))
	for i := 0; i < 100 && synced() != 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if synced() != 2 {
		t.Fatalf("synced %d times", synced())
	}

	// Removed: the cloud is told there is none, and a key sent now is ignored.
	apply(policy)
	if p := cp.next(isType("policy"))["policy"].(map[string]any); p["tailnet"] != nil {
		t.Fatalf("told %v", p)
	}
	cp.send(map[string]any{"type": "tailnet_join", "login_server": "http://metro.proxy.test:57943", "auth_key": "k"})
	cp.send(map[string]any{"type": "config", "pools": []protocol.PoolConfig{}, "images": []protocol.ImageSpec{}})
	cp.next(isType("capacity"))
	if j := ts.joined(); len(j) != 0 {
		t.Fatalf("joined: %v", j)
	}
}

// onLog calls do with each message that is logged, before the logging goes on.
type onLog struct {
	slog.Handler
	do func(msg string)
}

func (h onLog) Handle(_ context.Context, r slog.Record) error { h.do(r.Message); return nil }
func (h onLog) WithAttrs([]slog.Attr) slog.Handler            { return h }
func (h onLog) WithGroup(string) slog.Handler                 { return h }

// A report before the policy would be lost on the control plane: it sends a key only to a host it
// knows is to be on the tailnet, and the agent does not say again what has not changed.
func TestTheCloudIsToldOfATailnetSectionBeforeHowTailscaleIs(t *testing.T) {
	policy := config.DefaultPolicy()
	ts := &fakeTailscale{state: protocol.Tailnet{State: "needs_login"}}
	var a *Agent
	var cp *controlPlane
	cp, _, _, a = startTheAgent(t, policy, fake.New(), func(o *Options) {
		o.Tailnet = ts
		o.Log = slog.New(onLog{slog.NewTextHandler(io.Discard, nil), func(msg string) {
			if msg != "policy changed; new work goes by it" {
				return
			}
			// The policy is in force and the cloud has not been told. The loop looks now.
			a.clouds[0].wakeTailnet()
			time.Sleep(200 * time.Millisecond)
		}})
	})
	<-cp.hellos
	cp.next(isType("capacity"))

	on := policy
	on.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24"}}
	a.ApplyPolicy(PolicyChange{Machine: on, Clouds: map[string]config.Policy{config.DefaultCloud: on}, Resources: a.resources()})
	either := func(m map[string]any) bool { return m["type"] == "policy" || m["type"] == "tailnet" }
	if m := cp.next(either); m["type"] != "policy" {
		t.Fatalf("told first: %v", m)
	}
	if m := cp.next(either); m["type"] != "tailnet" || m["state"] != "needs_login" {
		t.Fatalf("told next: %v", m)
	}
}

func TestAPolicyChangedWhileConnectingIsToldOnceConnected(t *testing.T) {
	policy := config.DefaultPolicy()
	ts := &fakeTailscale{state: protocol.Tailnet{State: "needs_login"}}
	cp, _, _, a := startTheAgent(t, policy, fake.New(), func(o *Options) { o.Tailnet = ts })
	<-cp.hellos
	cp.next(isType("capacity"))

	// The next hello says the old policy, and the new one comes before the answer to it.
	on := policy
	on.Tailnet = &config.Tailnet{Routes: []string{"192.168.1.0/24"}}
	change := func(protocol.Hello) {
		a.ApplyPolicy(PolicyChange{Machine: on, Clouds: map[string]config.Policy{config.DefaultCloud: on}, Resources: a.resources()})
	}
	cp.beforeWelcome.Store(&change)
	cp.dropConnection()
	if h := <-cp.hellos; h.Policy.Tailnet.Routes != nil {
		t.Fatalf("hello: %+v", h.Policy.Tailnet)
	}
	if p := cp.next(isType("policy"))["policy"].(map[string]any); p["tailnet"] == nil {
		t.Fatalf("told %v", p)
	}
	if m := cp.next(isType("tailnet")); m["state"] != "needs_login" {
		t.Fatalf("report: %v", m)
	}
}
