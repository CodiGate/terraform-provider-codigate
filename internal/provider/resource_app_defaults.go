package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/codigate/terraform-provider-codigate/internal/client"
)

var (
	_ resource.ResourceWithImportState    = (*appDefaultsResource)(nil)
	_ resource.ResourceWithValidateConfig = (*appDefaultsResource)(nil)
)

const appDefaultsID = "workspace"

type appDefaultsResource struct{ resourceBase }

// defaultEdgeRulesModel holds the same fields as codigate_app_edge_rules, without the app.
type defaultEdgeRulesModel struct {
	AllowIPs           types.Set       `tfsdk:"allow_ips"`
	DenyIPs            types.Set       `tfsdk:"deny_ips"`
	AllowCountries     types.Set       `tfsdk:"allow_countries"`
	DenyCountries      types.Set       `tfsdk:"deny_countries"`
	PathRules          []pathRuleModel `tfsdk:"path_rules"`
	RateLimitPerMinute types.Int64     `tfsdk:"rate_limit_per_minute"`
	Ban                *banModel       `tfsdk:"ban"`
	Challenge          *challengeModel `tfsdk:"challenge"`
	Waf                *wafModel       `tfsdk:"waf"`
	ManagedRules       types.Bool      `tfsdk:"managed_rules"`
}

type appDefaultsModel struct {
	ID                  types.String           `tfsdk:"id"`
	IdentityProviderIDs types.List             `tfsdk:"identity_provider_ids"`
	Policy              *policyModel           `tfsdk:"policy"`
	EdgeRules           *defaultEdgeRulesModel `tfsdk:"edge_rules"`
}

func newAppDefaultsResource() resource.Resource { return &appDefaultsResource{} }

func (r *appDefaultsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_workspace_app_defaults"
}

// The login policy and edge rules take the schemas of codigate_app and codigate_app_edge_rules, so both stay in step.
func (r *appDefaultsResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	var app, edge resource.SchemaResponse
	(&appResource{}).Schema(ctx, resource.SchemaRequest{}, &app)
	(&edgeRulesResource{}).Schema(ctx, resource.SchemaRequest{}, &edge)
	rules := map[string]schema.Attribute{}
	for name, a := range edge.Schema.Attributes {
		switch name {
		case "id", "app_id", "advanced_allowed", "inactive":
			continue
		}
		rules[name] = a
	}
	resp.Schema = schema.Schema{
		Description: "Defaults for new apps in the workspace: the sign-in and edge rules every new app copies once when it is created (ADR 0058). " +
			"Changing or destroying this resource never changes existing apps. One per workspace; import with id \"workspace\".",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true, Description: `Always "workspace".`,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"identity_provider_ids": schema.ListAttribute{
				ElementType: types.StringType, Optional: true,
				Description: "Identity providers new apps sign in with, in order (1-10). Set together with policy; leave both out for no sign-in default.",
			},
			"policy": app.Schema.Attributes["policy"],
			"edge_rules": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Edge rules new apps start with: the same fields as codigate_app_edge_rules. Leave out for the standard rules.",
				Attributes:  rules,
			},
		},
	}
}

func (r *appDefaultsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg appDefaultsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.IdentityProviderIDs.IsNull() && cfg.Policy == nil {
		resp.Diagnostics.AddAttributeError(path.Root("policy"), "Missing policy", "identity_provider_ids needs a policy saying who may sign in.")
	}
	if cfg.IdentityProviderIDs.IsNull() && cfg.Policy != nil {
		resp.Diagnostics.AddAttributeError(path.Root("identity_provider_ids"), "Missing identity providers", "A policy needs identity_provider_ids.")
	}
	if e := cfg.EdgeRules; e != nil && e.Ban != nil && banNeverTriggers(e.Ban) {
		resp.Diagnostics.AddAttributeError(path.Root("edge_rules").AtName("ban"), "Ban never triggers", "Set after_rate_limits, after_failed_logins, after_waf_blocks or after_not_found above 0, or leave ban out.")
	}
}

func (e *defaultEdgeRulesModel) app() *edgeRulesModel {
	return &edgeRulesModel{
		AllowIPs: e.AllowIPs, DenyIPs: e.DenyIPs, AllowCountries: e.AllowCountries, DenyCountries: e.DenyCountries,
		PathRules: e.PathRules, RateLimitPerMinute: e.RateLimitPerMinute, Ban: e.Ban, Challenge: e.Challenge, Waf: e.Waf, ManagedRules: e.ManagedRules,
	}
}

func defaultEdgeRules(m *edgeRulesModel) *defaultEdgeRulesModel {
	return &defaultEdgeRulesModel{
		AllowIPs: m.AllowIPs, DenyIPs: m.DenyIPs, AllowCountries: m.AllowCountries, DenyCountries: m.DenyCountries,
		PathRules: m.PathRules, RateLimitPerMinute: m.RateLimitPerMinute, Ban: m.Ban, Challenge: m.Challenge, Waf: m.Waf, ManagedRules: m.ManagedRules,
	}
}

func (m *appDefaultsModel) body(ctx context.Context, diags *diag.Diagnostics) client.AppDefaults {
	var out client.AppDefaults
	if !m.IdentityProviderIDs.IsNull() {
		out.Access = &client.AppDefaultsAccess{IdentityProviders: listStrings(ctx, m.IdentityProviderIDs, diags), Policy: policyBody(ctx, m.Policy, diags)}
	}
	if m.EdgeRules != nil {
		rules := m.EdgeRules.app().rules(ctx, diags)
		out.EdgeRules = &rules
	}
	return out
}

func (m *appDefaultsModel) fill(d *client.AppDefaults) {
	m.ID = types.StringValue(appDefaultsID)
	m.IdentityProviderIDs = types.ListNull(types.StringType)
	var prior *policyModel
	if m.Policy != nil {
		prior = m.Policy
	}
	m.Policy = nil
	if d.Access != nil {
		m.IdentityProviderIDs = stringList(d.Access.IdentityProviders)
		m.Policy = policyState(prior, d.Access.Policy)
	}
	if d.EdgeRules == nil {
		m.EdgeRules = nil
		return
	}
	edge := &edgeRulesModel{}
	if m.EdgeRules != nil {
		edge = m.EdgeRules.app()
	}
	edge.fill(&client.EdgeRulesView{Rules: *d.EdgeRules})
	m.EdgeRules = defaultEdgeRules(edge)
}

func (r *appDefaultsResource) write(ctx context.Context, plan *appDefaultsModel, diags *diag.Diagnostics) bool {
	body := plan.body(ctx, diags)
	if diags.HasError() {
		return false
	}
	d, err := r.client.SetAppDefaults(ctx, body)
	if err != nil {
		apiError(diags, "set app defaults", err)
		return false
	}
	plan.fill(d)
	return true
}

func (r *appDefaultsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan appDefaultsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() && r.write(ctx, &plan, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *appDefaultsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state appDefaultsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	d, err := r.client.AppDefaults(ctx)
	if err != nil {
		apiError(&resp.Diagnostics, "read app defaults", err)
		return
	}
	state.fill(d)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *appDefaultsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan appDefaultsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !resp.Diagnostics.HasError() && r.write(ctx, &plan, &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *appDefaultsResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	if _, err := r.client.SetAppDefaults(ctx, client.AppDefaults{}); err != nil {
		apiError(&resp.Diagnostics, "clear app defaults", err)
	}
}

func (r *appDefaultsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != appDefaultsID {
		resp.Diagnostics.AddError("Unexpected import id", `Import codigate_workspace_app_defaults with id "workspace".`)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), appDefaultsID)...)
}
