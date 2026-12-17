package tailnet

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
)

// TestRealTailscale joins a real headscale with a real tailscale. It runs only when given one:
//
//	MCC_TAILSCALE_CLI     the tailscale CLI (a wrapper that runs it in a container will do)
//	MCC_TAILNET_LOGIN     the login server, as the tailscale it drives reaches it
//	MCC_TAILNET_AUTHKEY   a single-use key from the broker
//	MCC_TAILNET_KEY_DIR   where the key file goes, as both this test and that tailscale see it
func TestRealTailscale(t *testing.T) {
	cli, login, key := os.Getenv("MCC_TAILSCALE_CLI"), os.Getenv("MCC_TAILNET_LOGIN"), os.Getenv("MCC_TAILNET_AUTHKEY")
	if cli == "" || login == "" || key == "" {
		t.Skip("set MCC_TAILSCALE_CLI, MCC_TAILNET_LOGIN and MCC_TAILNET_AUTHKEY to run against a real tailscale")
	}
	ctx := context.Background()
	ts := &Tailscale{CLI: cli, StateFile: t.TempDir() + "/tailnet.json", KeyDir: os.Getenv("MCC_TAILNET_KEY_DIR")}
	before := ts.State(ctx)
	t.Logf("before: %+v", before)
	if before.State == "running" && sameURL(before.ControlURL, login) {
		t.Fatal("already on the tailnet; start from a logged-out tailscale")
	}

	p := config.Tailnet{Routes: []string{"192.168.77.0/24"}, Hostname: "mcc-e2e"}
	if err := ts.Join(ctx, login, key, p); err != nil {
		t.Fatal(err)
	}
	after := ts.State(ctx)
	t.Logf("after: %+v", after)
	if after.State != "running" || !sameURL(after.ControlURL, login) || len(after.Ips) == 0 || !strings.HasPrefix(after.DnsName, "mcc-e2e.") {
		t.Fatalf("not on the tailnet: %+v", after)
	}

	p.Routes = []string{"192.168.77.0/24", "10.77.0.0/16"}
	if did, err := ts.Sync(ctx, after, p); !did || err != nil {
		t.Fatalf("sync: %v %v", did, err)
	}
	if st := ts.State(ctx); st.State != "running" {
		t.Fatalf("after sync: %+v", st)
	}
}
