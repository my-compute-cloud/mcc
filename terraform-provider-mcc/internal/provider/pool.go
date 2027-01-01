package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// mcc_pool: a pool, the label a workflow names in runs-on, and the image its VMs boot from.

// maxSpillSeconds is the API's limit (control-plane/src/api/http.ts).
const maxSpillSeconds = 7 * 86400

// maxQueueTTLSeconds likewise.
const maxQueueTTLSeconds = 30 * 86400

type poolResource struct{ c *client }

func newPoolResource() resource.Resource { return &poolResource{} }

type poolModel struct {
	ID                types.String  `tfsdk:"id"`
	Name              types.String  `tfsdk:"name"`
	Label             types.String  `tfsdk:"label"`
	Isolation         types.String  `tfsdk:"isolation"`
	ImageID           types.String  `tfsdk:"image_id"`
	SpillAfterSeconds types.Int64   `tfsdk:"spill_after_seconds"`
	QueueTTLSeconds   types.Int64   `tfsdk:"queue_ttl_seconds"`
	JobCPUCores       types.Float64 `tfsdk:"job_cpu_cores"`
	JobMemoryMB       types.Int64   `tfsdk:"job_memory_mb"`
	VMCPUs            types.Int64   `tfsdk:"vm_cpus"`
	VMMemoryMB        types.Int64   `tfsdk:"vm_memory_mb"`
	VMSwapMB          types.Int64   `tfsdk:"vm_swap_mb"`
	PrivateReposOnly  types.Bool    `tfsdk:"private_repos_only"`
	KeepsPlace        types.Bool    `tfsdk:"keeps_place"`
}

// jobNeeds is the API's job_needs: what each GitHub job is expected to use, or nil for the default.
func (m *poolModel) jobNeeds() any {
	if m.JobCPUCores.IsNull() || m.JobMemoryMB.IsNull() {
		return nil
	}
	return map[string]any{"cpu_cores": m.JobCPUCores.ValueFloat64(), "memory_mb": m.JobMemoryMB.ValueInt64()}
}

