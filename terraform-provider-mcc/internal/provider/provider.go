// Package provider is the Terraform provider for My Compute Cloud.
package provider

import (
	"context"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// New returns the provider, calling itself version.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &mccProvider{version: version} }
}

type mccProvider struct{ version string }

type providerModel struct {
	Server types.String `tfsdk:"server"`
	Token  types.String `tfsdk:"token"`
}

func (p *mccProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "mcc"
	resp.Version = p.version
}

func (p *mccProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a My Compute Cloud's images, pools, which hosts are in each pool and where its events are sent. " +
			"Hosts themselves join by enrolling their agent, and what each host allows is its owner's policy; " +
			"the provider does not manage either.",
		Attributes: map[string]schema.Attribute{
			"server": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "The control plane's URL. Otherwise `MCC_SERVER_URL`, then the server of the sign-in " +
					"`mcc auth login` saved, then `" + defaultServer + "`.",
			},
			"token": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				MarkdownDescription: "An API token of the cloud to manage. Otherwise `MCC_API_TOKEN`, then the sign-in " +
					"`mcc auth login` saved. A token limited by scopes cannot manage pools.",
			},
		},
	}
}

func (p *mccProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Server.IsUnknown() || cfg.Token.IsUnknown() {
		resp.Diagnostics.AddError("The mcc provider's server or token is not known yet",
			"Give them as values known before apply, or by MCC_SERVER_URL and MCC_API_TOKEN.")
		return
	}
	server, token := cfg.Server.ValueString(), cfg.Token.ValueString()
	if server == "" {
		server = os.Getenv("MCC_SERVER_URL")
	}
	if token == "" {
		token = os.Getenv("MCC_API_TOKEN")
	}
	if token == "" {
		// A saved sign-in is for the server it was made with, so it is used only there.
		if s, ok := loadSavedSignIn(); ok && (server == "" || server == s.Server) {
			server, token = s.Server, s.Token
		}
	}
	if server == "" {
		server = defaultServer
	}
	if token == "" {
		resp.Diagnostics.AddError("The mcc provider has no token",
			"Set token in the provider block, set MCC_API_TOKEN, or sign in with `mcc auth login`.")
		return
	}
	c := newClient(server, token)
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *mccProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newImageResource, newPoolResource, newPoolHostResource, newSubscriptionResource}
}

func (p *mccProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{newHostDataSource, newImageDataSource}
}

// clientOf is the client Configure made, or nil before it has run.
func clientOf(data any) *client {
	c, _ := data.(*client)
	return c
}
