# Terraform provider for My Compute Cloud

Manages a cloud's images, its pools, which hosts are in each pool and where its events are sent,
from Terraform or OpenTofu. It does what `mcc image`, `mcc pool` and `mcc subscription` do, kept
in a configuration.

Two things stay outside it:

- **Hosts.** A host joins a cloud by enrolling its agent (`mcc enroll`). Terraform finds it
  with `data "mcc_host"` and puts it in pools; it does not make or revoke it.
- **What a host allows.** That is its owner's policy, on the host (`policy.json`, or
  `services.mcc.policy` in the nix-darwin module). An image asks for warm VMs; each host keeps
  no more than the `warm_vms` its policy allows.

## Example: two warm Ubuntu VMs on a Mac

```hcl
terraform {
  required_providers {
    mcc = { source = "my-compute-cloud/mcc" }
  }
}

provider "mcc" {}

resource "mcc_image" "ubuntu" {
  name     = "ubuntu-24.04"
  source   = "ghcr.io/cirruslabs/ubuntu:24.04"
  platform = "linux"
  # Booted and waiting, shared by every pool of the image.
  warm_vms = 2
}

data "mcc_host" "studio" {
  name = "studio"
}

resource "mcc_pool" "linux" {
  name     = "linux"
  label    = "mcc-ubuntu-latest" # runs-on: mcc-ubuntu-latest
  image_id = mcc_image.ubuntu.id
}

resource "mcc_pool_host" "studio" {
  pool_id = mcc_pool.linux.id
  host_id = data.mcc_host.studio.id
}
```

The host keeps both only if its policy allows two warm VMs: `warm_vms`, which is `max_vms`
unless set, must be 2 or more, and the policy must take the image. An image's `warm_vms` has
no upper limit: the control plane divides it among the hosts of the image's pools, each keeping
what its policy and slots allow, and at most two of a macOS image.

A pool's label cannot be one of GitHub's own runners' (`ubuntu-latest`, `macos-15`, ...): a
runner of ours with such a label would be handed jobs written for GitHub's machines.

## Example: problems told in Slack

```hcl
variable "slack_webhook_url" {
  type      = string
  default   = null
  ephemeral = true
}

resource "mcc_subscription" "slack" {
  name        = "slack"
  url         = var.slack_webhook_url
  url_version = 1
}
```

```bash
TF_VAR_slack_webhook_url="$(op read op://vault/item/field)" terraform apply
```

Whoever has a Slack webhook's address can post to its channel, so `url` is write-only: it is in
neither the plan nor the state, and a state in a repository stays free of it. It is needed only
to make the subscription and when `url_version` changes; other plans and applies run without it.
Terraform cannot see that an address is new, here or on the dashboard: raise `url_version` to
send it. Write-only values need Terraform or OpenTofu 1.11.

For a program of yours instead, give its `https` address with `secret` and `secret_version`, which
work the same way. What it is sent is in [Events](https://mycompute.cloud/docs/events#json).

## Signing in

The provider acts with, in order:

1. `server` and `token` in the provider block;
2. `MCC_SERVER_URL` and `MCC_API_TOKEN`;
3. the sign-in `mcc auth login` saved on this machine.

A token made with `scopes` cannot manage pools; use one without. Changing a pool needs a
token of its creator or an admin of the cloud, and putting a host in a pool one that manages
both ([roles](https://mycompute.cloud/docs/clouds.html#roles)).

## Resources

| | |
|---|---|
| `mcc_image` | `name`, `source`, `platform` (`darwin` or `linux`; changing it makes a new image), `host_sources` (by host system), `warm_vms` (0 or more) |
| `mcc_pool` | `name`, `label` (changing it makes a new pool), `isolation` (`vm` or `host`; likewise), `image_id`, `spill_after_seconds`, `queue_ttl_seconds` (0: its tasks never expire); for a `vm` pool, `vm_cpus` with `vm_memory_mb`, and `vm_swap_mb`; for a `host` pool, `job_cpu_cores` with `job_memory_mb`, `private_repos_only` and `keeps_place` |
| `mcc_pool_host` | `pool_id`, `host_id`, `priority` (higher is preferred) |
| `mcc_subscription` | `name`, `url` with `url_version`, `problems` (codes; unset for every error and `demand_waiting`), `format` (`slack` or `json`, from the address unless set; changing it makes a new one); for `json`, `secret` with `secret_version`; gives `destination` |
| `data "mcc_host"` | by `name`: `id`, `platform_os`, `platform_arch`, `connected`, `pools` |
| `data "mcc_image"` | by `name`: `id`, `source`, `platform`, `host_sources`, `warm_vms` |

What each setting does is in [Pools](https://mycompute.cloud/docs/pools.html): [warm
VMs](https://mycompute.cloud/docs/pools.html#warm) and [preferring a
host](https://mycompute.cloud/docs/pools.html#priority).

Existing ones can be imported: `terraform import mcc_pool.linux linux` (an id or a name),
`terraform import mcc_image.ubuntu ubuntu-24.04`, `terraform import mcc_subscription.slack slack` (the
apply after it needs `url`, and `secret` if it has one, and sends them), and
`terraform import mcc_pool_host.studio linux/studio` (pool, then host).

## Installing

The provider is not in the Terraform registry. With Nix, add it to Terraform:

```nix
terraform.withPlugins (p: [ mcc.packages.${system}.terraform-provider ])
```

where `mcc` is the flake `github:my-compute-cloud/mcc`. `terraform init` then finds it at
`my-compute-cloud/mcc` with nothing to download.

Without Nix, build it and point Terraform at it in `~/.terraformrc`:

```bash
go build -o ~/.local/share/terraform-provider-mcc .
```

```hcl
provider_installation {
  dev_overrides {
    "my-compute-cloud/mcc" = "/Users/you/.local/share"
  }
  direct {}
}
```

With `dev_overrides`, skip `terraform init` for this provider.

## Testing

The provider is tested by applying configurations through it with `terraform` against the
control plane, before each change is published here.
