package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// mcc_image: an image a pool's VMs boot from, and how many VMs of it are kept warm.

type imageResource struct{ c *client }

func newImageResource() resource.Resource { return &imageResource{} }

type imageModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	Source      types.String `tfsdk:"source"`
	Platform    types.String `tfsdk:"platform"`
	HostSources types.Map    `tfsdk:"host_sources"`
	WarmVMs     types.Int64  `tfsdk:"warm_vms"`
}

var platforms = []string{"darwin", "linux"}

func (r *imageResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image"
}

func (r *imageResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An image a pool's VMs boot from.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The image's name in the cloud.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 100)},
			},
			"source": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Where a host fetches the image from, such as an OCI reference.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 500)},
			},
			"platform": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("darwin"),
				MarkdownDescription: "The guest's system: `darwin` (the default) or `linux`. Changing it makes a new image.",
				Validators:          []validator.String{stringvalidator.OneOf(platforms...)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"host_sources": schema.MapAttribute{
				ElementType: types.StringType,
				Optional:    true,
				MarkdownDescription: "Sources by host system (`darwin`, `linux`) for hosts that cannot use `source`, " +
					"such as a Linux guest's disk for a Mac host.",
				Validators: []validator.Map{mapvalidator.KeysAre(stringvalidator.OneOf(platforms...))},
			},
			"warm_vms": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(0),
				MarkdownDescription: "How many VMs of the image are kept booted and waiting, in all, so that a job starts " +
					"without waiting for a boot. Every pool of the image shares them. The control plane divides them among " +
					"the hosts of its pools, each keeping no more than the `warm_vms` its owner's policy allows and its " +
					"slots hold, and at most two of a macOS image. There is no other limit.",
				Validators: []validator.Int64{int64validator.AtLeast(0)},
			},
		},
	}
}

func (r *imageResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientOf(req.ProviderData)
}

func hostSourcesOf(ctx context.Context, m types.Map, diags *diag.Diagnostics) map[string]string {
	out := map[string]string{}
	if m.IsNull() || m.IsUnknown() {
		return out
	}
	diags.Append(m.ElementsAs(ctx, &out, false)...)
	return out
}

// fromAPI sets m from what the API says, keeping host_sources null when none are set and the
// configuration gave none.
func (m *imageModel) fromAPI(img imageJSON, diags *diag.Diagnostics) {
	m.ID = types.StringValue(img.ID)
	m.Name = types.StringValue(img.Name)
	m.Source = types.StringValue(img.Source)
	m.Platform = types.StringValue(img.Platform)
	m.WarmVMs = types.Int64Value(img.WarmVMs)
	if len(img.HostSources) == 0 && m.HostSources.IsNull() {
		return
	}
	v, d := types.MapValueFrom(context.Background(), types.StringType, img.HostSources)
	diags.Append(d...)
	m.HostSources = v
}

func (r *imageResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan imageModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := map[string]any{
		"name":     plan.Name.ValueString(),
		"source":   plan.Source.ValueString(),
		"platform": plan.Platform.ValueString(),
		"warm_vms": plan.WarmVMs.ValueInt64(),
	}
	if hs := hostSourcesOf(ctx, plan.HostSources, &resp.Diagnostics); len(hs) > 0 {
		body["host_sources"] = hs
	}
	var img imageJSON
	if err := r.c.do(ctx, http.MethodPost, "/api/v1/images", body, &img); err != nil {
		resp.Diagnostics.AddError("Creating the image", err.Error())
		return
	}
	plan.fromAPI(img, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *imageResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state imageModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var img imageJSON
	if err := r.c.do(ctx, http.MethodGet, "/api/v1/images/"+seg(state.ID.ValueString()), nil, &img); err != nil {
		if isNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Reading the image", err.Error())
		return
	}
	state.fromAPI(img, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *imageResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state imageModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := seg(state.ID.ValueString())
	if !plan.Name.Equal(state.Name) || !plan.Source.Equal(state.Source) || !plan.WarmVMs.Equal(state.WarmVMs) {
		body := map[string]any{"name": plan.Name.ValueString(), "source": plan.Source.ValueString(), "warm_vms": plan.WarmVMs.ValueInt64()}
		if err := r.c.do(ctx, http.MethodPatch, "/api/v1/images/"+id, body, nil); err != nil {
			resp.Diagnostics.AddError("Changing the image", err.Error())
			return
		}
	}
	if !plan.HostSources.Equal(state.HostSources) {
		body := map[string]any{"host_sources": hostSourcesOf(ctx, plan.HostSources, &resp.Diagnostics)}
		if err := r.c.do(ctx, http.MethodPut, "/api/v1/images/"+id+"/host-sources", body, nil); err != nil {
			resp.Diagnostics.AddError("Changing the image's host sources", err.Error())
			return
		}
	}
	var img imageJSON
	if err := r.c.do(ctx, http.MethodGet, "/api/v1/images/"+id, nil, &img); err != nil {
		resp.Diagnostics.AddError("Reading the image", err.Error())
		return
	}
	plan.fromAPI(img, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *imageResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state imageModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.c.do(ctx, http.MethodDelete, "/api/v1/images/"+seg(state.ID.ValueString()), nil, nil)
	if err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Removing the image", err.Error())
	}
}

// ImportState takes the image's id or name.
func (r *imageResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// data "mcc_image": an image the cloud has, by name, for pools that use one Terraform does not manage.

type imageDataSource struct{ c *client }

func newImageDataSource() datasource.DataSource { return &imageDataSource{} }

func (d *imageDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image"
}

func (d *imageDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dschema.Schema{
		MarkdownDescription: "An image the cloud has, found by name.",
		Attributes: map[string]dschema.Attribute{
			"name":         dschema.StringAttribute{Required: true},
			"id":           dschema.StringAttribute{Computed: true},
			"source":       dschema.StringAttribute{Computed: true},
			"platform":     dschema.StringAttribute{Computed: true},
			"host_sources": dschema.MapAttribute{ElementType: types.StringType, Computed: true},
			"warm_vms":     dschema.Int64Attribute{Computed: true},
		},
	}
}

func (d *imageDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	d.c = clientOf(req.ProviderData)
}

func (d *imageDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m imageModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var img imageJSON
	if err := d.c.do(ctx, http.MethodGet, "/api/v1/images/"+seg(m.Name.ValueString()), nil, &img); err != nil {
		resp.Diagnostics.AddError("Finding the image "+m.Name.ValueString(), err.Error())
		return
	}
	if img.HostSources == nil {
		img.HostSources = map[string]string{}
	}
	m.HostSources = types.MapNull(types.StringType)
	m.fromAPI(img, &resp.Diagnostics)
	if m.HostSources.IsNull() {
		m.HostSources = types.MapValueMust(types.StringType, nil)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
