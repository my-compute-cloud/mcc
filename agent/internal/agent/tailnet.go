package agent

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/config"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// Tailscale is the machine's tailscale, as the agent uses it (internal/tailnet).
type Tailscale interface {
	State(ctx context.Context) protocol.Tailnet
	Join(ctx context.Context, loginServer, authKey string, p config.Tailnet) error
	Sync(ctx context.Context, st protocol.Tailnet, p config.Tailnet) (bool, error)
}

// tailnetEvery is how often a connected cloud's tailnet state is looked at again, and told
// if it changed.
var tailnetEvery = 5 * time.Minute

// tailnetPolicy is the policy's tailnet section if it names this cloud and the agent can drive
// tailscale, or nil.
func (c *cloud) tailnetPolicy() *config.Tailnet {
	if c.o.Tailnet == nil {
		return nil
	}
	return c.policy().TailnetFor(c.name)
}

// wakeTailnet has the tailnet loop look again now, if this cloud is connected.
func (c *cloud) wakeTailnet() {
	select {
	case c.tailnetWake <- struct{}{}:
	default:
	}
}

// tailnetLoop tells the cloud how the machine's tailscale is while the policy puts the machine
// on its tailnet: once the connection is up, or once the policy says so, and again whenever it
// changes. On the tailnet this agent joined, it first brings the routes and exit node into line
// with the policy, which may have changed since.
func (c *cloud) tailnetLoop(ctx context.Context) {
	// Drop a wake meant for the last connection; this one looks now anyway.
	select {
	case <-c.tailnetWake:
	default:
	}
	var synced *config.Tailnet // the section the routes were last brought into line with
	look := func() {
		c.tailnet.Lock()
		defer c.tailnet.Unlock()
		p := c.tailnetPolicy()
		if p == nil || !c.tailnetKnown.Load() {
			// Not, or no longer, on this cloud's tailnet: the agent leaves tailscale as it is,
			// and says nothing of it. Nor does it before the cloud was told of the section: a
			// cloud that does not know of it sends no key, and what has not changed since is not
			// said again. Telling it wakes this loop.
			synced, c.tailnetTold = nil, ""
			return
		}
		st := c.o.Tailnet.State(ctx)
		always := synced == nil
		if synced == nil || !sameTailnet(*synced, *p) {
			if did, err := c.o.Tailnet.Sync(ctx, st, *p); err != nil {
				c.log.Warn("could not set the tailnet routes the policy asks for", "err", err)
			} else {
				if did {
					st = c.o.Tailnet.State(ctx)
				}
				cp := *p
				synced = &cp
			}
		}
		c.tellTailnet(st, always)
	}
	look()
	t := time.NewTicker(tailnetEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.tailnetWake:
		}
		look()
	}
}

func sameTailnet(a, b config.Tailnet) bool {
	return slices.Equal(a.Routes, b.Routes) && a.ExitNode == b.ExitNode
}

// handleTailnetJoin logs the machine in to the cloud's tailnet with the key the cloud sent.
// A machine whose policy does not put it on this cloud's tailnet ignores it.
func (c *cloud) handleTailnetJoin(ctx context.Context, m protocol.TailnetJoin) {
	p := c.tailnetPolicy()
	if p == nil {
		c.log.Warn("ignoring a tailnet key: the policy does not put this machine on this cloud's tailnet")
		return
	}
	go func() {
		c.tailnet.Lock()
		defer c.tailnet.Unlock()
		c.log.Info("joining the cloud's tailnet", "login_server", m.LoginServer, "routes", p.Routes, "exit_node", p.ExitNode)
		// Not cut short if the connection drops: a login half done is worse than one finished
		// and told on the next connection. The CLI has its own time limit.
		err := c.o.Tailnet.Join(context.WithoutCancel(ctx), m.LoginServer, m.AuthKey, *p)
		st := c.o.Tailnet.State(ctx)
		if err != nil {
			c.log.Warn("could not join the cloud's tailnet", "err", err)
			st.State, st.Error = "error", err.Error()
		} else {
			c.log.Info("joined the cloud's tailnet", "state", st.State, "ips", st.Ips)
		}
		c.tellTailnet(st, true)
	}()
}

// tellTailnet sends st if it is not what the cloud was last told, or always. Held: c.tailnet.
func (c *cloud) tellTailnet(st protocol.Tailnet, always bool) {
	st.Type = protocol.TypeTailnet
	key, _ := json.Marshal(st)
	if !always && string(key) == c.tailnetTold {
		return
	}
	if c.send(&st) {
		c.tailnetTold = string(key)
	}
}
