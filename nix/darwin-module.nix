# nix-darwin module for the MCC agent:
#
#   imports = [ mcc.darwinModules.default ];
#   services.mcc-agent.enable = true;
#
# Enrollment is a one-time manual step, because the token is a secret that should not be in
# the Nix store: create a token in the control plane, then run
#   mcc enroll --server https://<control plane> <token>
{ self }:
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.services.mcc-agent;
  home = "/Users/${cfg.user}";
  # The policy is in /etc, where activation puts each new one, and not at its store path: the
  # running agent puts a changed policy in force where it finds it, without starting again, and
  # the launcher below stays the same, so a new policy is not taken for a new agent.
  policyFile = "/etc/mcc/policy.json";
  # One file per cloud, named as the agent looks for them (MCC_CLOUD_POLICY_DIR).
  cloudPolicyDir = "/etc/mcc/clouds";

  # Where launchd finds the agent's launcher: in the system profile, under a name that does
  # not change from one version to the next.
  #
  #   - The service's definition is then the same for every version, so nix-darwin, which
  #     reloads a service only when its definition differs, leaves a running agent alone. An
  #     update installs the new agent; the running one finishes its work and then replaces
  #     itself with what this path leads to (MCC_UPGRADE_PATH, docs/agent.md).
  #   - It is the profile and not /run/current-system because of when each is switched. The
  #     profile is set before activation runs; /run/current-system only after services have
  #     been loaded, when it still leads to the old system or, on a first install, nowhere.
  #   - macOS shows the file's name to the user, in the "can run in the background" notice
  #     and in Login Items: mcc-agent, where a store path would be named by its hash.
  launcher = "/nix/var/nix/profiles/system/sw/bin/mcc-agent";

  # The kernel's limits the VMs' shares need, set at boot and on each activation. Each file a
  # Linux VM keeps in its inode cache on a share holds a file open on the host, and with it a
  # vnode, so the defaults (263168 vnodes on a 64 GB Mac) are what all VMs and the host
  # itself share. The agent lets each Linux VM keep a fifth of the vnodes (docs/agent.md).
  # A limit already higher is left as it is.
  limits = pkgs.writeShellScript "mcc-kernel-limits" ''
    raise() {
      local now
      now=$(/usr/sbin/sysctl -n "$1" 2>/dev/null) || return 0
      if [ "$now" -lt "$2" ]; then
        /usr/sbin/sysctl -w "$1=$2" >/dev/null || echo "mcc: could not raise $1 to $2 (it is $now)" >&2
      fi
    }
    # Files before vnodes, and the system's files before a process's, which may not exceed them.
    raise kern.maxfiles ${toString cfg.kernelLimits.maxfiles}
    raise kern.maxfilesperproc ${toString cfg.kernelLimits.maxfilesperproc}
    raise kern.maxvnodes ${toString cfg.kernelLimits.maxvnodes}
  '';

  start = pkgs.writeShellScriptBin "mcc-agent" ''
    set -euo pipefail
    export PATH=${
      lib.makeBinPath [
        cfg.package
        pkgs.tart
      ]
    }:/usr/bin:/bin:/usr/sbin:/sbin
    export MCC_HOME=${lib.escapeShellArg cfg.stateDir}
    ${lib.optionalString (cfg.policy != { }) "export MCC_POLICY_FILE=${policyFile}"}
    ${lib.optionalString (cfg.clouds != { }) "export MCC_CLOUD_POLICY_DIR=${cloudPolicyDir}"}
    if [ ! -f "$MCC_HOME/state.json" ] && ! ls "$MCC_HOME"/clouds/*/state.json >/dev/null 2>&1; then
      echo "The MCC agent is not enrolled; run: mcc enroll --server URL TOKEN" >&2
      # A clean exit, so that launchd does not keep restarting an unenrolled agent.
      exit 0
    fi
    exec mcc run
  '';
in
{
  options.services.mcc-agent = {
    enable = lib.mkEnableOption "the My Compute Cloud agent, which runs jobs in ephemeral Tart VMs";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.agent;
      defaultText = lib.literalExpression "mcc.packages.<system>.agent";
      description = "The agent package.";
    };

    user = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = config.system.primaryUser;
      defaultText = lib.literalExpression "config.system.primaryUser";
      description = "The user whose login session runs the agent and its VMs.";
    };

    stateDir = lib.mkOption {
      type = lib.types.str;
      default = "${home}/Library/Application Support/mcc";
      defaultText = lib.literalExpression ''"/Users/<user>/Library/Application Support/mcc"'';
      description = "Where the agent keeps its key, enrollment state and runner cache.";
    };

    policy = lib.mkOption {
      type = lib.types.attrsOf lib.types.anything;
      default = { };
      example = {
        max_vms = 2;
        allowed_images = [ "ghcr.io/my-compute-cloud/*" ];
        excluded_images = [ "ghcr.io/my-compute-cloud/macos-runner:sequoia" ];
        allowed_github_urls = [ "https://github.com/your-org" ];
        active_hours = "22:00-07:00";
      };
      description = ''
        Local policy, as the fields of policy.json (see docs/agent.md). When empty, the agent
        reads policy.json from the state directory, or uses its defaults.
      '';
    };

    kernelLimits = {
      maxvnodes = lib.mkOption {
        type = lib.types.ints.positive;
        default = 1048576;
        description = ''
          kern.maxvnodes to raise the Mac's to. Each file a Linux VM keeps in its cache on a
          share holds a vnode on the host; when they run out, opening any file on the Mac fails
          with "Too many open files in system". Each vnode in use costs the kernel about a
          kilobyte of memory.
        '';
      };
      maxfiles = lib.mkOption {
        type = lib.types.ints.positive;
        default = 1048576;
        description = "kern.maxfiles to raise the Mac's to: the files open on the host, those the VMs hold included.";
      };
      maxfilesperproc = lib.mkOption {
        type = lib.types.ints.positive;
        default = 524288;
        description = "kern.maxfilesperproc to raise the Mac's to: what one VM's process may hold. At most kernelLimits.maxfiles.";
      };
    };

    clouds = lib.mkOption {
      type = lib.types.attrsOf (lib.types.attrsOf lib.types.anything);
      default = { };
      example = {
        acme = {
          max_vms = 1;
          allowed_github_urls = [ "https://github.com/acme" ];
        };
      };
      description = ''
        What each other cloud this machine is enrolled in may do here, by the name given to
        `mcc enroll --cloud NAME`: the fields of a cloud's policy.json (see docs/agent.md). A
        cloud not named here runs GitHub Actions jobs in VMs and nothing else. When empty, the
        agent reads clouds/NAME/policy.json from the state directory.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = pkgs.stdenv.hostPlatform.isAarch64;
        message = "services.mcc-agent needs Apple Silicon: Tart does not run on Intel Macs.";
      }
      {
        assertion = cfg.kernelLimits.maxfilesperproc <= cfg.kernelLimits.maxfiles;
        message = "services.mcc-agent.kernelLimits.maxfilesperproc must not exceed maxfiles.";
      }
      {
        assertion = cfg.user != null;
        message = "services.mcc-agent.user or system.primaryUser must be set.";
      }
    ];

    environment.systemPackages = [
      cfg.package
      start
    ];

    environment.etc = lib.mkMerge [
      (lib.mkIf (cfg.policy != { }) { "mcc/policy.json".text = builtins.toJSON cfg.policy; })
      (lib.mapAttrs' (
        name: policy: lib.nameValuePair "mcc/clouds/${name}.json" { text = builtins.toJSON policy; }
      ) cfg.clouds)
    ];

    # An update that changes the agent restarts nothing, so it says what will happen.
    system.activationScripts.postActivation.text = ''
      ${limits}
      echo "mcc: the agent is not restarted by this. A changed policy takes effect within seconds; if a newer agent was installed, the running one switches to it once it is idle. \`mcc check\` says where that stands." >&2
    '';

    # The kernel's limits do not outlive a restart; this sets them again at boot.
    launchd.daemons.mcc-kernel-limits.serviceConfig = {
      ProgramArguments = [ "${limits}" ];
      RunAtLoad = true;
    };

    launchd.user.agents.mcc-agent.serviceConfig = {
      ProgramArguments = [ launcher ];
      EnvironmentVariables.MCC_UPGRADE_PATH = launcher;
      RunAtLoad = true;
      KeepAlive.SuccessfulExit = false;
      ThrottleInterval = 30;
      ProcessType = "Interactive";
      StandardOutPath = "${home}/Library/Logs/mcc-agent.log";
      StandardErrorPath = "${home}/Library/Logs/mcc-agent.log";
    };
  };
}
