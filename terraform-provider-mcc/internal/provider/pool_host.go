package provider

import (
	"context"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// mcc_pool_host: a host's place in a pool, and how much the pool prefers it.

// maxPriority is the API's limit either way (control-plane/src/api/http.ts).
const maxPriority = 1_000_000

type poolHostResource struct{ c *client }

func newPoolHostResource() resource.Resource { return &poolHostResource{} }

type poolHostModel struct {
	ID       types.String `tfsdk:"id"`
	PoolID   types.String `tfsdk:"pool_id"`
	HostID   types.String `tfsdk:"host_id"`
	Priority types.Int64  `tfsdk:"priority"`
}

func (r *poolHostResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_pool_host"
}

func (r *poolHostResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Puts an enrolled host in a pool, so that it is given the pool's work and its share of the pool's warm VMs. " +
			"The token must be able to manage both the host and the pool.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`POOL_ID/HOST_ID`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"pool_id": schema.StringAttribute{Required: true, PlanModifiers: replace},
			"host_id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The host's id; `data \"mcc_host\"` finds it by name.",
				PlanModifiers:       replace,
			},
			"priority": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(0),
				MarkdownDescription: "Higher is preferred. The pool's work, and its warm VMs, go to the highest priority among " +
					"its hosts that would take them. 0 unless set.",
				Validators: []validator.Int64{int64validator.Between(-maxPriority, maxPriority)},
			},
		},
	}
}

func (r *poolHostResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientOf(req.ProviderData)
}

func (m poolHostModel) path() string {
	return "/api/v1/pools/" + seg(m.PoolID.ValueString()) + "/hosts/" + seg(m.HostID.ValueString())
}

// read sets m's priority from the pool, and reports whether the host is in it.
func (r *poolHostResource) read(ctx context.Context, m *poolHostModel) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	var p poolJSON
	if err := r.c.do(ctx, http.MethodGet, "/api/v1/pools/"+seg(m.PoolID.ValueString()), nil, &p); err != nil {
		if isNotFound(err) {
			return false, diags
		}
		diags.AddError("Reading the pool's hosts", err.Error())
		return false, diags
	}
	for _, h := range p.Hosts {
		if h.ID == m.HostID.ValueString() || h.Name == m.HostID.ValueString() {
			// An import may name them; the state keeps ids, as the configuration gives them.
			m.PoolID = types.StringValue(p.ID)
			m.HostID = types.StringValue(h.ID)
			m.ID = types.StringValue(p.ID + "/" + h.ID)
			m.Priority = types.Int64Value(h.Priority)
			return true, diags
		}
	}
	return false, diags
}

func (r *poolHostResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan poolHostModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.c.do(ctx, http.MethodPut, plan.path(), nil, nil); err != nil {
		resp.Diagnostics.AddError("Putting the host in the pool", err.Error())
		return
	}
	plan.ID = types.StringValue(plan.PoolID.ValueString() + "/" + plan.HostID.ValueString())
	if p := plan.Priority.ValueInt64(); p != 0 {
		if err := r.c.do(ctx, http.MethodPatch, plan.path(), map[string]any{"priority": p}, nil); err != nil {
			resp.Diagnostics.AddError("Setting the host's priority in the pool", err.Error())
			plan.Priority = types.Int64Value(0)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *poolHostResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state poolHostModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, diags := r.read(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if diags.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *poolHostResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan poolHostModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Only the priority changes in place; the pool and the host make a new one.
	if err := r.c.do(ctx, http.MethodPatch, plan.path(), map[string]any{"priority": plan.Priority.ValueInt64()}, nil); err != nil {
		resp.Diagnostics.AddError("Changing the host's priority in the pool", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *poolHostResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state poolHostModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.c.do(ctx, http.MethodDelete, state.path(), nil, nil); err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Taking the host out of the pool", err.Error())
	}
}

// ImportState takes POOL/HOST, each an id or a name.
func (r *poolHostResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	pool, host, ok := strings.Cut(req.ID, "/")
	if !ok || pool == "" || host == "" {
		resp.Diagnostics.AddError("Importing a pool's host", "Give it as POOL/HOST, by id or name.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("pool_id"), pool)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("host_id"), host)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// data "mcc_host": an enrolled host, by name. Hosts join a cloud by enrolling their agent, so
// Terraform finds them rather than makes them.

type hostDataSource struct{ c *client }

func newHostDataSource() datasource.DataSource { return &hostDataSource{} }

type hostModel struct {
	Name         types.String `tfsdk:"name"`
	ID           types.String `tfsdk:"id"`
	PlatformOS   types.String `tfsdk:"platform_os"`
	PlatformArch types.String `tfsdk:"platform_arch"`
	Connected    types.Bool   `tfsdk:"connected"`
	Pools        types.List   `tfsdk:"pools"`
}

func (d *hostDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_host"
}

func (d *hostDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dschema.Schema{
		MarkdownDescription: "An enrolled host, found by name. A name two hosts share is refused; use the id.",
		Attributes: map[string]dschema.Attribute{
			"name":          dschema.StringAttribute{Required: true},
			"id":            dschema.StringAttribute{Computed: true},
			"platform_os":   dschema.StringAttribute{Computed: true, MarkdownDescription: "`darwin` or `linux`, once the agent has said."},
			"platform_arch": dschema.StringAttribute{Computed: true},
			"connected":     dschema.BoolAttribute{Computed: true},
			"pools":         dschema.ListAttribute{ElementType: types.StringType, Computed: true, MarkdownDescription: "The names of the pools it is in."},
		},
	}
}

func (d *hostDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	d.c = clientOf(req.ProviderData)
}

func (d *hostDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m hostModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var h hostJSON
	if err := d.c.do(ctx, http.MethodGet, "/api/v1/hosts/"+seg(m.Name.ValueString()), nil, &h); err != nil {
		resp.Diagnostics.AddError("Finding the host "+m.Name.ValueString(), err.Error())
		return
	}
	m.ID = types.StringValue(h.ID)
	m.PlatformOS = types.StringPointerValue(h.PlatformOS)
	m.PlatformArch = types.StringPointerValue(h.PlatformArch)
	m.Connected = types.BoolValue(h.Connected)
	pools, diags := types.ListValueFrom(ctx, types.StringType, append([]string{}, h.Pools...))
	resp.Diagnostics.Append(diags...)
	m.Pools = pools
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
