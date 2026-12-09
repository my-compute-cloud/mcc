{
  lib,
  buildGoModule,
  version,
}:

# Laid out as nixpkgs lays out its Terraform providers, so that
# `terraform.withPlugins (_: [ mcc.packages.${system}.terraform-provider ])` finds it at
# `source = "my-compute-cloud/mcc"` without a registry.
let
  provider-source-address = "registry.terraform.io/my-compute-cloud/mcc";
in
buildGoModule {
  pname = "terraform-provider-mcc";
  inherit version;
  src = lib.cleanSource ../terraform-provider-mcc;
  vendorHash = "sha256-L59iG3RdHEkwEXijtOa0uV9Upw5GD/JOaG7qPJfvOeo=";
  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];
  postInstall = ''
    dir=$out/libexec/terraform-providers/${provider-source-address}/${version}/''${GOOS}_''${GOARCH}
    mkdir -p "$dir"
    mv $out/bin/terraform-provider-mcc "$dir/terraform-provider-mcc_${version}"
    rmdir $out/bin
  '';
  passthru = { inherit provider-source-address; };

  meta = {
    description = "Terraform provider for My Compute Cloud: images, pools and the hosts in each";
    homepage = "https://github.com/my-compute-cloud/mcc";
  };
}
