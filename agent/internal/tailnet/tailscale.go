// Package tailnet drives the machine's own tailscale, for a host whose owner's policy puts it
// on a cloud's tailnet (docs/tailnet.md). It does three things: says how tailscale is, logs it
// in to a login server with a key the control plane sent, and brings its advertised routes and
// exit node into line with the policy. Routes come from the policy only.
package tailnet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// Run runs the CLI and returns what it printed, both streams.
type Run func(ctx context.Context, cli string, args ...string) ([]byte, error)

func run(ctx context.Context, cli string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, cli, args...).CombinedOutput()
}

// candidates are where the CLI is looked for when the policy does not name it: on PATH, then
// where Homebrew and the macOS app put it, since a service's PATH is often short.
var candidates = []string{
	"tailscale",
	"/opt/homebrew/bin/tailscale",
	"/usr/local/bin/tailscale",
	"/usr/bin/tailscale",
	"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
}

// Tailscale is the machine's tailscale.
type Tailscale struct {
	// CLI is the tailscale command; empty looks in the usual places.
	CLI string
	// StateFile is where the login server this agent last joined is kept, so that it changes
	// the routes of that tailnet only and never of one its owner joined by hand.
	StateFile string
	// KeyDir is where a key is written for the moment tailscale reads it; empty is the OS's
	// temporary directory.
	KeyDir string
	Run    Run
}

func (t *Tailscale) run(ctx context.Context, args ...string) ([]byte, error) {
	cli, err := t.cli()
	if err != nil {
		return nil, err
	}
	r := t.Run
	if r == nil {
		r = run
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := r(ctx, cli, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		if msg != "" {
			return out, fmt.Errorf("tailscale %s: %w: %s", args[0], err, msg)
		}
		return out, fmt.Errorf("tailscale %s: %w", args[0], err)
	}
	return out, nil
}

var errNoCLI = errors.New("tailscale is not installed")

func (t *Tailscale) cli() (string, error) {
	if t.CLI != "" {
		return t.CLI, nil
	}
	if t.Run != nil {
		return "tailscale", nil // a test's
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
	}
	return "", errNoCLI
}

// State says how tailscale is, as the control plane is told it.
func (t *Tailscale) State(ctx context.Context) protocol.Tailnet {
	out := protocol.Tailnet{Type: protocol.TypeTailnet}
	raw, err := t.run(ctx, "status", "--json")
	if errors.Is(err, errNoCLI) {
		out.State = "absent"
		return out
	}
	var st struct {
		BackendState string
		Self         *struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	// status --json prints JSON and fails when the daemon is stopped or logged out; read it either way.
	if jerr := json.Unmarshal(jsonPart(raw), &st); jerr != nil || st.BackendState == "" {
		out.State = "error"
		if err == nil {
			err = fmt.Errorf("tailscale status said nothing readable")
		}
		out.Error = daemonHint(err).Error()
		return out
	}
	switch st.BackendState {
	case "Running":
		out.State = "running"
	case "Starting":
		out.State = "starting"
	case "Stopped":
		out.State = "stopped"
	default: // NeedsLogin, NeedsMachineAuth, NoState
		out.State = "needs_login"
	}
	if st.Self != nil && out.State != "needs_login" {
		out.Ips = st.Self.TailscaleIPs
		out.DnsName = strings.TrimSuffix(st.Self.DNSName, ".")
	}
	if raw, err := t.run(ctx, "debug", "prefs"); err == nil {
		var prefs struct{ ControlURL string }
		if json.Unmarshal(jsonPart(raw), &prefs) == nil {
			out.ControlURL = prefs.ControlURL
		}
	}
	return out
}

// Join logs tailscale in to loginServer with a single-use key, with the routes and exit node
// the policy allows and nothing else: --reset sets every other setting to its default.
func (t *Tailscale) Join(ctx context.Context, loginServer, authKey string, p config.Tailnet) error {
	dir, err := os.MkdirTemp(t.KeyDir, "mcc-tailnet-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// In a file, not on the command line, where any process could read it.
	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte(authKey), 0o600); err != nil {
		return err
	}
	args := []string{"up", "--reset", "--login-server=" + loginServer, "--auth-key=file:" + keyFile}
	args = append(args, advertise(p)...)
	if p.Hostname != "" {
		args = append(args, "--hostname="+p.Hostname)
	}
	if _, err := t.run(ctx, args...); err != nil {
		return err
	}
	return t.remember(loginServer)
}

// Sync brings the routes and exit node into line with the policy, if tailscale is running on
// the tailnet this agent joined. It reports whether it did.
func (t *Tailscale) Sync(ctx context.Context, st protocol.Tailnet, p config.Tailnet) (bool, error) {
	joined := t.joined()
	if st.State != "running" || joined == "" || !sameURL(st.ControlURL, joined) {
		return false, nil
	}
	_, err := t.run(ctx, append([]string{"set"}, advertise(p)...)...)
	return err == nil, err
}

func advertise(p config.Tailnet) []string {
	return []string{"--advertise-routes=" + strings.Join(p.Routes, ","), fmt.Sprintf("--advertise-exit-node=%t", p.ExitNode)}
}

func (t *Tailscale) remember(loginServer string) error {
	if t.StateFile == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]string{"login_server": loginServer})
	return os.WriteFile(t.StateFile, b, 0o600)
}

func (t *Tailscale) joined() string {
	if t.StateFile == "" {
		return ""
	}
	b, err := os.ReadFile(t.StateFile)
	if err != nil {
		return ""
	}
	var s struct {
		LoginServer string `json:"login_server"`
	}
	_ = json.Unmarshal(b, &s)
	return s.LoginServer
}

// jsonPart is the JSON object in what the CLI printed, past any warning lines before it.
func jsonPart(raw []byte) []byte {
	if i := bytes.IndexByte(raw, '{'); i >= 0 {
		return raw[i:]
	}
	return raw
}

func daemonHint(err error) error {
	if s := err.Error(); strings.Contains(s, "connect") || strings.Contains(s, "tailscaled") {
		return fmt.Errorf("%w (is tailscaled running?)", err)
	}
	return err
}

func sameURL(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "/")) }
	return norm(a) == norm(b)
}
