{
  description = "mcc: the My Compute Cloud agent";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
  };

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "aarch64-darwin"
        "x86_64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # Written by the release workflow: the version and, per system, the signed binary's URL
      # and SHA-256. Absent until the first release.
      release =
        if builtins.pathExists ./release.json then
          builtins.fromJSON (builtins.readFile ./release.json)
        else
          null;
      # A build from source names the commit of this repository it was made from, so that it
      # is not mistaken for the release of the same number: 0.1.0+e2c4478.
      rev = self.shortRev or self.dirtyShortRev or null;
      sourceVersion = if release != null then release.version else "0.0.0-dev";
    in
    {
      packages = forAllSystems (
        pkgs:
        let
          system = pkgs.stdenv.hostPlatform.system;
          asset = if release != null then release.assets.${system} or null else null;

          # Built from the source in this repository.
          agent-source = pkgs.callPackage ./nix/agent.nix {
            version = sourceVersion;
            inherit rev;
          };

          # The binary from the GitHub release, where one exists for this system. The Mac one is
          # signed and notarized; the Linux ones are static.
          agent-signed = pkgs.stdenvNoCC.mkDerivation {
            pname = "mcc-agent";
            version = release.version;
            src = pkgs.fetchurl { inherit (asset) url sha256; };
            sourceRoot = ".";
            dontBuild = true;
            # Any change to the file would break Apple's signature, and the Linux binaries need none.
            dontFixup = true;
            installPhase = ''
              install -Dm755 mcc $out/bin/mcc
            '';
            meta = {
              description = "My Compute Cloud agent (release binary)";
              homepage = "https://github.com/my-compute-cloud/mcc";
              mainProgram = "mcc";
              sourceProvenance = [ pkgs.lib.sourceTypes.binaryNativeCode ];
            };
          };
          # The Terraform provider, built from source, laid out so that
          # terraform.withPlugins (_: [ terraform-provider ]) finds it at my-compute-cloud/mcc.
          # Terraform passes over 0.0.0 and pre-releases such as 0.0.0-dev unless asked for one
          # by its exact number, so before the first release it is 0.0.1.
          terraform-provider = pkgs.callPackage ./nix/terraform-provider.nix {
            version = if release != null then release.version else "0.0.1";
          };
        in
        rec {
          inherit agent-source terraform-provider;
          agent = if asset != null then agent-signed else agent-source;
          default = agent;
        }
      );

      # nix-darwin module: runs the agent as a launchd agent in the owner's login session.
      darwinModules.default = import ./nix/darwin-module.nix { inherit self; };
      darwinModules.mcc-agent = self.darwinModules.default;

      checks = forAllSystems (pkgs: {
        agent = self.packages.${pkgs.stdenv.hostPlatform.system}.agent-source;
        terraform-provider = self.packages.${pkgs.stdenv.hostPlatform.system}.terraform-provider;
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt-rfc-style);
    };
}
