package provider

import (
	"context"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// mcc_subscription: where a cloud's events are sent, a Slack channel or an address of yours.
//
// A Slack webhook's address lets whoever has it post to the channel, and a state is often kept
// in a repository. So url and secret are write-only: Terraform hands them over and keeps
// neither, and url_version and secret_version say when there is a new one to hand over.

type subscriptionResource struct{ c *client }

func newSubscriptionResource() resource.Resource { return &subscriptionResource{} }

type subscriptionModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	URL           types.String `tfsdk:"url"`
	URLVersion    types.Int64  `tfsdk:"url_version"`
	Secret        types.String `tfsdk:"secret"`
	SecretVersion types.Int64  `tfsdk:"secret_version"`
	Format        types.String `tfsdk:"format"`
	Problems      types.Set    `tfsdk:"problems"`
	Destination   types.String `tfsdk:"destination"`
}

type subscriptionJSON struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Destination string    `json:"destination"`
	Format      string    `json:"format"`
	Problems    *[]string `json:"problems"`
}

func (r *subscriptionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_subscription"
}

func (r *subscriptionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Where a cloud's events are sent: what goes wrong in it, and when that is over.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:   true,
				Validators: []validator.String{stringvalidator.LengthBetween(1, 100)},
			},
			"url": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				WriteOnly: true,
				MarkdownDescription: "A Slack incoming webhook, or an `https` address of yours. It is sent to the control plane and " +
					"kept in neither the plan nor the state, so it is needed only to make the subscription and when " +
					"`url_version` changes.",
			},
			"url_version": schema.Int64Attribute{
				Required:            true,
				MarkdownDescription: "Any number. Change it when `url` changes: Terraform cannot see that by itself.",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"secret": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				WriteOnly: true,
				MarkdownDescription: "For the `json` format: what deliveries are signed with, 32 to 200 characters. Kept in neither " +
					"the plan nor the state, as `url`.",
				Validators: []validator.String{stringvalidator.LengthBetween(32, 200)},
			},
			"secret_version": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "For the `json` format: any number. Change it when `secret` changes.",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"format": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "`slack` or `json`. Unless set, `slack` for an address at `hooks.slack.com` and `json` for any " +
					"other. Changing it makes a new subscription.",
				Validators:    []validator.String{stringvalidator.OneOf("slack", "json")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()},
			},
			"problems": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "The codes of the problems to send, such as `demand_waiting`. Unset for every error, and work " +
					"that waits for a slot.",
				Validators: []validator.Set{setvalidator.SizeAtLeast(1)},
			},
			"destination": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The host `url` is at, which is all of it that can be read back.",
			},
		},
	}
}

func (r *subscriptionResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientOf(req.ProviderData)
}

// ModifyPlan says at plan when a write-only value is needed and not given, and that the
// destination is not known when there is a new url.
func (r *subscriptionResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var cfg, plan, state subscriptionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	// Made anew also where its format changes, which is known here only by comparing.
	creating := req.State.Raw.IsNull()
	if !creating {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		creating = !plan.Format.IsUnknown() && !plan.Format.Equal(state.Format)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if creating || !plan.URLVersion.Equal(state.URLVersion) {
		if cfg.URL.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("url"), "The subscription's url is needed",
				"It is not kept in the state, so give it to make the subscription and whenever url_version changes.")
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("destination"), types.StringUnknown())...)
	} else {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("destination"), state.Destination)...)
	}

	format := plan.Format
	// A new address may be of the other kind, unless the format is named: that is another subscription.
	if !creating && cfg.Format.IsNull() && !plan.URLVersion.Equal(state.URLVersion) && !cfg.URL.IsNull() && !cfg.URL.IsUnknown() {
		if f := formatOf(cfg.URL.ValueString()); f != state.Format.ValueString() {
			format, creating = types.StringValue(f), true
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("format"), format)...)
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root("format"))
		}
	}
	if format.IsUnknown() && !cfg.URL.IsNull() && !cfg.URL.IsUnknown() {
		format = types.StringValue(formatOf(cfg.URL.ValueString()))
	}
	switch format.ValueString() {
	case "slack":
		if !cfg.Secret.IsNull() || !cfg.SecretVersion.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("secret"), "Slack checks no signature", "Leave out secret and secret_version.")
		}
	case "json":
		// One the control plane made would be lost: the state is the only place to put it.
		if cfg.SecretVersion.IsNull() || (cfg.Secret.IsNull() && (creating || !plan.SecretVersion.Equal(state.SecretVersion))) {
			resp.Diagnostics.AddAttributeError(path.Root("secret"), "A json subscription needs a secret",
				"Deliveries are signed with it. Give secret and secret_version; secret is not kept in the state, so give it again whenever secret_version changes.")
		}
	}
}

