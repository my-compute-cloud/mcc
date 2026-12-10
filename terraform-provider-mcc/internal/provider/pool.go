package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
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

// mcc_pool: a pool, the label a workflow names in runs-on, and how many VMs it keeps warm.

// The API's limits (control-plane/src/scheduler/warm.ts and src/api/http.ts).
const (
	maxWarmVMs      = 8
	maxSpillSeconds = 7 * 86400
)

type poolResource struct{ c *client }

func newPoolResource() resource.Resource { return &poolResource{} }

type poolModel struct {
	ID                types.String `tfsdk:"id"`
	Name              types.String `tfsdk:"name"`
	Label             types.String `tfsdk:"label"`
	Isolation         types.String `tfsdk:"isolation"`
	ImageID           types.String `tfsdk:"image_id"`
	WarmVMs           types.Int64  `tfsdk:"warm_vms"`
	SpillAfterSeconds types.Int64  `tfsdk:"spill_after_seconds"`
}

func (r *poolResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_pool"
}

func (r *poolResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A pool: the hosts that take the work of a `runs-on` label, and the image their VMs boot from.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:   true,
				Validators: []validator.String{stringvalidator.LengthBetween(1, 100)},
			},
			"label": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The label a workflow names in `runs-on`. It cannot be one of GitHub's own runners' " +
					"(`ubuntu-latest`, `macos-15`, ...). Changing it makes a new pool.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"isolation": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("vm"),
				MarkdownDescription: "`vm` (the default) runs work in a VM booted from `image_id`; `host` runs it on the host itself. Changing it makes a new pool.",
				Validators:          []validator.String{stringvalidator.OneOf("vm", "host")},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"image_id": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "The id of the image the pool's VMs boot from. Required for a `vm` pool; a `host` pool has none.",
			},
			"warm_vms": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(0),
				MarkdownDescription: "How many VMs of the image the pool's hosts keep booted and waiting, in all, so that a job " +
					"starts without waiting for a boot. 0 to 8. The control plane divides them among the pool's hosts, each " +
					"keeping no more than the `warm_vms` its owner's policy allows.",
				Validators: []validator.Int64{int64validator.Between(0, maxWarmVMs)},
			},
			"spill_after_seconds": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "How long work waits for the pool's highest priority hosts before it may go to a lower " +
					"one. Unset to wait for as long as it is queued.",
				Validators: []validator.Int64{int64validator.Between(0, maxSpillSeconds)},
			},
		},
	}
}

func (r *poolResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientOf(req.ProviderData)
}

// ValidateConfig says at plan what the API would refuse at apply.
func (r *poolResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m poolModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Isolation.IsUnknown() {
		return
	}
	if m.Isolation.ValueString() == "host" {
		if !m.ImageID.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("image_id"), "A host pool has no image", "Leave image_id out, or make the pool isolation = \"vm\".")
		}
		if !m.WarmVMs.IsNull() && !m.WarmVMs.IsUnknown() && m.WarmVMs.ValueInt64() > 0 {
			resp.Diagnostics.AddAttributeError(path.Root("warm_vms"), "A host pool has no image to keep warm VMs of", "Leave warm_vms out of a host pool.")
		}
		return
	}
	if m.ImageID.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("image_id"), "A VM pool needs an image", "Give image_id, or make the pool isolation = \"host\".")
	}
}

func (r *poolResource) read(ctx context.Context, id string, m *poolModel) (found bool, diags diag.Diagnostics) {
	var p poolJSON
	if err := r.c.do(ctx, http.MethodGet, "/api/v1/pools/"+seg(id), nil, &p); err != nil {
		if isNotFound(err) {
			return false, diags
		}
		diags.AddError("Reading the pool", err.Error())
		return false, diags
	}
	m.ID = types.StringValue(p.ID)
	m.Name = types.StringValue(p.Name)
	m.Label = types.StringValue(p.Label)
	m.Isolation = types.StringValue(p.Isolation)
	m.WarmVMs = types.Int64Value(p.WarmVMs)
	if p.Image != nil {
		m.ImageID = types.StringValue(p.Image.ID)
	} else {
		m.ImageID = types.StringNull()
	}
	if p.SpillAfterSeconds != nil {
		m.SpillAfterSeconds = types.Int64Value(*p.SpillAfterSeconds)
	} else {
		m.SpillAfterSeconds = types.Int64Null()
	}
	return true, diags
}

