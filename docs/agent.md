# Agent

The agent (`mcc`) runs on the host. It opens one outbound WebSocket to the control plane,
reports capacity, prepares images, and runs each assignment in a fresh VM that it deletes
afterwards. It never accepts inbound connections.

A host is an Apple Silicon Mac, where the VMs are [Tart](https://tart.run)'s, or a Linux
machine, where they are QEMU's with KVM. What follows is for Macs unless it says otherwise;
[Linux hosts](#linux-hosts) has what differs.

## Install

Apple Silicon Mac with [Tart](https://tart.run) installed (the agent drives it; MCC does not
ship it).

- **Nix (nix-darwin):**

  ```nix
  inputs.mcc.url = "github:my-compute-cloud/mcc";
  # in the darwin configuration
  imports = [ inputs.mcc.darwinModules.default ];
  services.mcc-agent.enable = true;
  services.mcc-agent.policy = { allowed_github_urls = [ "https://github.com/your-org" ]; };
  ```

  Tart is unfree in nixpkgs, so the configuration needs `nixpkgs.config.allowUnfree = true`
  (or an `allowUnfreePredicate` that admits `tart`). The module runs `mcc run` as a launchd
  agent in the user's session and logs to `~/Library/Logs/mcc-agent.log`. Until the host is
  enrolled the service exits cleanly.

  The module also raises the Mac's kernel limits that VMs' shares use up, at each activation
  and, through a launchd daemon, at boot: `kern.maxvnodes` and `kern.maxfiles` to 1048576 and
  `kern.maxfilesperproc` to 524288 (`services.mcc-agent.kernelLimits`; a limit already higher
  is left alone). See [Rust](#rust) for why. Installed any other way, raise them yourself, for
  example `sudo sysctl -w kern.maxvnodes=1048576`, which lasts until the Mac restarts.

  The flake's package is the signed release binary; `packages.agent-source` builds from source.

- **Homebrew:** `brew install my-compute-cloud/tap/mcc`
- **Install script:** `curl -fsSL https://mycompute.cloud/install.sh | sh`. It downloads the
  latest release, checks it against the release's checksums and, on a Mac, Apple's signature,
  and installs it to `/usr/local/bin`. On a Linux host it also leaves the systemd unit in
  `/usr/local/share/mcc`; see [Linux hosts](#linux-hosts).
- **From source:** `cd agent && go build -o mcc ./cmd/mcc`

Every release file carries GitHub build provenance:
`gh attestation verify mcc-darwin-arm64.tar.gz --repo my-compute-cloud/mcc`. The Mac binary is
also signed with an Apple Developer ID and notarized. The Linux ones
(`mcc-linux-amd64.tar.gz`, `mcc-linux-arm64.tar.gz`) are static binaries with no signature of
their own.

## Enroll

Sign in on the host, then enroll it into a pool. Nothing is copied or pasted:

```bash
mcc auth login
```

```bash
mcc enroll --pool <pool>
```

`mcc auth login` prints a short code and opens <https://mycompute.cloud/cli>, where you approve
it while signed in. It works over SSH too: open the address it prints on any machine. The
sign-in is yours, not the host's. It is kept in `~/.config/mcc/credentials.json`, readable only
by you, lasts 90 days from its last use, and `mcc auth logout` ends it. `--read-only` asks for
a sign-in that can see everything and change nothing.

Without signing in, add the host from the dashboard at <https://mycompute.cloud/dashboard>,
which gives you a single-use command:

```bash
mcc enroll --server https://<control plane> <token>
```

The token is single use and expires after 15 minutes. Enrollment generates an Ed25519 key in
the state directory; only the public key is sent. Every connection is authenticated by signing
a fresh challenge. Revoking the host in the control plane deletes its public key.

State lives in `~/Library/Application Support/mcc` on a Mac and in `~/.config/mcc` (or
`$XDG_CONFIG_HOME/mcc`) on Linux; override with `MCC_HOME`:

| File | Holds |
|---|---|
| `identity.key` | The private key, mode 0600 |
| `state.json` | Server URL and host id |
| `policy.json` | Local policy (optional; `MCC_POLICY_FILE` points elsewhere) |
| `runner/`, `runner-linux/` | Cached GitHub Actions runner for macOS and for Linux guests, shared read-only into VMs |
| `kvm/` | On a Linux host: image bases, the files of running VMs, and the runner as a disk image |
| `clouds/<name>/` | Another cloud this machine is enrolled in: its own `identity.key`, `state.json` and `policy.json`; see below |

## One machine in several clouds

A machine can be a host in more than one cloud: your own, and an organization's you offer it
to. Enroll it again, under a name of your own for the second cloud:

```bash
mcc enroll --cloud acme --server https://<control plane> <token>
```

Signed in, `mcc enroll --cloud acme --pool <pool>` does the same for the cloud you chose when
you signed in. The name is only ever used on this machine. A machine enrolled once is in the
cloud `default`, whose files stay where they were.

There is still one agent and one service. The agent holds a connection to each cloud, and a
running agent connects a newly enrolled one by itself once it is idle. Each cloud knows the
machine as a host of its own, with its own key, and nothing tells one cloud about another or
about the other's work.

**What a second cloud may do is not what the first may.** The policy file describes the
machine, and what the cloud `default` may do. Another cloud starts with nothing you did not
give it by name: it runs GitHub Actions jobs in VMs, from any image of that cloud, and nothing
else. No tasks, no scripts, no work on the host itself, no Nix store, no uploaded output. Only
`active_hours` carries over, because it says when the machine works at all. To give it more,
or less, write `clouds/<name>/policy.json`:

```json
{
  "max_vms": 1,
  "allowed_github_urls": ["https://github.com/acme"]
}
```

| Field | Without it | Meaning |
|---|---|---|
| `max_vms` | the machine's | The most VMs this cloud may have here at once; never more than the machine's |
| `allowed_images`, `excluded_images` | any image of that cloud | As in the machine's policy |
| `allowed_github_urls` | any | As in the machine's policy |
| `active_hours` | the machine's | `""` for always |
| `allowed_workloads`, `script_timeout_seconds` | GitHub runners only | As in the machine's policy: `[]` for this cloud's declared tasks only ([tasks only](#a-host-that-takes-tasks-only)) |
| `host_tasks` | off | `enabled`, `max` and `github_runner` only. The account and directory are the machine's, so the machine's policy must have `host_tasks` first |
| `tasks` | none | Tasks this cloud may run. They are not the first cloud's tasks |
| `share_nix_store` | `false` | As in the machine's policy |
| `task_output.upload` | `false` | As in the machine's policy |

Anything else in that file is refused, so that a field meant for the machine is not silently
ignored. `mcc policy check` says what each cloud is permitted, and `mcc policy --cloud NAME`
prints the policy as it governs one.

What the clouds share is the machine:

- **Capacity.** `max_vms`, the limit of two macOS guests and `host_tasks.max` count work from
  every cloud together. Each cloud is told the smaller of what its own cap leaves and what the
  machine has free, and told again when another cloud takes or gives back a slot. Two clouds
  may still ask for the last slot at once; one is refused for want of room and its control
  plane places the work elsewhere. Nothing reserves a share for a cloud: the first to ask gets
  the slot. Each cloud's plan counts the machine as one of its hosts. A machine that takes
  [work by the compute it needs](#work-by-the-compute-it-needs) counts every cloud's work in
  the same way, and a cloud without a `max` of its own then has no limit on the number.
- **Images and the runner.** A base image is kept by its source, so one that two clouds name
  is fetched once.
- **Draining and upgrading.** `mcc drain` and a newer agent drain the machine for every cloud.

What they do not share: job caches. Each cloud other than the first has its own under
`cache_dir/clouds/<name>`, whatever `cache_scope` says, and each may grow to `cache_max_gb`. A
task's output can be read through the control plane only by the cloud that asked for the task.

To take a machine out of a cloud, remove the host in that cloud's control plane and delete
`clouds/<name>` (for the first, `state.json` and `identity.key`), then restart the agent.

## Checking a host

```bash
mcc check
```

says what is wrong with this host and what to do about it: whether it is enrolled, whether
the agent is running and connected, whether it can run VMs, which pools it is in, and whether
its own policy admits each pool's image and the GitHub accounts that send jobs. It exits with a
failure if anything stops work from running, and `--json` gives the same as a list of
findings, each with a `code` that does not change. Signed out, it looks at this machine only.

`mcc policy check [FILE]` says in words what a policy file permits, before the agent reads it.

On a machine in several clouds, `mcc check` names each cloud, says what each may do and
whether the agent is connected to it. What the control plane knows is asked of the one cloud
you are signed in to.

One agent runs per state directory: it holds a lock on `agent.lock` there, which is how
`mcc check` knows whether it is running. It also says what the agent has in hand, which is
what an upgrade would wait for.

## Upgrading, and draining a host

Installing a newer agent does not stop the one that is running. The running agent notices
that a different one is installed where it was started from, and then:

1. It **drains**: it tells the control plane it takes no new work, and work that was already
   on its way to it is taken elsewhere. The one exception is CI, in a VM, of the repository that
   a task still running on a draining host is for: the task may be waiting for it, and would
   otherwise hold the upgrade back for as long as it is let.
2. It lets what it has finish: jobs, tasks, and an image that is being downloaded.
3. Once nothing is running it replaces itself with the installed agent, in place. The service
   manager sees nothing happen, so nothing is restarted and no job is lost to an update.

Work can hold this back for six hours, or for what `upgrade_wait_minutes` says in the host's
policy; after that the agent switches anyway and what is left is stopped. `0` waits as long
as it takes. `mcc check` and `mcc status` say when a host is draining and why.

This is the same however the agent was installed. The nix-darwin module starts the agent
through a launcher in the system profile and names it in `MCC_UPGRADE_PATH`, so a system
update that changes the agent is picked up this way and never restarts it. Its policy is in
`/etc/mcc`, outside the launcher, so a system update that changes only the policy is not an
upgrade: the running agent puts it in force within seconds (see "Changing the policy").
Elsewhere the agent watches its own file, which the install script replaces. A rollback is
picked up like an upgrade.

To see which agent is running, compare the two:

```bash
mcc version
```

is the installed one, and the `Agent ...` line of `mcc check` is the one that is running.
A build from source carries the commit it was made from, such as `0.1.0+e2c4478`, so two
builds of the same number can be told apart; a release carries its number alone. When the
two differ, the running agent has not switched yet, and `mcc check` says what it is waiting
for. `mcc host show HOST` shows the same from any machine signed in to the account.

Stopping the service is different, and still immediate: `launchctl bootout`, `systemctl stop`
and a shutdown stop what is running. To empty a host first:

```bash
mcc drain --wait
```

takes no new work and returns once nothing is running; `mcc resume` undoes it. The agent
listens for this on `agent.sock` in its state directory, which only its own account can open.

### Draining a host from somewhere else

A machine whose screen has frozen may still be running its work well, and can only be restarted
by holding its power button. To lose none of that work, drain it first from another machine or a
phone: open the host on the dashboard and press **Drain**, or

```bash
mcc host drain --wait HOST
```

It does what `mcc drain` does on the host. The dashboard says **Drained**, and the command
returns, once nothing is left in hand: no job or task of any cloud, no status still to be
delivered, no image being fetched. Then it can be switched off. **Take work again**, or
`mcc host resume HOST`, undoes it.

- **It waits for work, and stops none.** A task that may run for five hours may hold it that
  long. `mcc task cancel` ends one that is not worth waiting for.
- **It lasts until the agent is started again.** After the restart the host takes work by itself.
  An agent that switches to a newer one meanwhile stays drained.
- **Who may:** an admin of the cloud, or whoever added the host.
- **On a machine in several clouds** only the cloud `default` may, since it stops every cloud's
  work. The others are told the host takes no work, as ever.
- The host must be connected, with an agent that knows this. Of an older one the dashboard says so.

If it is only the Dock that hangs, as when Mission Control freezes, restarting that may be all it
takes. Where work on the host runs as the account that is logged in (`allow_same_user`, or `user`
set to it), declare it as a [task](#tasks), and give it little to need so that a busy host has room:

```json
"restart-dock": { "command": ["/usr/bin/killall", "Dock"], "timeout_seconds": 30, "needs": { "cpu_cores": 0.1, "memory_mb": 64 } }
```

Then `mcc task run --pool HOST restart-dock` from anywhere runs it on that machine: a host's name
or id does for a pool ([operations.md](operations.md#a-task-for-one-machine)), so every Mac can
declare it. Try it before draining: a draining host takes no new tasks.

### When the disk is nearly full

A VM's disk grows on the host as its guest writes. On a full volume the guest's writes fail,
Linux remounts its filesystem read-only, and its job hangs in whatever step writes next. So
the agent drains by itself while any volume it keeps VMs, warm VMs' slots or job caches on has
less free than `min_free_disk`, and takes work again by itself once every one has
`resume_free_disk`. Each is a share of the volume, such as `"5%"`, or a size, such as
`"50GB"`. By default a host drains under 5% free and takes work again at 7.5%; setting only
`min_free_disk` resumes at half as much again. `mcc resume` does not undo it: freeing space
does. `mcc check` and `mcc status` say when a host is draining for this.

What already runs goes on. While it does, the agent asks each VM every 30 seconds to write a
file, and a job whose VM answers that its filesystem is read-only is ended as failed, saying
so, instead of hanging until GitHub gives up on it.

## Debugging, and running a build of your own

When a runner exits before it takes a job, the failure says what the runner said last
("runner exited with code 1 before taking a job; it said: ..."), in the agent's log, in
`mcc status` and in the dashboard.

For everything, turn on debug logging. In the host's policy:

```json
"log_level": "debug"
```

The agent then logs each line a runner prints before it takes a job, among much else. `mcc run
-v` does the same for one run. With the nix-darwin module, set
`services.mcc-agent.policy.log_level = "debug"`.

### Why a job was slow to start

When a runner takes its job, the agent logs how long each stage on the way took, in
milliseconds:

```json
{"msg":"runner took a job","assignment":"...","total_ms":21400,
 "stage_ms":{"shares":230,"clone":70,"boot":9800,"runner_copy":300,"nix_setup":700,"runner_connect":6100,"job_wait":4200}}
```

| Stage | What the job waited for |
| --- | --- |
| `prepare` | Checking that the image is on the host. Long only when it had to be fetched |
| `shares` | The job's cache and the copy of the host's Nix database |
| `clone`, `boot` | A VM of its own, cloned from the image, and its start until it takes commands. `mount` follows in a Linux guest: its own upgrades turned off, and the host's shares mounted |
| `runner_copy` | Copying the host's runner into the guest. Short when the image has the same runner already, which is then used as it is |
| `nix_setup` | Pointing the guest's Nix at the host's store and the job's cache |
| `runner_connect` | The runner starting and opening its session with GitHub |
| `job_wait` | The runner listening, until GitHub hands it the job |

The control plane keeps the same stages with the assignment's events, beside the times at
which it made the assignment, sent it, and heard of the job being taken:

```bash
curl -H "Authorization: Bearer $MCC_API_TOKEN" https://api.mycompute.cloud/api/v1/assignments/$ASSIGNMENT/events
```

Before `assignment.pending` comes GitHub's own delay in telling the control plane of the job,
and between `pending` and `sent` the making of the runner's registration with GitHub.

To try a build of your own, the service does not have to be stopped. The agent that is
running will become it:

```bash
mcc use ./mcc --debug
```

It finishes what it has, as for an upgrade, and then replaces itself with that build: same
service, same log file, nothing to restart and nothing for macOS to ask permission for.
`mcc check` says when a build that is not the installed one is running.

```bash
mcc use --installed
```

goes back. So does the next update that changes the installed agent.

## Local policy

Nothing outside the host can change its policy: not the API, not `mcc` signed in from another
machine, not an MCP client. Whoever can write the policy file decides what the host accepts.

The control plane cannot override these. A `start` that breaks the policy is answered with a
`failed` status and the reason. `mcc policy` prints the effective policy.

The agent tells the control plane what its policy is each time it connects, with every
default filled in, and again whenever its owner changes it (below), so what it last said is
what is in force. The control plane uses the report for two things and can do nothing else
with it:

- **Not sending what would be refused.** A job goes only to a host whose policy takes its
  image, its kind of work and, for a runner, the repository or organization it registers
  with. Work that no host of its pool takes waits, and `mcc status` says which host refuses
  it and why (`demand_refused_by_policy`).
- **Showing it.** `mcc host show HOST` prints what each host accepts, from any machine
  signed in to the account.

The report leaves out paths on the host (`cache_dir`, `xcode`) and the commands and
environment of declared tasks; of those the control plane learns only that a cache exists
and the tasks' names. The agent still checks every `start` itself: a control plane that
ignored the report would only be refused.

| Field | Default | Meaning |
|---|---|---|
| `max_vms` | 2 | Concurrent VMs of any kind. Of those, at most two can be macOS guests, which is Apple's rule; Linux guests are limited only by this number. With `vm_admit` `compute`, no limit unless set. |
| `vm_admit` | `slots` | `slots` takes up to `max_vms` VMs, whatever each does. `compute` takes VMs while the machine has the memory and CPU for them, so that large and small ones share it; see [VMs by the compute they need](#vms-by-the-compute-they-need) |
| `keep_room_for_vms` | 1 | With `vm_admit` `compute`: how many VMs of the host's own size work on the host itself always leaves room for |
| `allowed_images` | any image of the account | Glob patterns on image sources, for example `ghcr.io/cirruslabs/*`. A trailing `*` matches the rest of the source. A source that names something on the host itself, a Tart VM by its name or an image directory by its path, runs only when a pattern here matches it; the agent's own VMs (`mcc-…`) and anything under `cache_dir` are never images. |
| `excluded_images` | none | Patterns of the same kind for images this host never runs, even ones `allowed_images` matches |
| `allowed_github_urls` | any | Repository or organization URLs a runner may register with; read from the just-in-time config. An entry ending in `/*`, such as `https://github.com/you/*`, takes every repository of that account, and the account itself |
| `cpus`, `memory_mb` | an equal share | Per VM. By default the host divided by `max_vms`, and never more than half; where nothing limits the VMs, 4 CPUs and 8192 MB, or half of a smaller host. A pool may ask for [another size](operations.md#the-size-of-a-pools-vms). |
| `active_hours` | always | Local time window such as `22:00-07:00`; outside it the host reports no capacity |
| `stay_awake` | true | Holds `caffeinate -i` while any VM runs. Mac hosts only. |
| `isolate_network` | true | Internet-only VM networking through Tart's Softnet, when available. Not available on Linux hosts yet. |
| `require_network_isolation` | false | Refuse VMs rather than fall back to shared networking |
| `shared_runner` | true | Keep a current Actions runner on the host and share it into each VM |
| `image_refresh_hours` | 24 | Re-pull images this often; 0 disables |
| `disk_gb` | the image's size | Disk size of each VM. A disk can grow but not shrink, so a value below the image's is ignored. The space is only used as a job fills it. |
| `xcode` | none | Path of an Xcode.app on this host to copy into macOS images; see below. Mac hosts only. |
| `xcode_metal_toolchain` | true | With `xcode`, also install Apple's Metal Toolchain in those images; see below |
| `preload_images` | none | Container images to pull into Linux images on this host; see below |
| `cache_dir` | none | Host directory where jobs keep downloads between runs; see below |
| `cache_scope` | `runner` | Who shares a cache: `runner` or `host` |
| `cache_max_gb` | no limit | Above this, the least recently used caches are deleted |
| `retention` | see [Retention](#retention) | How long what work leaves on the host (build output in caches, slots, VMs) is kept once nothing uses it |
| `min_free_disk` | `5%` | Free space, as a share of the volume or a size such as `"50GB"`, below which the host takes no new work; see [When the disk is nearly full](#when-the-disk-is-nearly-full) |
| `resume_free_disk` | 1.5 × `min_free_disk` | Free space at which it takes work again |
| `share_nix_store` | `false` | Share this host's Nix store with each job's VM, read-only; see [Nix](#nix) |
| `warm_vms` | `max_vms` | The most VMs this host keeps booted and waiting for its pools, over all images, of which at most two of a macOS image; 0 for none. See [Warm VMs](#warm-vms). Mac hosts only. |
| `host_tasks` | off | Lets work run on the host itself, without a VM; see [below](#jobs-on-the-host-itself) |
| `tasks` | none | Commands the control plane may ask this host to run, by name; see [below](#tasks) |
| `allowed_workloads` | `["github-runner"]` | The kinds of work this host takes besides its declared tasks. Add `"script"` to let callers run their own shell scripts in its VMs; see [below](#scripts-in-vms). An empty list, `[]`, takes [declared tasks only](#a-host-that-takes-tasks-only) |
| `script_timeout_seconds` | 3600 | The longest a script may run. A request can ask for less, not more |
| `log_level` | `info` | `debug` logs everything; see [above](#debugging-and-running-a-build-of-your-own) |
| `upgrade_wait_minutes` | 360 | How long running work may hold back a switch to a newer agent that has been installed; 0 for as long as it takes. See [above](#upgrading-and-draining-a-host) |
| `task_output` | 64 MB a run, 1 GB in all, 7 days | How much of what tasks print is kept on this host; see [below](#task-output) |

### Changing the policy

Edit the policy file and save it; nothing needs restarting. The agent looks at its policy
files every five seconds, and when one changes it reads them again:

- Most of the policy takes effect at once: how many VMs and how big (`max_vms`, `vm_admit`,
  `keep_room_for_vms`, `cpus`, `memory_mb`, `disk_gb`), which images, repositories, workloads and tasks it takes,
  `active_hours`, `host_tasks.max`, `admit`, `cpu_overcommit` and `memory_reserve_mb`, `warm_vms`, network isolation, disk and retention
  settings, `log_level`, and `tailnet` other than `tailscale`. Work already running keeps what it was started with; the next VM is
  made by the new policy. Each control plane is told the new policy and what the host will
  take under it, and warm VMs of the old size are replaced.
- What the agent sets up when it starts waits for a fresh agent: `cache_dir`, `cache_scope`,
  `cache_max_gb`, `share_nix_store`, `xcode`, `xcode_metal_toolchain`, `preload_images`,
  `shared_runner`, the rest of `host_tasks`, `task_output` other than `upload`,
  `upgrade_wait_minutes`, `tailnet.tailscale`, and declaring the first task or allowing scripts on a host that had
  neither (output is kept only from then). The agent keeps the old values of these, logs which
  changed, and switches to a fresh copy of itself once it is idle, as for an upgrade.
- A policy that cannot be read, or that is not valid, is not used: the agent logs why and keeps
  the one it has until the file is fixed.

`mcc policy` prints what the file says now, which is what the agent runs under a few seconds
after it changed.

### A host that takes tasks only

To give a host to your [tasks](#tasks) and keep everything else off it, say an empty list of
workloads and declare the tasks it is for:

```json
"allowed_workloads": [],
"tasks": {
  "nightly": { "command": ["/usr/local/bin/nightly"] }
}
```

It then takes no GitHub Actions jobs, in VMs or on the host itself, and no scripts; only the
tasks it declares. Leaving `allowed_workloads` out is not the same: that is the default,
GitHub runners only. `mcc policy check` and `mcc check` say "No GitHub Actions jobs." for
such a policy, and `mcc check` warns when it declares no tasks either, since the host would
then take no work at all. `host_tasks.github_runner` cannot be set with it.

The agent reports the empty list, and the control plane reads it as it is meant: the host
can stay in a pool that runs GitHub Actions jobs, and is given none of them and no warm VMs
for them, only the pool's tasks. `mcc host show HOST` says "declared tasks only". The agent
still refuses a GitHub job sent to it by a control plane that ignored the report. To take GitHub
jobs again, remove the line, or list `"github-runner"`.

`"max_vms": 0` is not a way to say this: it keeps every VM off the host, tasks in VMs
included, and still lets GitHub jobs run on the host itself where `host_tasks` allows them.

## Xcode from the host

Images that anyone may download cannot contain Xcode, because Apple's licence does not allow
passing it on. With `"xcode": "/Applications/Xcode.app"` the agent adds your own copy instead:
when it prepares an image, it boots the image once, copies that Xcode onto the VM's disk,
selects it, accepts the licence, runs Xcode's first-launch setup, installs the Metal
Toolchain, and shuts the VM down. Jobs clone the result, so they pay nothing for it.

- It takes a few minutes per image, and again when the image or the host's Xcode changes. The
  host is not ready for the pool until it is done.
- The VM's disk is grown by Xcode's size plus 5 GB, and 2 GB more for the Metal Toolchain.
- The Metal Toolchain, which compiles Metal shaders (`xcrun metal`), is a separate download
  since Xcode 26, and may not be passed on either. The agent downloads it in the VM with
  `xcodebuild -downloadComponent MetalToolchain` (about 840 MB, matched to that Xcode) and
  waits until `xcrun -sdk macosx metal --version` runs, so a job finds the compiler
  without downloading it. If it cannot, the image is not prepared and the agent logs why. A
  host whose jobs never compile shaders can leave it out with
  `"xcode_metal_toolchain": false`; turning it on or off prepares the image again.
- Simulator runtimes are not copied. A job that needs one downloads it with
  `xcodebuild -downloadPlatform iOS`.
- The image must allow `sudo` without a password, as ours and Cirrus Labs' do, and its macOS
  must be new enough for that Xcode.
- If the path is wrong or the copy fails, the image is not prepared and the agent logs why.

## Linux guests

A Mac host runs Linux VMs as well as macOS ones, with the same isolation: one fresh VM per job.
A pool whose image has `"platform": "linux"` gets them. They are arm64, like the host, so a
job's own container images must be built for arm64.

Linux guests are not subject to Apple's limit of two, so raise `max_vms` to run more at once;
each VM then gets a smaller share of the host unless you set `cpus` and `memory_mb`.

The image needs the Tart guest agent, `sudo` without a password, and Docker if jobs use
`container:` or `services:`. Ours is `ghcr.io/my-compute-cloud/ubuntu-runner`.

When a Linux guest boots, the agent stops and masks its own upgrades (`apt-daily*` and
`unattended-upgrades`). A guest lives for one job, so its packages are the image's to keep
current; and Ubuntu's upgrades start a few minutes after boot, when an upgrade of systemd
restarts nearly every service, the Tart guest agent among them, which kills the job with it.

Should something in a guest restart the Tart guest agent anyway, `tart exec` never returns for
the command it was running, although the command is gone. So while a command runs the agent
asks the guest once a minute, in a session of its own, whether it is still there, and when the
guest says twice that it is not, ends the work as failed ("the command stopped running in the
VM, but its session never ended") and deletes the VM, instead of holding its slot for ever.

### Container images that are already there

A job that starts `mysql:8.4` as a service normally pulls it first, every time, because its VM
is new. With

```json
{ "preload_images": ["mysql:8.4", "redis:8"] }
```

the agent pulls those into its copy of each Linux image once, when it prepares the image, and
again at every refresh so that the tags stay current. Jobs clone that copy, so their containers
start without a pull. It needs Docker in the image. An image a workflow builds anew for each
run cannot be preloaded; only its unchanged layers would help, and those are not shared yet.

## Linux hosts

On a Linux machine the agent starts Linux VMs with QEMU and KVM, for jobs of the machine's
own architecture: x86_64 or arm64. Each job gets a fresh VM, as on a Mac. Containers are not
used as the boundary between jobs.

### What the host needs

- Hardware virtualization, and the user that runs `mcc` in the `kvm` group (`/dev/kvm`).
- QEMU for the host's architecture, `qemu-img`, `virtiofsd`, an SSH client, `mke2fs` and
  `debugfs`, and `newuidmap`. On arm64 also the UEFI firmware. On Ubuntu 24.04:

  ```bash
  sudo apt-get install qemu-system-x86 qemu-utils virtiofsd openssh-client e2fsprogs uidmap
  ```

  with `qemu-system-arm qemu-efi-aarch64` in place of `qemu-system-x86` on arm64, and

  ```bash
  sudo usermod -aG kvm "$USER"
  ```

- No root. The agent, QEMU and `virtiofsd` all run as the user that runs `mcc`.

`mcc run` logs what is missing when it starts.

### As a service

The release archives for Linux and the install script include a systemd unit,
[`mcc.service`](../agent/packaging/mcc.service). It runs the agent as an unprivileged user
`mcc` whose home, `/var/lib/mcc`, holds the key, state, images and job cache:

```bash
sudo useradd --system --create-home --home-dir /var/lib/mcc --shell /usr/sbin/nologin mcc
```

```bash
sudo install -m 644 /usr/local/share/mcc/mcc.service /etc/systemd/system/mcc.service
```

```bash
sudo -u mcc env MCC_HOME=/var/lib/mcc mcc enroll --server https://<control plane> <token>
```

```bash
sudo systemctl enable --now mcc
```

The unit expects `mcc` in `/usr/local/bin` and does not start until the host is enrolled. It
adds the `kvm` group itself, so the user needs no other setup. Logs are in
`journalctl -u mcc`, and a `policy.json` goes in `/var/lib/mcc`. Stopping the service stops
and deletes its VMs. There is no deb or NixOS module yet.

### Images

A Linux host cannot use an image made for Tart. Its images are OCI artifacts that hold a qcow2
disk, built from the same configuration by the
[images repository](https://github.com/my-compute-cloud/images) (`scripts/build-kvm.sh`, or
`KVM_OUT` with `scripts/build.sh` on a Mac) and published with `scripts/push-kvm.sh`. A tag
can cover both architectures; the host takes the disk for its own. Only images that can be
pulled without a login are supported so far.

A pool may hold both Mac and Linux hosts. Its image then names the Tart image as `source`
and the KVM image under `host_sources.linux`, and the control plane sends each host the one
for its system (see [operations](operations.md)). `allowed_images` and `excluded_images` are checked against the
source the host is sent.

A pool's image source may also be the full path of a directory on the host that holds
`disk.qcow2` and `config.json`, which is what the build leaves: an image built on the host
needs no registry. The host's policy must name such a path in `allowed_images`: with none
listed, only images from a registry run.

What an image must have: a user for jobs with `sudo` without a password, an SSH server, the
`mcc-guest-access` service that the images repository installs (it lets in the key the host
makes for each VM, and only that key), and Docker if jobs use `container:` or `services:`.

### What differs from a Mac host

| | Mac host | Linux host |
|---|---|---|
| Guests | macOS and Linux, arm64 | Linux, of the host's architecture |
| Limit | Two macOS guests; Linux guests up to `max_vms` | `max_vms` |
| `xcode`, `xcode_metal_toolchain` | Copies the host's Xcode, and the Metal Toolchain, into macOS images | Ignored |
| `preload_images`, `cache_dir`, `disk_gb` | As described here | The same |
| `stay_awake` | Holds off sleep | Does nothing |
| Network isolation | Tart's Softnet, when set up | Not available yet: see below |

A job's cache is shared through `virtiofsd`. What a job writes there belongs, on the host,
to the user that runs `mcc`. In the VM it is the job's user's; a process running as some other
user, as in some containers, may not be able to write to it. The runner reaches the VM as a
read-only disk, not as a directory, so no job can change it for the next.

**Network.** A VM reaches the internet through QEMU's user-mode network. It can also reach
the host's local network and services that listen on the host's loopback address, such as a
database you run for development. There is no setting that stops this yet, so
`isolate_network` has no effect on a Linux host, and with `require_network_isolation` the
host refuses jobs. Do not run jobs you do not trust on a Linux host whose local services
trust their network.

**Memory for shared caches.** With `cache_dir` set, a VM's memory is shared with `virtiofsd`.
If the host has enough free huge pages reserved (`vm.nr_hugepages`), the agent uses them.
That is optional on real hardware and required where the host is itself a VM.

## Job caches

A job's VM is deleted when the job ends, and its downloads with it. With `cache_dir` set, each
job gets one subdirectory of it as a writable share, and the entry command sets `MCC_CACHE_DIR`
to it. What uses it is up to the image: ours points the download caches of npm, Yarn, pip, uv,
Go modules, NuGet and Homebrew there, in `/etc/mcc/job-env`, which the entry command reads if
the image has it. Rust, git checkouts and GitHub's cache service are the agent's own doing, in
any image: see [Rust](#rust), [Git checkouts](#git-checkouts) and
[GitHub Actions' cache](#github-actions-cache). A declared
task gets a cache only if its policy gives it one: see [A cache for a task](#a-cache-for-a-task).

This is the one way a job can leave something for a later job, so decide who shares:

- `cache_scope: "runner"` (the default) keeps one cache per repository or organization that
  runners register with. Runners for a personal account register per repository; runners for
  an organization register with the organization, so all its repositories share one.
- `cache_scope: "host"` gives every job on the host the same cache. Only for hosts where you
  trust every job.

Within a scope, any job can write what a later job reads, including a job for a pull request
from a fork. Leave `cache_dir` unset on hosts that run code from people you do not trust.

On a Mac a job is given a clone of its cache, not the cache itself, so that a VM can be booted
before anyone knows whose job it will run (see [Warm VMs](#warm-vms)). The clone takes no time
and no room on the disk, whatever the cache's size. When the job ends, what it added or changed
is put back into the cache. What it deleted is not deleted: another job of the same repository
may be running with its own copy. Two jobs at once no longer see what the other writes until it
has ended.

Caches are plain directories under `cache_dir/data`; deleting one only costs the next job its
downloads. Between jobs the agent trims what builds left in each by when it was last used (see
[Retention](#retention)). With `cache_max_gb`, it also deletes whole caches, least recently used
first, when the total passes the limit, and never one a running job or task is using.

### Rust

Wherever work has a cache (a job in a VM, a job on the host, a task with a cache), the entry
command sets these before the work starts. Nothing is needed in the image.

| Variable | Value | What it does |
|---|---|---|
| `MCC_CARGO_HOME` | `$MCC_CACHE_DIR/cargo` | Holds `registry/` and `git/`: the crates cargo downloads. In a VM they are linked into cargo's home; see below |
| `SCCACHE_DIR` | `$MCC_CACHE_DIR/sccache` | Where sccache keeps what it compiled, when it uses its local disk. Left alone if already set |
| `MCC_CARGO_TARGET_DIR` | `$MCC_CACHE_DIR/cargo-target/<system>-<architecture>`, such as `darwin-arm64` | A directory a build may use as `CARGO_TARGET_DIR`. Only named, never used unasked |

`CARGO_HOME`, `CARGO_TARGET_DIR` and `RUSTC_WRAPPER` are never set. A job without Rust gets
three empty directories in its cache and nothing else.

**Downloads.** Cargo has no setting for its registry and git directories alone, and
`CARGO_HOME` also holds `bin`, where rustup and `cargo install` put programs, and your
`config.toml`. So in a VM, whose home goes with it, the agent links `registry` and `git` in
cargo's home (`$CARGO_HOME` if the image set it, else `~/.cargo`) to the two in the cache,
unless the image already has them. On the host nothing is linked: the account's own `~/.cargo`
is yours, and it already keeps its downloads between runs. A task or job on the host that
wants the cache's copies, to share them with VM jobs, links them itself or sets
`CARGO_HOME="$MCC_CARGO_HOME"`.

In a Linux VM, what cargo unpacks from those downloads (`registry/src`, `git/checkouts`) stays
on the VM's own disk: the agent mounts a directory of the guest's over each of the two in the
cache. The archives (`registry/cache`), the index and git's databases are still shared. On a
Mac, every file a VM has looked at on a share holds one of the host's vnodes (263168 in all)
until the VM forgets it, and a large build's unpacked sources are tens of thousands of files;
with two VMs building at once, the host ran out, and cargo and rustc in the VMs failed with
"Too many open files in system". For the same reason each Linux VM on a Mac is made to forget
the files it has seen on its shares once it holds more than a fifth of the host's vnodes (and
never fewer than 50000): about 200000 once the nix-darwin module has raised them, 52633 with
macOS's own limit.

**Compiled crates.** There are two ways to keep them, and the agent provides the place for
both because neither is right for every build:

- *A shared target directory.* Cargo reuses what an earlier run built of crates from the
  registry and from git. It builds workspace members and path dependencies again in a new
  checkout, because it goes by their files' times. It also moves a build's output: a workflow
  that runs `target/debug/app` or copies `target/release/app` would no longer find it. So
  this is yours to turn on, where you know the build:

  ```yaml
  - run: |
      if [ -n "${MCC_CARGO_TARGET_DIR:-}" ]; then
        echo "CARGO_TARGET_DIR=$MCC_CARGO_TARGET_DIR" >> "$GITHUB_ENV"
        # For steps that name target/... themselves:
        mkdir -p "$MCC_CARGO_TARGET_DIR"
        [ -e target ] || ln -s "$MCC_CARGO_TARGET_DIR" target
      fi
  ```

  The directory is per system and architecture, because what cargo builds for the machine it
  runs on has the same name on a Linux guest as on a Mac. Cargo never deletes what it built
  before, so the agent does: a crate no build has used for 7 days goes once a cache has 1 GB
  of such crates (see [Retention](#retention)).
- *sccache's local disk.* It keeps each crate's compiled output by what went into it, so it
  also covers the crates of a new checkout, and a build's output stays in `target/`. It only
  works with incremental compilation off (`CARGO_INCREMENTAL=0`), and sccache's documentation
  says a hit needs the same absolute paths: the same checkout path and the same cargo home.
  `SCCACHE_DIR` is set for you because it changes nothing unless a build runs sccache with no
  other store. A workflow that sets `RUSTC_WRAPPER: sccache` with a store of its own keeps
  using that store. With `SCCACHE_GHA_ENABLED`, GitHub's cache, that store is the host's
  disk as well: see [GitHub Actions' cache](#github-actions-cache).

Different compilers, targets, profiles and flags can use one directory of either kind: each
tool keeps their output apart, so a mismatch costs room and a rebuild, not a wrong build.

On a Mac a job's cache is a clone that is put back when the job ends
([above](#job-caches)), and that holds for these directories too. Two builds at once do not
wait for each other on cargo's lock, since each has its own copy, and neither sees what the
other compiled until it has ended. When both end, the files of each are kept, the newer where
they share a name. For downloads and for sccache that is safe: their files are named by what
they hold. A shared target directory can end up with one job's final binary beside the
other's record of it, which costs the next build a rebuild of that crate.

### Git checkouts

A new VM has no checkout, so a stock `actions/checkout` downloads the whole tree of the commit
it checks out, every job: for a repository with large assets, hundreds of megabytes and a
minute or two. With a cache, a job's checkout downloads only the objects no earlier job had.
Nothing is needed in the workflow or the image, only git 2.31 or later in the job.

The cache holds one store of git objects, `$MCC_CACHE_DIR/git/objects.git`, for every
repository that shares the cache: objects are named by what they hold, so one repository's
cannot be mistaken for another's. Before the runner starts, the entry command:

- sets `GIT_ALTERNATE_OBJECT_DIRECTORIES` to the store's objects, so that every repository the
  job's git touches has them as well as its own;
- sets `core.alternateRefsCommand`, through `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>` and
  `GIT_CONFIG_VALUE_<n>` (after any the job's environment already has), to a script that
  lists the commits the store holds. Git tells GitHub it has those commits, and GitHub leaves
  out what they hold;
- sets `init.templateDir`, the same way, to a copy of git's template that also has
  `objects/info/alternates` naming the store. Every repository git makes in the job (`git
  init`, `git clone`, so every `actions/checkout`) names the store in its own files, so
  what reads it without git's environment finds the borrowed objects too: libgit2 reads only
  that file, and Nix (a flake's `git+file` inputs, as `nix build` in a checkout reads them)
  and cargo use libgit2;
- puts a `git` of its own first in `PATH` (`.mcc-git-bin/git`), which runs the real one with
  the same arguments, and runs a fetch of depth 1 a second time if the listed commits made it
  fail (below).

When the runner has exited, the entry command looks for repositories in the runner's work
folder, `_work` (not in `_actions`, `_temp` or `_tool`), and for each:

- copies into the store the objects the checkout has itself, as pack files; what it borrowed
  from the store is there already;
- records the commit it has checked out, a few for each repository. A checkout of depth 1,
  `actions/checkout`'s default, has the commit's tree but none of its history. Its commit
  is offered to a later fetch only if that fetch is also of depth 1: a server takes a commit
  as meaning its whole history, and a fetch that takes history and is offered such a commit
  would leave the history out, succeed, and leave the repository broken. The script tells by
  the arguments of the git that runs it (`--depth=1`). A checkout with history
  (`fetch-depth: 0`) is offered to every fetch.

A fetch of depth 1 can be misled too, when the commit it wants is itself in the history of
one it offers: GitHub then leaves that commit out, and the fetch fails with "remote did not
send all necessary objects". That is so for a push to the default branch after a pull request's
job, whose test merge has the branch's tip as a parent, and for a job of an older commit run
again. So a commit from a shallow checkout is not offered to a fetch that names one of its
parents by hash. Where that cannot be told beforehand (a commit further back, or a branch or
tag), the `git` in front fetches again offering nothing, downloads the whole tree, and says so
in the job's log: "The fetch failed with commits from the job's cache; fetching again without
them." A git that a job runs from elsewhere, such as a Nix shell's or by its full path, is
offered only commits with their history, so it downloads more and does not fail.

No credentials are involved: each job's own fetch downloads, with its own token. A partial
clone (`filter:`) is not copied. Jobs on the host itself get the same, with the host's git.

What to know:

- **A repository's `.git` copied somewhere else**, such as into a Docker build context, and
  read there cannot read objects that are only in the store, and neither can a repository
  made with `GIT_TEMPLATE_DIR` or `--template` (which replace the template) and read
  without the job's environment. Run `git repack -a -d` in the repository first: it copies
  what it borrowed into the repository's own objects. Steps of a
  [container job](https://docs.github.com/en/actions/using-jobs/running-jobs-in-a-container)
  do not get the variables and check out as before.
- **The store only grows.** Each job that downloaded something adds a pack file. Nothing
  trims the store but `cache_max_gb`, which deletes a repository's whole cache when it is the
  least recently used. Retention leaves it whole: a checkout a task keeps between runs borrows
  objects from it and would be broken without them. On a Mac, deleting packs from inside a job
  would not help: what a job deletes in its clone of the cache is not deleted from the cache.
- **The first job** downloads as before, and the time to copy its objects into the store comes
  after it, while its VM still holds a slot: a few seconds for a few hundred megabytes.
- Two jobs at once on a Mac do not see what the other adds until it has ended, as for every
  other part of the cache.

### GitHub Actions' cache

`actions/cache`, the `cache:` option of the `setup-*` actions, `Swatinem/rust-cache` and
sccache with `SCCACHE_GHA_ENABLED` all keep their caches in GitHub's cache service. Each restore downloads from GitHub's storage and each save uploads to it, at
the speed of the host's connection. With a cache, a job's restores and saves go to the host's
disk instead, in `$MCC_CACHE_DIR/actions-cache`, and the workflow is the one it would be on
GitHub's runners.

Before the runner starts, the entry command starts a small server for GitHub's cache service
(version 2, the one github.com uses), on 127.0.0.1 in the job's VM, run by the runner's own
Node. It puts a wrapper in the place of each of the runner's Node programs (`externals/node*/
bin/node`, which moves to `node.mcc` beside it). The runner gives each JavaScript action the
cache service's address in `ACTIONS_RESULTS_URL`, just before it starts Node and over anything
the job's environment says, which is why it is Node that is wrapped. The wrapper gives the
action the server's address instead, and records GitHub's. Actions that pass the address on,
as sccache's does, pass on the server's. Everything else reaches Node as the runner gave it,
inputs with hyphens in their names (`INPUT_PYTHON-VERSION`) among them: the wrapper runs in
`bash -p`, as dash, Ubuntu's `/bin/sh`, drops such variables, and `-p` keeps a job's
`BASH_ENV` from running in it. The wrapper of Alpine's Node, which runs in Alpine containers
where there is no bash, runs in their `/bin/sh`, BusyBox's, which keeps them.

The server:

- saves and restores entries as GitHub does: by key and version, a restore key matching the
  newest entry its key begins, a save of an entry already there refused, and each entry in
  the scope the job's token names. A job reads its own branch's entries first, then those of
  the branches GitHub lets it read (a pull request's base, the default branch), and writes
  only its own. An entry not restored for a week is removed;
- asks GitHub for what it does not have, so the first job on a host still restores what
  GitHub's cache holds. It saves only to the host;
- passes everything else to GitHub as it was: artifacts, and the parts of the service it
  does not serve.

What to know:

- **GitHub's cache is not written to.** A job on GitHub's own runners does not see what jobs
  on this host saved, and the 10 GB limit of a repository's cache on GitHub does not apply
  here. `cache_max_gb` does, for the whole of a repository's cache.
- **What a job saves on a Mac** reaches the cache when it ends, as for every other part of the
  cache, and what the server removes in a job's clone is not removed from the cache. The agent
  removes it instead, between jobs, by the same rule: an entry no job has read for 7 days (see
  [Retention](#retention)).
- **Docker's `type=gha` cache** stays on GitHub's. BuildKit runs in a container of its own,
  where the server's address, 127.0.0.1, is not the VM, so the `docker/*` actions are given
  GitHub's address as before.
- Steps of a [container
  job](https://docs.github.com/en/actions/using-jobs/running-jobs-in-a-container) and
  container actions use GitHub's cache as before.
- The server's log is `~/.mcc-actions-cache/log` in the VM (the job's directory on the host,
  for jobs on the host itself).

## Nix

A job that builds with Nix starts in a new VM with an empty store of its own, and would fetch
or build everything again. Two things spare it that. Both apply to images that have Nix, such
as ours, and need nothing in the workflow.

**The job's cache keeps what jobs use.** With `cache_dir` set, Nix in the VM writes each
thing it builds into `nix/` in the job's cache as soon as it is built, and takes from there
what an earlier job of the same repository had. A job that fails late still leaves what it
finished. On a Mac that is the job's clone of the cache, which is put back when the job ends. When a job ends, everything else it added to its store is written there too: the
sources it fetched, and what it copied from the host's store or downloaded. A job whose VM
is stopped before it ends leaves only what it built.

- The cache holds a second copy of what a repository's jobs take from the host's store:
  about 13 GB for a job that builds a whole system. A path no job has used for 14 days is
  deleted; `cache_max_gb` still bounds all caches together.
- A path keeps the signatures it came with. So a path from `cache.nixos.org` is still
  known as such in a later job that takes it from the cache, and a step that publishes
  what a job built can tell it from what the job built itself.
- Writing it takes time after the job has ended, during which its VM still holds a slot:
  about two minutes for those 13 GB the first time, seconds once the cache has them.

Who shares a cache is who shares these builds, and nothing in it is signed, so
the warning under [Job caches](#job-caches) holds here with more weight: a job can leave a
build for a later one to run.

**The host's own store, read-only.** With `"share_nix_store": true`, each VM is given the
host's `/nix/store` as a share it cannot write to, and Nix in the VM copies from it what the
host already has instead of downloading or building it. A host that has built its own system
gives a job building the same system nearly all of it. The job still has its own store; it
never uses the host's in place, and cannot change it.

- Every job on the host can read everything in the host's store. Do not turn it on where the
  store holds what a job should not see.
- The agent needs `sqlite3` on the host (macOS has it) to give each job a consistent copy of
  the store's database, made when the job starts.
- It relies on Nix's `read-only-local-store` feature, which Nix calls experimental. If the
  Nix in an image refuses it, the job runs as if the setting were off.

Nix tries the cache first, then the host's store, then the caches the image or the workflow
configured. The cache comes first because a path in it is one file, while the host's store
is read file by file through the share. Copying a system of 13 GiB into a new VM took 94
seconds from the host's store and 25 from the cache; the source of nixpkgs, some ninety
thousand small files, took 44 seconds and 6. So the host's store serves the first job that
needs a path, and the cache every job after it.

An image without Nix, where a workflow installs it, gets the same from `MCC_NIX_CONFIG`: the
entry command leaves the settings there, and a step can add them after installing:

```yaml
- run: |
    if [ -n "${MCC_NIX_CONFIG:-}" ]; then
      # Determinate Nix reads added settings from nix.custom.conf; upstream Nix from nix.conf.
      if [ -x /usr/local/bin/determinate-nixd ]; then
        printf '%s\n' "$MCC_NIX_CONFIG" | sudo tee -a /etc/nix/nix.custom.conf
        sudo launchctl kickstart -k system/systems.determinate.nix-daemon
      else
        printf '%s\n' "$MCC_NIX_CONFIG" | sudo tee -a /etc/nix/nix.conf
        sudo launchctl kickstart -k system/org.nixos.nix-daemon
      fi
    fi
```

## Warm VMs

Booting a VM takes about fifteen seconds of each job's time, and copying the runner into it
about five more. An image can have VMs booted and waiting instead: `mcc image set-warm IMAGE N`
(see [operations.md](operations.md)) asks for N of it in all, and the control plane shares them
out among the hosts of the pools that use it, at most as many on each as its owner's `warm_vms`
allows, and at most two of a macOS image, Apple's limit. Every pool of the image shares them.
An image whose one pool has two hosts asking for one, where one host allows one and the other
`"warm_vms": 0`, keeps one on the first. A job given to a host with one starts in it at once,
and the control plane gives jobs to hosts with a warm VM of their image first.

A warm VM is tied to no repository. Everything a job of any repository would get is given when
it boots: the runner, copied into the guest at once, and the host's Nix store with
`share_nix_store`. It is also given an empty directory of its own on the host, its slot, which
it can write. When a job arrives, the runner is registered for the job's repository then, as
for any VM, and the agent puts what is the job's alone into the slot: a clone of the job's cache
and a copy of the host's Nix database. The guest sees them at once. A VM booted for a job that
found no warm VM gets the same slot, filled as soon as it has booted.

- **Each waiting VM holds one of `max_vms`, and its memory.** Apple allows two macOS VMs at
  once whatever they are doing. A job that needs a VM when every one is a warm VM it cannot
  use (another image, say) has one of them stopped to make room, which costs it a few seconds.
- **When it is taken, another is booted** once there is room again: when a job ends.
- **None are kept** while the host drains, outside its active hours, or when its owner sets
  `"warm_vms": 0`. A host enrolled in several clouds keeps no more than `warm_vms` for all of
  them together. One booted from an image that has since been refreshed, or with a runner
  that has since been replaced, is stopped and booted again.
- **Mac hosts only, with macOS or Linux guests.** A Linux guest's shares are mounted when it
  boots, the slot among them, and it sees what is put in the slot later as a macOS guest does.
  Its warm VMs are not bound by Apple's two, only by `max_vms`, `warm_vms` and the host's slots.
- Slots are kept in `cache_dir/slots`, beside the caches they are given clones of: a clone
  cannot leave its volume. Without `cache_dir`, in the agent's state directory.

## Jobs on the host itself

A VM for every job costs a boot and starts from nothing. Where you trust the work and the
machine's own state is the point (a warm checkout, installed toolchains, a GPU), a pool can
run its jobs on the host itself instead: create it with `"isolation": "host"` and no image.
A host only takes such work if its policy says so:

```json
"allowed_github_urls": ["https://github.com/your-org"],
"host_tasks": {
  "enabled": true,
  "github_runner": true,
  "user": "mcc-job",
  "dir": "/Users/mcc-job/work",
  "max": 2,
  "workspace": "fresh"
}
```

| Setting | Default | Meaning |
|---|---|---|
| `enabled` | false | Whether this host runs work without a VM at all |
| `github_runner` | false | Whether GitHub Actions jobs may. A workflow is arbitrary code, so this is its own yes, and it needs `allowed_github_urls`: without a list, nothing is allowed here |
| `user` | none | The account work runs as. The agent enters it with `sudo -n`, so the agent's account must be allowed to run commands as it without a password |
| `allow_same_user` | false | Run work as the agent's own account instead. One of this and `user` must be set |
| `dir` | `work/` in the agent's directory | Where each job gets its directory. Required with `user`, and that account must be able to write to it |
| `admit` | `slots` | `slots` takes up to `max` at once, whatever they are. `compute` takes work while the machine has the CPU and memory it needs; see [below](#work-by-the-compute-it-needs) |
| `max` | 1; with `compute`, no limit | Jobs on the host at once, small [urgent runs](#urgent-runs) aside. Counted apart from `max_vms` |
| `cpu_overcommit` | 1.5 | With `compute`: how much CPU work may be expected to use, as a multiple of the machine's CPUs |
| `memory_reserve_mb` | 8 GB, or a tenth of the memory if that is more | With `compute`: memory kept free of such work |
| `workspace` | `fresh` | `fresh` or `persistent`; see below |

**This is not isolation.** A job on the host can do whatever its account can. Run as the
agent's own account, that includes reading the agent's key, editing this policy and changing
the runner that VM jobs are given, which is why `allow_same_user` has to be said out loud. A
dedicated account with nothing of yours in its reach is the better choice.

What happens to a job:

1. The agent makes `job-<assignment id>` in `dir` and copies the host's current runner into it.
   The runner is still registered for one job only.
2. The runner starts there, with its configuration in its environment (which the runner reads
   and clears), never on its command line. With `cache_dir` set, `MCC_CACHE_DIR` names the
   job's cache, the cache itself and not a clone, with the [Rust](#rust) variables beside it.
   Nothing reads `/etc/mcc/job-env` here: other tools find the cache only if the workflow
   points them at it. A job run as `user` has that account's login environment; one run as the
   agent's account has the agent's `PATH` and `HOME` and nothing else of its environment.
3. When the runner exits, the agent kills whatever the job started that is still in its
   process group, and deletes the directory. With `user`, and no other job running as it, the
   agent also kills everything that account still runs.

What the agent cannot clean up: a process that left the job's group when work runs as the
agent's own account, and anything written outside the job's directory. `fresh` promises a
clean directory, not a clean machine.

`"workspace": "persistent"` keeps the runner's work folder between jobs, in `dir/keep`, one per
repository or organization that runners register with, so the next job finds its checkout and
tool downloads. Two jobs never use one at the same time; a second concurrent job gets its own.
Downloaded actions and temporary files are deleted before and after every job, because the
next job would run a cached action as it found it. The checkout is not: a job can leave a
change there, a git hook for one, for the next job of the same repository. Use it where every
job that shares a workspace is equally trusted, which for a repository that builds pull
requests from forks it is not.

A pool can say how much each of its jobs uses, and that it takes private repositories' jobs
only: [operations.md](operations.md#github-jobs-in-a-host-pool). The second is the control
plane's rule, not this host's: `allowed_github_urls` is what the host itself goes by, so list
only repositories you trust.

There is no network isolation for such work, so a host with `require_network_isolation`
refuses it. `cpus`, `memory_mb` and `disk_gb` do not apply.

### Work by the compute it needs

A number of slots treats a run that compiles for hours and one that edits a text file alike.
With `"admit": "compute"` the host goes by what each needs and what the machine has free:

```json
"host_tasks": { "enabled": true, "user": "mcc-job", "dir": "/Users/mcc-job/work", "admit": "compute" }
```

What a run needs is the CPUs it uses on average and its memory at its peak. The request says
(`needs`, [operations.md](operations.md#running-tasks)); if it does not, `needs` of the task in
this policy does; and otherwise it is taken to be 3 CPUs and 6144 MB. Nothing holds a run to
it, and a run is never stopped for using more. The host takes a run when all of this is so:

- **Memory, a hard limit.** What the machine has available, less `memory_reserve_mb`, less what
  the work already here is still expected to grow by, is enough. A run that has just begun
  holds almost nothing, so the rest of what it needs stays set aside for it. A VM may take all
  the memory it was given, so what it has not taken yet is set aside too. A free VM slot with
  no VM in it is not.
- **CPU, a soft one.** What the runs here use, each counted as what it was expected to need or
  what it has used lately if that is more, with what else the machine does and the new run,
  is at most the machine's CPUs times `cpu_overcommit`. Use is averaged over about five
  minutes, so a burst does not decide by itself.
- The system does not report memory pressure (`warning` or `critical`, macOS only), and the
  host is not draining, for its disk or anything else.
- `max` and the task's `max_concurrent` allow it, where you set them. An old `max` still
  counts: take it out to go by compute alone.

A host with no work at all takes one run whatever it needs, unless memory is under pressure,
so nothing is too large to run at all. The host measures itself every ten seconds and tells the
control plane its room when that changes; it checks again when work arrives, and work it then has no
room for goes back to the queue. VMs are still counted by `max_vms` unless the host takes those by
compute too (below).

### VMs by the compute they need

`max_vms` divides a host into equal parts, so a job that needs 16 GB has nowhere to run and one
that needs 2 GB holds as much as any other. With `"vm_admit": "compute"` there is no such number:

```json
"vm_admit": "compute", "cpus": 6, "memory_mb": 12288
```

`cpus` and `memory_mb` are then the size of a VM whose pool does not say, and a
[pool may say](operations.md#the-size-of-a-pools-vms) any other. The host boots a VM when:

- **Memory, a hard limit.** All of the VM's memory fits in what the machine has available, less
  `host_tasks.memory_reserve_mb` and less what the VMs and runs already here may still take. Swap is on
  the VM's disk and is not counted.
- **CPU, a soft one.** A VM is taken to use half its CPUs, or what it has used lately if that is
  more. Together with the other work here, that is at most the machine's CPUs times
  `host_tasks.cpu_overcommit`. Both settings may be given without `host_tasks.enabled`.
- The system reports no memory pressure, `max_vms` allows it where you set one, and there are
  at most two macOS guests.

A host with no work takes one VM of any size up to all its CPUs and its memory less the reserve. Warm
VMs are stopped when a job needs their room. Until a host says `compute`, it gives no VM larger than
its own size: each slot is counted as that much.

Work on the host itself draws on the same memory and CPUs. A task there may wait for its own CI, which
needs a VM, so such work always leaves room for `keep_room_for_vms` of them. 0 lets it fill the host.

### Urgent runs

A task can be asked for as [urgent](operations.md#running-tasks), when someone waits for its answer.
So that hours of other work do not hold it up, a host that is full still takes a few small ones,
whether it goes by slots or by compute. One that needs at most 1 CPU and 2048 MB, and finds no
ordinary room, is taken past `max` and the task's `max_concurrent`, past the CPU limit, and into
`memory_reserve_mb`, when all of this is so:

- Fewer than two small urgent runs are on the host, for every cloud together. Those that found
  ordinary room count too.
- The machine has the memory it needs, beside what the work already here is still expected to grow
  by. This is looked at on a host that goes by slots too.
- The system does not report memory pressure, and the host takes work at all: it is not draining,
  and it is within its `active_hours`.

These limits are fixed. A task that must never run twice at once has to see to that itself, with a
lock, because `max_concurrent` does not hold for urgent runs. An urgent run then counts like any
other, so ordinary work waits until there is room beside it.

## Tasks

A task is a command you write in this host's policy and give a name. Someone with an API token
for your account can then ask for it by that name
([operations.md](operations.md#running-tasks)), and that is all they can ask for: a request
carries a task's name, values for its parameters and perhaps input for it to read, never a
command. Where a task runs is the pool's to say, as for any other work
([below](#where-a-task-runs)): in a VM of the pool's image, or on the host itself, which needs
`host_tasks` and runs it as the account that names.

```json
"host_tasks": { "enabled": true, "user": "mcc-job", "dir": "/Users/mcc-job/work" },
"tasks": {
  "test-ios": {
    "command": ["/usr/bin/make", "-C", "/Users/mcc-job/app", "test"],
    "params": { "SCHEME": "[A-Za-z0-9_-]{1,40}" },
    "timeout_seconds": 3600,
    "max_concurrent": 1
  }
}
```

| Setting | Default | Meaning |
|---|---|---|
| `command` | required | The program, by its full path, and its arguments. It is run as written; no shell reads it, so `$HOME` or `;` in an argument is just text |
| `params` | none | The parameters a request may set, each with a pattern its value must match from start to end. A request that sets any other parameter is refused. A request may leave one out |
| `timeout_seconds` | 3600 | The longest a run may last. A request can ask for less, not more |
| `save_seconds` | 0, no warning | How long before the limit a run is told to save its work and exit ([below](#saving-work-before-the-time-limit)). At most half of `timeout_seconds` |
| `max_concurrent` | no limit of its own | Runs of this task at once, small [urgent runs](#urgent-runs) aside. `host_tasks.max` still limits everything on the host together |
| `needs` | 3 CPUs, 6144 MB | What a run uses when its request does not say, as `{ "cpu_cores": 2.5, "memory_mb": 4096 }`, on a host that takes [work by the compute it needs](#work-by-the-compute-it-needs), and for whether an [urgent run](#urgent-runs) is a small one |
| `stdin` | `false` | Let a request give the task input, which it reads on its standard input. Without it a request with input is refused |
| `prepare` | none | A program this host runs before each run, to hand the task what a caller must not choose ([hooks](#hooks-around-a-task)) |
| `finish` | none | A program this host runs after each run that started |
| `hook_timeout_seconds` | 120 | The longest `prepare` or `finish` may run |
| `cache` | none | Give each run a directory that outlives it, its own or a repository's ([a cache for a task](#a-cache-for-a-task)). Needs `cache_dir` |

A parameter reaches the command as the environment variable `MCC_PARAM_<NAME>`, and never
becomes part of a command line, so a value cannot add an argument or a second command. What
the command does with the value is yours to get right: a script that passes `$MCC_PARAM_REF`
to `git checkout` unquoted has let the caller choose its options. Keep patterns narrow.
Parameter values are not secrets: on a host with `user` set they can be seen in the process
list for a moment while the task starts.

A run gets `job-<assignment id>` in `host_tasks.dir` as its working directory, named in
`MCC_JOB_DIR` and deleted afterwards, and `MCC_TASK` holds the task's name. The command is
free to work anywhere else its account can, which is the point of a task: your checkout, your
toolchains, your devices. What it keeps between runs it keeps there, or in a
[cache](#a-cache-for-a-task) if you give it one. Cleanup is the same as for a job on the host.

The host tells the control plane the names of its tasks, their time limits, `max_concurrent`,
and whether each reads input, so that a task is only sent to a host that has it. It does not send the commands, the patterns or
anything about the hooks. A run ends in one of these ways:

| Outcome | What the agent reports |
|---|---|
| The command exits | `finished`, with its exit code |
| It runs past its time limit | `failed`, code `timeout`; the agent kills it |
| It is [warned](#saving-work-before-the-time-limit) and the signal ends it | `failed`, code `timeout` |
| It is cancelled, or the agent shuts down | `failed`, code `stopped` |
| The task is not in the policy, or a parameter is not allowed | `failed`, code `refused_policy`; nothing runs |
| No free slot, not the compute it needs, or `max_concurrent` reached | `failed`, code `refused_capacity`; nothing runs, unless it is a small [urgent run](#urgent-runs) the host takes all the same |
| The request has input and the task has no `stdin` | `failed`, code `refused_policy`; nothing runs |
| It is asked for on the host itself and the host has no `host_tasks` | `failed`, code `refused_policy`; nothing runs |
| `prepare` fails, prints something that is not `KEY=value`, or runs past its limit | `failed`; nothing runs |

### Saving work before the time limit

At its time limit a run is killed: on the host its processes get SIGTERM and ten seconds, and
a VM is deleted with everything in it. `save_seconds` keeps the end of the limit for saving:

```json
"agent": {
  "command": ["/usr/local/bin/run-agent"],
  "timeout_seconds": 18000,
  "save_seconds": 600
}
```

This run is sent SIGTERM after 4 hours and 50 minutes and has 10 minutes to push a branch,
upload a session or write to `$MCC_TASK_FILES`. It works the same in a VM and on the host.

- **Only the command itself gets the signal**, not the processes it started. It decides
  whether they go on, and must stop them itself: a run is over only once nothing it started
  still holds its output, so one left running makes it a `timeout`, though what was saved stays
  saved.
- **The command must handle SIGTERM.** One that does not is ended by it, `save_seconds` early
  and with nothing saved, so leave this out until yours does. A shell script handles it with
  `trap`, but bash runs a trap only once the program it is waiting for ends: start that
  program with `&` and `wait` for it.
- **The run ends as it chooses to.** If it exits by itself it is `finished` with its exit code,
  even though it was cut short, so give "stopped to save" a code of its own if your caller
  needs to know. If it is still going at the limit it is killed, as without the warning.
- `MCC_SAVE_SECONDS` tells the command how long it has from the signal. A request with a
  shorter limit gets at most half of that limit for saving.

A run that is cancelled is not given this time, and neither is a [script](#scripts-in-vms).

### Where a task runs

A task runs where the pool it is asked for through runs its work, like a job:

| Pool | Where the task runs | What limits it |
|---|---|---|
| Has an image | In a VM made for the run from that image, deleted afterwards | VM slots: `max_vms`, `cpus`, `memory_mb`, network isolation |
| Isolation `host` | On this host itself, as the `host_tasks` account | `host_tasks.max`, or the [compute it needs](#work-by-the-compute-it-needs) |

You declare a task once. The request names a pool and the task, and the scheduler places it
on a host of that pool that has declared it and has room. `command` is a path wherever the
task runs: in the image for a VM pool, on this host for a `host` pool. A task meant for both
needs its program at the same path in both.

Without `host_tasks` nothing runs on the host itself, a task included, whatever pool a
request names: leave it off and your tasks run in VMs only. Unlike a script, a task is not in
`allowed_workloads`: you wrote its command, so declaring it is the yes. So a host can take
its tasks and nothing else: `"allowed_workloads": []` keeps GitHub Actions jobs and scripts
off it ([a host that takes tasks only](#a-host-that-takes-tasks-only)).

```json
"tasks": {
  "agent": {
    "command": ["/usr/local/bin/run-agent"],
    "stdin": true,
    "timeout_seconds": 14400
  }
}
```

### Input for a task

With `"stdin": true` a request may carry input (`stdin_base64`, up to 256 KB), and the task
reads it on its standard input. It gets exactly the bytes the caller sent. Nothing is added
before or after them, nothing is trimmed, and nothing reads them as a command, a template or
text in any encoding. What the input means is between the caller and your command: a prompt,
a patch, a list of files. Input is not secret from this account: the control plane keeps it
with the task.

### Hooks around a task

A task often needs something the caller must not be able to choose and the image should not
hold: a credential, a licence file, a checkout. `prepare` and `finish` are programs of yours
that this host runs around each run, on the host itself, as the agent's own account and with
its environment, whether the task runs on the host or in a VM.

```json
"tasks": {
  "agent": {
    "command": ["/usr/local/bin/run-agent"],
    "stdin": true,
    "prepare": ["/etc/mcc/hooks/agent-credentials"],
    "finish": ["/etc/mcc/hooks/agent-credentials"]
  }
}
```

**`prepare`** runs before the VM starts (or before the task's directory is made). What it
gives the task:

- Each `KEY=value` line it prints becomes an environment variable of the task. The value is
  the rest of the line, as written. Names beginning `MCC_` are refused.
- Each file it leaves in `$MCC_HOOK_DIR` is one the task finds in `$MCC_TASK_FILES`.

If it exits other than 0, prints a line that is not `KEY=value`, or runs past
`hook_timeout_seconds`, the task does not run. The control plane is told that the hook failed
and how it ended, and nothing it printed; its last lines of standard error go to this host's
agent log.

**`finish`** runs after every run that `prepare` let start, however it ended, and after the
VM is gone. `MCC_TASK_OUTCOME` is `finished`, `timeout`, `stopped` or `failed`, and
`MCC_TASK_EXIT_CODE` is set when it finished. For a task in a VM, `$MCC_HOOK_DIR` is the same
directory the task had as `$MCC_TASK_FILES`, with whatever the task wrote there: the way
anything gets out of a VM before it is deleted. A task on the host gets a copy instead, in
its own directory, and what it writes there goes with that directory; such a task has an
account of its own to keep things in. The directory is deleted when `finish` returns.

Both hooks are given `MCC_HOOK` (`prepare` or `finish`), `MCC_HOOK_DIR`, `MCC_TASK`,
`MCC_TASK_ID`, `MCC_ASSIGNMENT_ID` and the request's `MCC_PARAM_<NAME>` values. They are not
given the task's input.

What `prepare` printed never becomes part of a command line or a process's environment on the
host, where other accounts could read it. The agent writes it to a file in the hand-off
directory, which the task's entry command reads and the agent removes before `finish` runs.
In a VM the task's own account can read that file, as it can read its own environment.

A hook that takes credentials from 1Password with a service account, gives the task a token
and keeps a refreshed credential file:

```sh
#!/bin/sh
set -eu
# The service account's token is this host's own: a file only the agent's account reads.
export OP_SERVICE_ACCOUNT_TOKEN="$(cat /etc/mcc/op-token)"
case "$MCC_HOOK" in
prepare)
  echo "CLAUDE_CODE_OAUTH_TOKEN=$(op read 'op://Agents/claude/oauth-token')"
  op read --out-file "$MCC_HOOK_DIR/auth.json" 'op://Agents/codex/auth.json' >/dev/null
  ;;
finish)
  # The task may have refreshed it; the next run needs the new one.
  [ -s "$MCC_HOOK_DIR/auth.json" ] && op item edit codex --vault Agents "auth.json[file]=$MCC_HOOK_DIR/auth.json" >/dev/null
  ;;
esac
```

The service account needs to read those items, and to write the one it puts back. A
credential that is rewritten on use, like the second, belongs to one run at a time: give the
task `"max_concurrent": 1`. Take the `op` commands as a sketch and check them against the
version you have. Nothing here is specific to 1Password; a hook is any program that prints
`KEY=value` lines.

### A cache for a task

A task's directory is deleted after each run, and a task in a VM loses the VM. With `cache` a
run gets a directory under `cache_dir` that the next run finds again, named in
`MCC_CACHE_DIR`, with the [Rust](#rust) variables beside it. Without `cache`, the default, a
task gets none: a writable directory is the one thing a run can leave for a later one, so
who shares it is for you to say.

| `cache` | Whose cache the run gets |
|---|---|
| `{}` | The task's own, `task=<name>` under `cache_dir/data`. Only this task's runs see it |
| `{ "repository": "owner/name" }` | That repository's: the one GitHub Actions jobs get whose runners register with it. An organization's is `"owner"`; for a GitHub that is not github.com, write the whole URL, `https://ghe.example.com/owner/name` |
| `{ "repository_param": "REPO" }` | The same, named by a parameter of the task, for a task that works on whichever repository a request names |

Under `cache_scope: "host"` there is one cache, and a task with `cache` shares it whatever
the setting says.

A task that clones a repository and builds it, sharing that repository's cache with its
pull request jobs on the same host:

```json
"cache_dir": "/Users/you/Library/Caches/mcc-jobs",
"cache_max_gb": 80,
"host_tasks": { "enabled": true, "user": "mcc-job", "dir": "/Users/mcc-job/work" },
"tasks": {
  "wreck-it": {
    "command": ["/usr/local/bin/wreck-it-task"],
    "params": { "REPO": "your-account/[A-Za-z0-9_.-]{1,100}" },
    "timeout_seconds": 18000,
    "max_concurrent": 1,
    "cache": { "repository_param": "REPO" }
  }
}
```

A request with `REPO=your-account/game` then runs with `cache_dir/data/github.com+your-account+game`,
which is what a job gets whose runner registered with `https://github.com/your-account/game`.
Runners of a personal account register per repository and those of an organization with the
organization, so for an organization's repositories name the organization, not the repository.

- **The name is checked apart from the parameter's pattern.** It must be an owner, or an owner
  and a repository, each a plain name. A value the pattern lets through that is neither, such
  as `your-account/..`, names no cache, and nothing outside `cache_dir` is ever made or read.
  That run, and one whose request leaves the parameter out, runs without a cache, and the
  agent's log says so.
- **On the host the task works in the cache itself**, as a job on the host does, not in a
  clone. With `host_tasks.user`, that account must be able to write there: the agent makes the
  directories as its own account. In a VM the cache is a writable share, as for a job, reached
  through `~/.mcc-cache`.
- **It is counted and kept like a job's.** `cache_max_gb` counts it, and it is never deleted
  while a run is using it.
- **Sharing is trust in both directions.** The task reads what any job of that repository
  left, including a job for a pull request from a fork, and those jobs read what the task
  left. Give a task a repository's cache only where you would let that repository's jobs
  share one with each other.

What a task on the host and a repository's jobs in VMs can both use, on a Mac:

| In the cache | Shared between a macOS VM job and a task on the host |
|---|---|
| Cargo's downloads (`cargo/registry`, `cargo/git`) | Yes, by any system. The VM is linked to them; the task opts in ([Rust](#rust)) |
| `MCC_CARGO_TARGET_DIR` | When both opt in, and for crates from the registry and git only. Both are `darwin-arm64`; cargo reuses a crate only for the same compiler release, profile, features and flags, and keeps the rest apart |
| `SCCACHE_DIR` | The directory, yes. Hits between the two, in practice no: the VM builds under its own user's home and the task under another, and sccache wants the same paths. Each still hits what its own earlier runs left, if it builds at the same path each time, which a build in `MCC_JOB_DIR` does not |
| Anything a Linux VM job compiled | No. Its target directory is another, and its sccache entries are for another target |
| Nix builds (`nix/`), npm and the rest | Whatever the task points at them; nothing is set for a task but the Rust variables |

When a VM job and a task on the host for the same repository run at once, the job has a clone
made when it started and the task has the cache itself. The job does not see what the task
writes meanwhile. When the job ends, each file it added, changed or touched is moved into the
cache while the task may be using it; nothing is deleted. A crate cargo is unpacking or a
target directory it is building into can change under the task at that moment. Cargo's own
lock does not help, because the job held it on its clone. In the worst case the task's build
fails once or rebuilds a crate; the cache is not left in a state a later build cannot use.
Where that matters, do not opt both into `MCC_CARGO_TARGET_DIR`.

### Scripts in VMs

A declared task is a command you wrote. A script is one the caller wrote: a shell script sent
with the request. It is the only free-form work the control plane can send, so it is fenced
twice. It runs only inside a VM, from a pool's image, deleted afterwards like a job's VM; a
request for one on the host itself is refused. And the host takes scripts only if you say so:

```json
"allowed_workloads": ["github-runner", "script"],
"script_timeout_seconds": 1800
```

`allowed_workloads` is the whole list of what the host accepts, and without it that is GitHub
runners only, so an agent upgrade never widens what the host does. Declared tasks are not in
the list: declaring one is the yes. `["script"]` takes scripts and no GitHub jobs, and `[]`
takes neither ([tasks only](#a-host-that-takes-tasks-only)).

The script reaches the VM on stdin and is run with `bash`. It is never an argument of a
process on the host. It gets no Actions runner and no job cache, and the same VM limits
(`max_vms`, `cpus`, `memory_mb`, network isolation) as a job. Its output is kept and read as
a task's is, below, and it ends in the same ways.

### Task output

What a task prints, on stdout and stderr together, is kept on the host that ran it, in
`task-output/` in the agent's directory. None of it is sent to the control plane.

```json
"task_output": { "max_mb": 64, "total_mb": 1024, "keep_days": 7 }
```

| Setting | Default | Meaning |
|---|---|---|
| `max_mb` | 64 | The most kept of one run. A task that prints more keeps running; what is past the limit is dropped, and the run is marked as cut short |
| `total_mb` | 1024 | The most kept of all runs together. Past it, the runs that ended longest ago are deleted |
| `keep_days` | 7 | How long a run's output is kept after it ends |
| `upload` | false | Send finished output to the control plane to be kept, on plans that keep it; see [below](#letting-the-control-plane-keep-output) |

A task that is still running is never deleted. Read a task's output on the host with its id
from the API:

```bash
mcc logs -f 3f6c1f0e-5d0b-4a43-9a51-0c9f6f1f6a55
```

Without `-f` it prints what there is and returns; with it, it follows the task until it ends.
`--offset N` starts N bytes in, to pick up after an interrupted read. If the task ended with
an exit code other than 0, `mcc logs` exits with that code.

`mcc logs` talks to the running agent over a Unix socket, `logs.sock` in the agent's
directory, which only the agent's own account can open. The socket speaks HTTP, so another
program on the host, an agent harness for one, can read output without `mcc`:

```bash
curl --unix-socket "$MCC_HOME/logs.sock" "http://mcc/v1/tasks/$TASK/output?offset=0&follow=1"
```

| Request | Answer |
|---|---|
| `GET /v1/tasks/<id>` | The run's record as JSON: when it started and ended, exit code, size kept |
| `GET /v1/tasks/<id>/output?offset=N&follow=1` | The output from byte N on. With `follow=1` the response stays open until the task ends. It ends with trailers `X-Mcc-Exit-Code`, `X-Mcc-Code` (why there is no exit code) and `X-Mcc-Truncated` |

On the owner's socket no secret is needed: its owner can read the files anyway. A request
there that does show a secret, as `Authorization: Bearer <secret>` or in `MCC_TASK_SECRET`
for `mcc logs`, must show the right one.

### Reading output from another machine

By default a host accepts no connections at all. To let whoever asked for a task read its
output from where they are, without the output passing through the control plane, give the
host an address to listen on:

```json
"task_output": { "listen": "0.0.0.0:7443", "address": "studio-01.example.com:7443" }
```

| Setting | Default | Meaning |
|---|---|---|
| `listen` | none | The address and port to listen on. Without it nothing listens |
| `address` | the host's name and the port of `listen` | What callers are told to connect to, if that differs: a name they can resolve, or the outside of a port forward |

This is the one port the agent ever opens, and it serves one thing: a task's output, over
TLS, to a request that shows that task's secret. It answers the same way for a wrong secret
as for a task that never ran here. A task whose caller chose no secret cannot be read
through it by anyone. Reaching the port from outside your network is yours to arrange (a
firewall rule, a port forward, a VPN); the agent does not.

How a caller is recognised:

1. The caller makes up a secret and gives the control plane its SHA-256 when it asks for the
   task ([operations.md](operations.md#running-tasks)). The hash comes to this host with the
   task. The control plane never has the secret.
2. The listener has a key of its own, in `output.key` in the agent's directory, made the first
   time it is needed. The agent tells the control plane the key's pin (the SHA-256 of the
   public key), and the API passes the pin and `address` on to the caller.
3. The caller connects, checks that the server has the key with that pin, and only then sends
   the secret. There is no certificate authority involved; the certificate is self-signed
   and the pin is the whole of the trust.

From the other machine:

```bash
MCC_TASK_SECRET=$SECRET mcc logs -f --host studio-01.example.com:7443 --pin sha256//<pin> <task id>
```

```bash
curl -k --pinnedpubkey "sha256//<pin>" -H "Authorization: Bearer $SECRET" \
  "https://studio-01.example.com:7443/v1/tasks/<task id>/output?follow=1"
```

`-k` only tells curl not to look for a certificate authority; `--pinnedpubkey` is still
enforced, and curl sends nothing to a server with another key.

The listener speaks only TLS 1.3 with the post-quantum key exchange X25519MLKEM768, and refuses
a client that cannot. `mcc logs` can; curl can when it is built on OpenSSL 3.5 or later (the
one in nixpkgs is). The curl that comes with macOS, built on LibreSSL, cannot.

### Reading output through the control plane

A caller who cannot reach the host at all, because it is behind a NAT or you would rather open
no port, can read the same output through the control plane:

```bash
MCC_API_TOKEN=$API MCC_TASK_SECRET=$SECRET mcc logs -f --server https://api.mycompute.cloud <task id>
```

This needs no setting on the host: it uses the connection the agent already holds. What is
sent is sealed between the caller and the host, so the control plane carries it without
being able to read it:

1. The caller makes a one-time key and agrees a shared key with the host's output key, the
   one the pin is of, and encapsulates a second secret to the host's ML-KEM-768 key, which
   the host makes from its output key. Both go into the key that seals the stream, so it is
   post-quantum, and a control plane that swapped the ML-KEM key on the way still meets the
   pinned P-256 key. `output.key` exists on every host that keeps task output, whether or not
   it listens.
2. The caller sends the task's secret sealed under the shared key. The host checks it against
   the hash that came with the task, as the listener does.
3. The host sends the output in parts, each sealed under the shared key and tied to its place
   in the stream. `mcc logs` refuses a part that is out of order or does not open.

Parts are sent only while a caller is attached, no more than ten a second per stream, and at
most eight streams at once per host. Nothing is written down on the way. A task without a
secret cannot be read this way.

The control plane can still cut a stream short. It cannot read, change or reorder one unless
it also misled the caller about the host's key, which is what the pin guards against: pass
`--pin` with the value from `mcc pin` and `mcc logs` checks the key against it before
sending anything.

### Letting the control plane keep output

Everything above leaves output on the host. You can also let the host send a finished task's
output to the control plane, to be kept and read later with only an API token:

```json
"task_output": { "upload": true }
```

This is off by default, and it is different in kind: stored output is something we can read.
The host uploads only when the tenant's plan keeps output (the control plane says so with
each task), signs the upload with its host key, and sends at most 64 MB of a run. Plans that
keep none are never sent any.

The pin reaches a caller through the control plane, so a caller who takes it from there is
trusting the control plane to pass on the right one: a control plane that lied about the
address and the pin could collect the secret. A caller who would rather not rely on that
gets the pin from you instead. `mcc pin` prints the address and the pin on the host.

## Retention

What work leaves on the host and nothing uses any more is deleted, so that the agent's share of
the disk does not only grow. Every 6 hours, and 10 minutes after the agent starts, it makes one
pass:

| What | Deleted when | Policy (`retention.…`) |
|---|---|---|
| A crate cargo built into a cache's `cargo-target` | No build has read or written it for 7 days, once the cache has at least 1 GB of such crates. What builds used lately stays, however large. | `cargo_unused_days`: 7, `cargo_min_stale_gb`: 1 |
| A file of a cache's sccache store | Unused for 14 days | `sccache_unused_days`: 14 |
| An entry of a cache's [Actions cache](#github-actions-cache) | Unread for 7 days, as GitHub's; an unfinished upload after a day | `actions_cache_unused_days`: 7 |
| A path of a cache's [Nix](#nix) binary cache | Unused for 14 days; also whenever a cache's last job lets go of it | `nix_unused_days`: 14 |
| Copies in a cache's [git object store](#git-checkouts) | Over 1 GB of the store is outside its largest pack, or it has over 50 packs. It is packed into one, with every object still in it. Jobs of that repository wait meanwhile: about a minute for 45 GB. Needs `git` on the host | always |
| A whole cache | The caches together are over `cache_max_gb`, least recently used first | `cache_max_gb` |
| A [slot](#warm-vms) | No VM has it: its VM is gone and the slot could not be deleted then | always |
| A job's VM (`mcc-<id>`, `mcc-warm-<id>`) | Its work has ended and it is not running: its deletion failed when the work ended | always |
| A base (`mcc-base-…`) | No image a cloud names needs it (the image is gone, or the host's Xcode changed), and no VM was cloned from it for 14 days | `base_unused_days`: 14 |
| One of your own VMs | You list its name, and it is stopped and unused for 21 days | `owner_vms`: none, `owner_vm_unused_days`: 21 |

`every_hours` (6) sets how often. A negative number keeps that kind of thing for good, and
`"every_hours": -1` turns passes off. For example, to have the agent also delete VMs you built
images from, once you have not used one for a month:

```json
"retention": {
  "owner_vms": ["mcc-image-*"],
  "owner_vm_unused_days": 30
}
```

What it never deletes:

- **What work holds.** A cache is trimmed only while the agent holds it: no job or task has it,
  and one that arrives meanwhile waits for the trim to end. A cache in use is trimmed as soon
  as its last job lets go. A target directory a build holds the lock of (`<dir>.lock`, as a
  task run on the host may take it while it builds in `darwin-arm64-2`) is left alone.
- **A running VM**, a VM of work that has not ended, or a warm VM.
- **What you made**, unless `owner_vms` names it. A VM named like a job's VM (`mcc-<uuid>`)
  that the agent has no record of making is reported, not deleted: delete it with
  `tart delete` if it is one.
- **Any object of a cache's git object store**, which a checkout a task kept may borrow from:
  only the copies go. And cargo's and other tools' downloads, which grow slowly.
  `cache_max_gb` still bounds them.

A crate is used when a build reads or writes any of its files. On a Mac a job works in a clone
of its cache, and when it ends the time it last read each file is carried back with what it
wrote, so a crate every build finds up to date is not mistaken for one no build uses. Deleting
a crate only costs the next build that wants it a rebuild of that crate.

### The retention report

Each pass writes what it removed and what it left, with sizes and when each thing was last
used, to `latest.json` in `~/Library/Logs/mcc/retention` on a Mac (on Linux,
`$XDG_STATE_HOME/mcc/retention`, by default `~/.local/state/mcc/retention`), or in
`retention.report_dir`. The reports of the last 28 passes are kept beside it as
`retention-<UTC time>.json`.

```json
{
  "version": 1,
  "host": "studio.local",
  "agent_version": "…",
  "started": "2026-12-16T18:00:00Z",
  "finished": "2026-12-16T18:00:41Z",
  "policy": { "every_hours": 6, "cargo_unused_days": 7, "cargo_min_stale_bytes": 1000000000, "…": "…" },
  "freed": { "cache_bytes": 21474836480, "slot_bytes": 11534336, "vm_gb": 25 },
  "caches": [{
    "cloud": "default",
    "root": "/Users/you/Library/Caches/mcc-jobs",
    "size_bytes": 140000000000,
    "units": [{
      "unit": "github.com+you+game",
      "last_used": "2026-12-16T17:40:00Z",
      "idle_days": 0,
      "size_bytes": 102000000000,
      "parts": [
        { "part": "cargo-target/darwin-arm64", "size_bytes": 57000000000,
          "oldest_use": "…", "newest_use": "…",
          "rule": "units of a build unused for 7 days, once 1 GB of them are",
          "removed_items": 412, "removed_bytes": 21000000000,
          "removed_oldest_use": "…", "removed_newest_use": "…" },
        { "part": "git", "size_bytes": 27000000000, "oldest_use": "…", "newest_use": "…" }
      ]
    }],
    "trimmed_since_last_pass": []
  }],
  "slots": { "dir": "…/mcc-jobs/slots", "removed": [{ "name": "…", "bytes": 11534336, "age_hours": 120, "reason": "no VM has it" }], "kept": [] },
  "vms": [
    { "name": "mcc-f33a…", "kind": "job", "size_gb": 25, "disk_gb": 97, "last_used": "…", "running": false, "removed": true, "reason": "its work has ended" },
    { "name": "mcc-image-tahoe", "kind": "other", "size_gb": 41, "disk_gb": 80, "last_used": "…", "running": false, "removed": false, "reason": "not the agent's" }
  ],
  "errors": []
}
```

A unit a job held during the pass has `"held_by_job": true` and only its sizes; once trimmed,
it is in the next report's `trimmed_since_last_pass`. A part with `stale_bytes_left` had
things past their time that were kept, and `note` says why: under the 1 GB minimum, or a build
held its lock. Sizes are bytes, but a VM's, which Tart gives in gigabytes; `size_gb` is what
the VM takes on the disk and `disk_gb` how large its disk may grow.

## Network isolation

By default a Tart VM shares the host's network and can reach other machines on it. With
`isolate_network` the agent passes `--net-softnet`, which limits VMs to internet access. Softnet
must run as root without a password prompt: make the `softnet` binary setuid root, as described
in Tart's FAQ. The agent checks for that at start-up and logs a warning, then falls back to
shared networking unless `require_network_isolation` is set.

## A cloud's tailnet

A cloud can have a private network, a tailnet run by a headscale server its owner hosts
(mycompute.cloud/docs/network). A machine joins it only when its policy says so:

```json
"tailnet": {
  "cloud": "default",
  "routes": ["192.168.1.0/24"],
  "exit_node": false
}
```

| Field | Meaning |
|---|---|
| `cloud` | The enrollment whose tailnet to join; empty is `default`. A machine runs one `tailscaled`, so it is on one tailnet, and only that cloud is told this section |
| `routes` | Subnets this machine offers the tailnet. The tailnet's admin still approves each |
| `exit_node` | Offer this machine as a way out to the internet |
| `hostname` | Its name on the tailnet; empty is the OS's |
| `tailscale` | The full path of the `tailscale` CLI, if it is not on `PATH`, in `/opt/homebrew/bin`, `/usr/local/bin`, `/usr/bin` or the macOS app |

Tailscale must be installed and its daemon running, and the agent's user must be allowed to
change it: on Linux, root, or `tailscale set --operator=<user>`. To offer routes from Linux,
turn on IP forwarding as Tailscale's subnet router guide says.

Once connected, the agent tells the cloud how Tailscale is. If the machine is not on the cloud's
tailnet, the cloud sends a single-use key, and the agent runs `tailscale up --reset` with it,
the login server, and the routes and exit node from this section. The key goes in a file only
the agent can read, which is deleted at once. `--reset` replaces the machine's other Tailscale
settings, and a machine on another tailnet leaves it. On the tailnet it joined, the agent brings
the routes and exit node into line with the section each time it connects and whenever the
section changes (`tailscale set`). Adding the section while the agent runs asks for a key at once;
removing it leaves Tailscale as it is, and the cloud is no longer told of it. It
never changes a tailnet it did not join, and without this section it never runs `tailscale` at
all. The control plane cannot choose the routes, and an agent whose policy has no section for
that cloud ignores a key.

## What a job looks like on the host

1. The image's base VM (`mcc-base-<hash>`, with a suffix when the host adds Xcode or container
   images to it) is cloned once per image; each job clones it to
   `mcc-<assignment id>` (copy-on-write on APFS), or a warm VM was cloned to `mcc-warm-<id>`
   before the job arrived. The agent writes down each job VM it makes,
   in `tart/jobs` in its state directory, and stops or deletes only those. Your own VMs are
   left alone whatever they are called, and after a crash it cleans up by that record, not by
   name.
2. The clone boots headless; the agent waits for the Tart guest agent (`tart exec`). Images must
   include the guest agent, which our images (`ghcr.io/my-compute-cloud/macos-runner`) and all
   non-vanilla Cirrus Labs images do. No SSH is used. A job's `PATH` and environment are the
   guest agent's, because the entry command's shell reads no profile.
3. A macOS guest's slot is filled for the job: a clone of its cache, and a copy of the host's
   Nix database. The fixed entry command (one for macOS guests, one for Linux, which first
   mounts the host's shares) copies the shared runner into the guest unless that was done
   while the VM waited (or uses `~/actions-runner` from the image), reads `/etc/mcc/job-env`
   if the image has one, and runs `run.sh --jitconfig`, with the configuration on stdin so it
   never appears in the host's process list.
4. When the runner exits, or the control plane sends `stop`, or the runner has not taken a job
   within the idle timeout, the VM is stopped and deleted. What the job added to its clone of
   the cache is put back, the slot is deleted, and only then is the final status sent.
5. On start-up the agent deletes any `mcc-*` job VMs left from a crash.

On a Linux host the steps are the same with other means:

1. The image's disk is fetched once to `kvm/images/mcc-base-<hash>` (with a suffix when the
   host adds container images to it). Each job gets a qcow2 overlay of it in
   `kvm/vms/mcc-<assignment id>`, and a new SSH key.
2. QEMU boots the overlay headless. The agent waits until the VM accepts the key, over a port
   forwarded to the host's loopback address, then mounts the runner disk and the cache in the
   guest under `/mnt/mcc`. A job's `PATH` and environment are those of a command run over SSH,
   plus what `/etc/mcc/job-env` sets.
3. The same entry command runs over SSH, with the configuration on stdin.
4. The VM is ended and its directory deleted, and only then is the final status sent.
5. On start-up the agent ends any QEMU left from a crash and deletes its directory.