// formatOf is the format the control plane gives an address when none is named.
func formatOf(address string) string {
	if u, err := url.Parse(address); err == nil && u.Hostname() == "hooks.slack.com" {
		return "slack"
	}
	return "json"
}

// set puts what the API said of the subscription into m.
func (m *subscriptionModel) set(ctx context.Context, s subscriptionJSON) (diags diag.Diagnostics) {
	m.ID = types.StringValue(s.ID)
	m.Name = types.StringValue(s.Name)
	m.Format = types.StringValue(s.Format)
	m.Destination = types.StringValue(s.Destination)
	m.Problems = types.SetNull(types.StringType)
	if s.Problems != nil {
		m.Problems, diags = types.SetValueFrom(ctx, types.StringType, *s.Problems)
	}
	// Never in the state, whatever the configuration said.
	m.URL, m.Secret = types.StringNull(), types.StringNull()
	return diags
}

// problems is the API's problems: the codes, or nil for the default.
func (m *subscriptionModel) problems(ctx context.Context) (any, diag.Diagnostics) {
	if m.Problems.IsNull() {
		return nil, nil
	}
	var codes []string
	diags := m.Problems.ElementsAs(ctx, &codes, false)
	return codes, diags
}

func (r *subscriptionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var cfg, plan subscriptionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	codes, diags := plan.problems(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := map[string]any{"name": plan.Name.ValueString(), "url": cfg.URL.ValueString(), "problems": codes}
	if !plan.Format.IsUnknown() && !plan.Format.IsNull() {
		body["format"] = plan.Format.ValueString()
	}
	if !cfg.Secret.IsNull() {
		body["secret"] = cfg.Secret.ValueString()
	}
	var made subscriptionJSON
	if err := r.c.do(ctx, http.MethodPost, "/api/v1/subscriptions", body, &made); err != nil {
		resp.Diagnostics.AddError("Creating the subscription", err.Error())
		return
	}
	resp.Diagnostics.Append(plan.set(ctx, made)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *subscriptionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state subscriptionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var s subscriptionJSON
	if err := r.c.do(ctx, http.MethodGet, "/api/v1/subscriptions/"+seg(state.ID.ValueString()), nil, &s); err != nil {
		if isNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Reading the subscription", err.Error())
		return
	}
	resp.Diagnostics.Append(state.set(ctx, s)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *subscriptionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var cfg, plan, state subscriptionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	codes, diags := plan.problems(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	patch := map[string]any{"name": plan.Name.ValueString(), "problems": codes}
	if !plan.URLVersion.Equal(state.URLVersion) {
		patch["url"] = cfg.URL.ValueString()
	}
	if !plan.SecretVersion.Equal(state.SecretVersion) && !cfg.Secret.IsNull() {
		patch["secret"] = cfg.Secret.ValueString()
	}
	var s subscriptionJSON
	if err := r.c.do(ctx, http.MethodPatch, "/api/v1/subscriptions/"+seg(state.ID.ValueString()), patch, &s); err != nil {
		resp.Diagnostics.AddError("Changing the subscription", err.Error())
		return
	}
	resp.Diagnostics.Append(plan.set(ctx, s)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *subscriptionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state subscriptionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.c.do(ctx, http.MethodDelete, "/api/v1/subscriptions/"+seg(state.ID.ValueString()), nil, nil)
	if err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Removing the subscription", err.Error())
	}
}

// ImportState takes the subscription's id or name.
func (r *subscriptionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