func (r *poolResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan poolModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := map[string]any{
		"name":      plan.Name.ValueString(),
		"label":     plan.Label.ValueString(),
		"isolation": plan.Isolation.ValueString(),
		"warm_vms":  plan.WarmVMs.ValueInt64(),
	}
	if !plan.ImageID.IsNull() {
		body["image_id"] = plan.ImageID.ValueString()
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := r.c.do(ctx, http.MethodPost, "/api/v1/pools", body, &created); err != nil {
		resp.Diagnostics.AddError("Creating the pool", err.Error())
		return
	}
	// The pool exists from here, so it is in the state even if what follows fails.
	plan.ID = types.StringValue(created.ID)
	if !plan.SpillAfterSeconds.IsNull() {
		body := map[string]any{"spill_after_seconds": plan.SpillAfterSeconds.ValueInt64()}
		if err := r.c.do(ctx, http.MethodPatch, "/api/v1/pools/"+seg(created.ID), body, nil); err != nil {
			resp.Diagnostics.AddError("Setting the pool's spill_after_seconds", err.Error())
		}
	}
	r.finish(ctx, created.ID, &plan, &resp.State, &resp.Diagnostics)
}

func (r *poolResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state poolModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, diags := r.read(ctx, state.ID.ValueString(), &state)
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

func (r *poolResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state poolModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	p := "/api/v1/pools/" + seg(id)
	patch := map[string]any{}
	if !plan.Name.Equal(state.Name) {
		patch["name"] = plan.Name.ValueString()
	}
	if !plan.SpillAfterSeconds.Equal(state.SpillAfterSeconds) {
		if plan.SpillAfterSeconds.IsNull() {
			patch["spill_after_seconds"] = nil
		} else {
			patch["spill_after_seconds"] = plan.SpillAfterSeconds.ValueInt64()
		}
	}
	if len(patch) > 0 {
		if err := r.c.do(ctx, http.MethodPatch, p, patch, nil); err != nil {
			resp.Diagnostics.AddError("Changing the pool", err.Error())
			return
		}
	}
	if !plan.ImageID.Equal(state.ImageID) && !plan.ImageID.IsNull() {
		if err := r.c.do(ctx, http.MethodPut, p+"/image", map[string]any{"image_id": plan.ImageID.ValueString()}, nil); err != nil {
			resp.Diagnostics.AddError("Changing the pool's image", err.Error())
			return
		}
	}
	if !plan.WarmVMs.Equal(state.WarmVMs) {
		if err := r.c.do(ctx, http.MethodPut, p+"/warm", map[string]any{"warm_vms": plan.WarmVMs.ValueInt64()}, nil); err != nil {
			resp.Diagnostics.AddError("Changing the pool's warm VMs", err.Error())
			return
		}
	}
	r.finish(ctx, id, &plan, &resp.State, &resp.Diagnostics)
}

// finish reads the pool back into m and saves it as the state.
func (r *poolResource) finish(ctx context.Context, id string, m *poolModel, state interface {
	Set(context.Context, any) diag.Diagnostics
}, diags *diag.Diagnostics) {
	found, d := r.read(ctx, id, m)
	diags.Append(d...)
	if !found && !d.HasError() {
		diags.AddError("The pool is gone", "The control plane has no pool "+id+" just after it was written.")
	}
	diags.Append(state.Set(ctx, m)...)
}

func (r *poolResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state poolModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.c.do(ctx, http.MethodDelete, "/api/v1/pools/"+seg(state.ID.ValueString()), nil, nil)
	if err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Removing the pool", err.Error())
	}
}

// ImportState takes the pool's id or name.
func (r *poolResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