// vmSize is the API's vm_size: how big each VM is, or nil for the size each host gives.
func (m *poolModel) vmSize() any {
	if m.VMCPUs.IsNull() || m.VMMemoryMB.IsNull() {
		return nil
	}
	return map[string]any{"cpus": m.VMCPUs.ValueInt64(), "memory_mb": m.VMMemoryMB.ValueInt64(), "swap_mb": m.VMSwapMB.ValueInt64()}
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
			"spill_after_seconds": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "How long work waits for the pool's highest priority hosts before it may go to a lower " +
					"one. Unset to wait for as long as it is queued.",
				Validators: []validator.Int64{int64validator.Between(0, maxSpillSeconds)},
			},
			"queue_ttl_seconds": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "How long the pool's tasks may wait in the queue before they expire, unless one says its own. " +
					"`0` for tasks that never expire. Unset for the default. GitHub's jobs do not expire here.",
				Validators: []validator.Int64{int64validator.Between(0, maxQueueTTLSeconds)},
			},
			"job_cpu_cores": schema.Float64Attribute{
				Optional: true,
				MarkdownDescription: "For a `host` pool: the CPUs each GitHub job is expected to use on average, such as `0.5`. " +
					"Set it with `job_memory_mb`. Unset for the default.",
				Validators: []validator.Float64{float64validator.AlsoRequires(path.MatchRoot("job_memory_mb"))},
			},
			"job_memory_mb": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "For a `host` pool: the memory in MB each GitHub job is expected to use at its peak.",
				Validators:          []validator.Int64{int64validator.AtLeast(1), int64validator.AlsoRequires(path.MatchRoot("job_cpu_cores"))},
			},
			"vm_cpus": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "For a `vm` pool: the CPUs each VM has. Set it with `vm_memory_mb`. Unset for the size each host gives. " +
					"A host gives VMs larger than its own size only with `vm_admit` `compute` in its policy.",
				Validators: []validator.Int64{int64validator.AtLeast(1), int64validator.AlsoRequires(path.MatchRoot("vm_memory_mb"))},
			},
			"vm_memory_mb": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "For a `vm` pool: the memory in MB each VM has, at least 1024.",
				Validators:          []validator.Int64{int64validator.AtLeast(1024), int64validator.AlsoRequires(path.MatchRoot("vm_cpus"))},
			},
			"vm_swap_mb": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "For a `vm` pool with a Linux image: the swap in MB each VM has. Unset for none.",
				Validators:          []validator.Int64{int64validator.AtLeast(1), int64validator.AlsoRequires(path.MatchRoot("vm_memory_mb"))},
			},
			"private_repos_only": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "For a `host` pool: run only jobs of private repositories. `false` unless set.",
			},
			"keeps_place": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "For a `host` pool: while one of its tasks waits for room on a host, nothing younger starts there, in a VM or on the host itself. `false` unless set.",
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
		if !m.VMCPUs.IsNull() || !m.VMMemoryMB.IsNull() || !m.VMSwapMB.IsNull() {
			resp.Diagnostics.AddError("A host pool has no VMs", "Leave out vm_cpus, vm_memory_mb and vm_swap_mb, or make the pool isolation = \"vm\".")
		}
		return
	}
	if !m.JobCPUCores.IsNull() || !m.JobMemoryMB.IsNull() || m.PrivateReposOnly.ValueBool() || m.KeepsPlace.ValueBool() {
		resp.Diagnostics.AddError("These settings are for a host pool", "Leave out job_cpu_cores, job_memory_mb, private_repos_only and keeps_place, or make the pool isolation = \"host\".")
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
	m.QueueTTLSeconds = types.Int64PointerValue(p.QueueTTLSeconds)
	m.JobCPUCores, m.JobMemoryMB = types.Float64Null(), types.Int64Null()
	if p.JobNeeds != nil {
		m.JobCPUCores, m.JobMemoryMB = types.Float64Value(p.JobNeeds.CPUCores), types.Int64Value(p.JobNeeds.MemoryMB)
	}
	m.VMCPUs, m.VMMemoryMB, m.VMSwapMB = types.Int64Null(), types.Int64Null(), types.Int64Null()
	if s := p.VMSize; s != nil {
		m.VMCPUs, m.VMMemoryMB = types.Int64Value(s.CPUs), types.Int64Value(s.MemoryMB)
		if s.SwapMB > 0 {
			m.VMSwapMB = types.Int64Value(s.SwapMB)
		}
	}
	m.PrivateReposOnly = types.BoolValue(p.PrivateReposOnly)
	m.KeepsPlace = types.BoolValue(p.KeepsPlace)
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
	}
	if !plan.ImageID.IsNull() {
		body["image_id"] = plan.ImageID.ValueString()
	}
	// With the pool and not after it, so that it never takes a job these would have kept out.
	if needs := plan.jobNeeds(); needs != nil {
		body["job_needs"] = needs
	}
	if size := plan.vmSize(); size != nil {
		body["vm_size"] = size
	}
	if plan.PrivateReposOnly.ValueBool() {
		body["private_repos_only"] = true
	}
	if plan.KeepsPlace.ValueBool() {
		body["keeps_place"] = true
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
	after := map[string]any{}
	if !plan.SpillAfterSeconds.IsNull() {
		after["spill_after_seconds"] = plan.SpillAfterSeconds.ValueInt64()
	}
	if !plan.QueueTTLSeconds.IsNull() {
		after["queue_ttl_seconds"] = plan.QueueTTLSeconds.ValueInt64()
	}
	if len(after) > 0 {
		if err := r.c.do(ctx, http.MethodPatch, "/api/v1/pools/"+seg(created.ID), after, nil); err != nil {
			resp.Diagnostics.AddError("Setting how long the pool's work waits", err.Error())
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
	if !plan.QueueTTLSeconds.Equal(state.QueueTTLSeconds) {
		// A null pointer, for the default, is sent as null.
		patch["queue_ttl_seconds"] = plan.QueueTTLSeconds.ValueInt64Pointer()
	}
	if !plan.JobCPUCores.Equal(state.JobCPUCores) || !plan.JobMemoryMB.Equal(state.JobMemoryMB) {
		patch["job_needs"] = plan.jobNeeds()
	}
	if !plan.VMCPUs.Equal(state.VMCPUs) || !plan.VMMemoryMB.Equal(state.VMMemoryMB) || !plan.VMSwapMB.Equal(state.VMSwapMB) {
		patch["vm_size"] = plan.vmSize()
	}
	if !plan.PrivateReposOnly.Equal(state.PrivateReposOnly) {
		patch["private_repos_only"] = plan.PrivateReposOnly.ValueBool()
	}
	if !plan.KeepsPlace.Equal(state.KeepsPlace) {
		patch["keeps_place"] = plan.KeepsPlace.ValueBool()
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
