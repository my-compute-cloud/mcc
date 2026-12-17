package tailnet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
)

// fakeCLI answers as tailscale does, and records what it was asked.
type fakeCLI struct {
	status, prefs string
	statusErr     error
	calls         [][]string
	keys          []string // what each up's key file held when up ran
	upErr         error
}

func (f *fakeCLI) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	switch args[0] {
	case "status":
		return []byte(f.status), f.statusErr
	case "debug":
		return []byte(f.prefs), nil
	case "up":
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
				b, _ := os.ReadFile(p)
				f.keys = append(f.keys, string(b))
				if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
					return nil, errors.New("key file readable by others")
				}
			}
		}
		return nil, f.upErr
	}
	return nil, nil
}

func TestState(t *testing.T) {
	f := &fakeCLI{
		status: `{"BackendState":"Running","Self":{"DNSName":"router.ts.example.test.","TailscaleIPs":["100.64.0.3","fd7a:115c:a1e0::3"]}}`,
		prefs:  "Warning: something\n{\"ControlURL\":\"http://metro.proxy.test:57943\"}",
	}
	ts := &Tailscale{Run: f.run}
	st := ts.State(context.Background())
	if st.State != "running" || st.ControlURL != "http://metro.proxy.test:57943" || st.DnsName != "router.ts.example.test" || len(st.Ips) != 2 {
		t.Fatalf("%+v", st)
	}

	// Logged out: status fails, but says so in JSON.
	f.status, f.statusErr = `{"BackendState":"NeedsLogin","Self":{"TailscaleIPs":null}}`, errors.New("exit status 1")
	if st := ts.State(context.Background()); st.State != "needs_login" || st.Ips != nil {
		t.Fatalf("%+v", st)
	}

	// No daemon: an error the owner can act on.
	f.status, f.statusErr = "failed to connect to local tailscaled; it doesn't appear to be running", errors.New("exit status 1")
	if st := ts.State(context.Background()); st.State != "error" || !strings.Contains(st.Error, "is tailscaled running?") {
		t.Fatalf("%+v", st)
	}

	// No CLI at all.
	if st := (&Tailscale{CLI: ""}).stateWithout(t); st.State != "absent" {
		t.Fatalf("%+v", st)
	}
}

// stateWithout asks for the state with no CLI anywhere the agent looks.
func (ts *Tailscale) stateWithout(t *testing.T) (out struct{ State string }) {
	t.Helper()
	saved := candidates
	candidates = []string{filepath.Join(t.TempDir(), "no-tailscale")}
	defer func() { candidates = saved }()
	out.State = ts.State(context.Background()).State
	return out
}

func TestJoinUsesAKeyFileAndThePolicysRoutesOnly(t *testing.T) {
	f := &fakeCLI{}
	dir := t.TempDir()
	ts := &Tailscale{Run: f.run, StateFile: filepath.Join(dir, "tailnet.json"), KeyDir: dir}
	p := config.Tailnet{Routes: []string{"192.168.1.0/24", "10.0.0.0/8"}, ExitNode: true, Hostname: "router"}
	if err := ts.Join(context.Background(), "http://metro.proxy.test:57943", "hskey-auth-secret", p); err != nil {
		t.Fatal(err)
	}
	up := f.calls[0]
	want := []string{"up", "--reset", "--login-server=http://metro.proxy.test:57943", "--advertise-routes=192.168.1.0/24,10.0.0.0/8", "--advertise-exit-node=true", "--hostname=router"}
	for _, w := range want {
		if !slices.Contains(up, w) {
			t.Fatalf("up %v lacks %s", up, w)
		}
	}
	if strings.Contains(strings.Join(up, " "), "hskey-auth-secret") {
		t.Fatal("the key was on the command line")
	}
	if f.keys[0] != "hskey-auth-secret" {
		t.Fatalf("key file held %q", f.keys[0])
	}
	// The key is gone once tailscale has read it.
	if left, _ := filepath.Glob(filepath.Join(dir, "mcc-tailnet-*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	if ts.joined() != "http://metro.proxy.test:57943" {
		t.Fatalf("joined %q", ts.joined())
	}

	// A failed up leaves nothing remembered of a new server.
	f.upErr = errors.New("exit status 1")
	if err := ts.Join(context.Background(), "http://other.test:1", "k", p); err == nil {
		t.Fatal("no error")
	}
	if ts.joined() != "http://metro.proxy.test:57943" {
		t.Fatalf("joined %q", ts.joined())
	}
}

func TestSyncOnlyOnTheTailnetItJoined(t *testing.T) {
	f := &fakeCLI{}
	dir := t.TempDir()
	ts := &Tailscale{Run: f.run, StateFile: filepath.Join(dir, "tailnet.json")}
	p := config.Tailnet{Routes: []string{"192.168.1.0/24"}}

	// Never joined: the owner's own tailnet is left alone.
	st := ts.State(context.Background())
	st.State, st.ControlURL = "running", "https://controlplane.tailscale.com"
	if did, _ := ts.Sync(context.Background(), st, p); did {
		t.Fatal("changed a tailnet it did not join")
	}
	_ = ts.remember("http://metro.proxy.test:57943")
	if did, _ := ts.Sync(context.Background(), st, p); did {
		t.Fatal("changed another tailnet")
	}
	st.ControlURL = "http://metro.proxy.test:57943/"
	f.calls = nil
	if did, err := ts.Sync(context.Background(), st, p); !did || err != nil {
		t.Fatal(did, err)
	}
	if got := strings.Join(f.calls[0], " "); got != "set --advertise-routes=192.168.1.0/24 --advertise-exit-node=false" {
		t.Fatalf("ran %s", got)
	}
}
