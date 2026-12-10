// terraform-provider-mcc manages a My Compute Cloud's pools, images and the hosts in each pool
// from Terraform or OpenTofu. See README.md.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/my-compute-cloud/mcc/terraform-provider-mcc/internal/provider"
)

// Address is where Terraform finds the provider: `source = "my-compute-cloud/mcc"`.
const Address = "registry.terraform.io/my-compute-cloud/mcc"

// version is set at build time (nix/terraform-provider.nix).
var version = "dev"

func main() {
	debug := flag.Bool("debug", false, "run with support for debuggers such as delve")
	flag.Parse()
	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: Address,
		Debug:   *debug,
	})
	if err != nil {
		log.Fatal(err)
	}
}
