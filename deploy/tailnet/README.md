# headscale and the tailnet broker

One image that runs [headscale](https://headscale.net) for a cloud's tailnet, and MCC's broker
beside it (`agent/cmd/mcc-tailnet-broker`). The broker exists so that the control plane holds
only the broker's token, never headscale's API key (https://mycompute.cloud/docs/network).

| Port | What | Who reaches it |
|---|---|---|
| 8080 | headscale | Tailscale clients: your laptop and your hosts |
| 8090 (`BROKER_LISTEN`) | the broker | the control plane, over HTTPS |

On first boot `start.sh` loads `policy.hujson` into headscale (policy mode `database`) and makes
the API key the broker uses, kept in `/var/lib/headscale/broker-api-key`. Keep
`/var/lib/headscale` on a volume.

## Environment

| Variable | |
|---|---|
| `HEADSCALE_SERVER_URL` | The URL clients log in with |
| `HEADSCALE_BASE_DOMAIN` | MagicDNS domain, such as `ts.example.com` |
| `BROKER_TOKEN` | 32+ random characters; the dashboard is given the same |
| `BROKER_TAGS` | Optional; default `tag:mcc-host,tag:mcc-job:ephemeral` |

## Railway

```bash
docker build -f deploy/tailnet/Dockerfile .   # or let Railway build it, from the repository root
```

1. A new project with one service from this repository: root directory the repository root,
   `RAILWAY_DOCKERFILE_PATH=deploy/tailnet/Dockerfile`, a volume at `/var/lib/headscale`.
2. Networking: a **TCP proxy** to port 8080 for clients, because Railway's HTTP edge drops the
   `Upgrade: tailscale-control-protocol` header, and the normal HTTPS domain on port 8090 for
   the broker (`railway domain --port 8090`; Railway sets `$PORT` to 8080, which the image ignores).
3. Variables: `BROKER_TOKEN`, `HEADSCALE_BASE_DOMAIN`, and
   `HEADSCALE_SERVER_URL=http://${{RAILWAY_TCP_PROXY_DOMAIN}}:${{RAILWAY_TCP_PROXY_PORT}}`.
   Plain http is fine: the control channel is Noise-encrypted end to end.
4. `railway ssh -- headscale users create you`, then edit `policy.hujson` (replace `you@`) and
   `headscale policy set -f policy.hujson`.
5. Dashboard → Private network: login server (the TCP proxy URL), broker URL (the HTTPS
   domain), token.

Railway has no UDP, so there is no DERP relay of our own: `config.template.yaml` uses
Tailscale's public relays. That is fine for your own use. Run your own DERP before carrying
anyone else's traffic.

## Day to day

```bash
headscale nodes list                                   # tag:mcc-host nodes are hosts
headscale nodes list-routes
headscale nodes approve-routes -i <id> -r 192.168.1.0/24
headscale auth register --user you --auth-id <id>      # approve your laptop's login
```

To try it locally: `docker run -p 8080:8080 -p 8090:8090 -e HEADSCALE_SERVER_URL=http://127.0.0.1:8080 -e HEADSCALE_BASE_DOMAIN=ts.test -e BROKER_TOKEN=… <image>`;
`agent/internal/tailnet/real_tailscale_test.go` joins a real tailscale to it.
