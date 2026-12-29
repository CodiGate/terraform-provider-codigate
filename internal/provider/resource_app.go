package provider

import (
	"context"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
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

	"github.com/codigate/terraform-provider-codigate/internal/client"
)

var (
	_ resource.ResourceWithImportState    = (*appResource)(nil)
	_ resource.ResourceWithValidateConfig = (*appResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*appResource)(nil)
)

type appResource struct{ resourceBase }

type policyModel struct {
	Everyone     types.Bool `tfsdk:"everyone"`
	Emails       types.Set  `tfsdk:"emails"`
	EmailDomains types.Set  `tfsdk:"email_domains"`
	Groups       types.Set  `tfsdk:"groups"`
	IdpGroups    types.Map  `tfsdk:"idp_groups"`
	IdpRules     types.Map  `tfsdk:"idp_rules"`
}

type appModel struct {
	ID                  types.String `tfsdk:"id"`
	Name                types.String `tfsdk:"name"`
	Hostname            types.String `tfsdk:"hostname"`
	AgentID             types.String `tfsdk:"agent_id"`
	Enabled             types.Bool   `tfsdk:"enabled"`
	Access              types.String `tfsdk:"access"`
	IdentityProviderID  types.String `tfsdk:"identity_provider_id"`
	IdentityProviderIDs types.List   `tfsdk:"identity_provider_ids"`
	Policy              *policyModel `tfsdk:"policy"`
	ServiceTokenIDs     types.Set    `tfsdk:"service_token_ids"`
	BypassPaths         types.Set    `tfsdk:"bypass_paths"`
	RedirectHostnames   types.Set    `tfsdk:"redirect_hostnames"`
	AlertsMuted         types.Bool   `tfsdk:"alerts_muted"`
	HSTS                types.Bool   `tfsdk:"hsts"`
	CreatedAt           types.String `tfsdk:"created_at"`
}

func newAppResource() resource.Resource { return &appResource{} }

func (r *appResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_app"
}

func (r *appResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An app: a hostname Codigate serves through an agent, with who may reach it. Import by id (app_...) or by hostname.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "App id.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Display name (at most 100 characters).",
				Validators:  []validator.String{stringCheck{desc: "1-100 characters", check: lengthCheck(1, 100)}},
			},
			"hostname": schema.StringAttribute{
				Required:    true,
				Description: "Public hostname, lowercase without a trailing dot. It must be under the workspace's app domain or a verified custom domain.",
				Validators:  []validator.String{lowercaseHostname},
			},
			"agent_id": schema.StringAttribute{
				Required:    true,
				Description: "Id of the agent that reaches the origin.",
			},
			"enabled": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(true),
				Description: "Whether the app serves traffic. Defaults to true.",
			},
			"access": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("protected"),
				Description: "protected (sign-in through identity_provider_id or identity_provider_ids, and policy) or public (no sign-in; paid plans with a verified custom domain). Defaults to protected.",
				Validators:  []validator.String{oneOf("protected", "public")},
			},
			"identity_provider_id": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Identity provider users sign in with. Required together with policy for protected access; an app without one is not live yet. Set this or identity_provider_ids; with identity_provider_ids it is the first of the list.",
			},
			"identity_provider_ids": schema.ListAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Description: "Identity providers users may sign in with, in the order the sign-in page lists them (1-10, no duplicates). Set this or identity_provider_id; with identity_provider_id it holds just that one. With more than one, the edge uses a live session at any of them or shows a picker.",
			},
			"policy": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Who may sign in. At least one rule must allow someone.",
				Attributes: map[string]schema.Attribute{
					"everyone": schema.BoolAttribute{
						Optional:    true,
						Computed:    true,
						Default:     booldefault.StaticBool(false),
						Description: "Allow everyone who can sign in at the identity provider.",
					},
					"emails": schema.SetAttribute{
						ElementType: types.StringType,
						Optional:    true,
						Description: "Allowed email addresses (lowercase).",
						Validators:  []validator.Set{lowercaseSet},
					},
					"email_domains": schema.SetAttribute{
						ElementType: types.StringType,
						Optional:    true,
						Description: "Allowed email domains (lowercase), for example example.com.",
						Validators:  []validator.Set{lowercaseSet},
					},
					"groups": schema.SetAttribute{
						ElementType: types.StringType,
						Optional:    true,
						Description: "Allowed groups from the groups claim of the first identity provider (OIDC and workspace members; for members the groups are the roles owner, admin and viewer).",
					},
					"idp_groups": schema.MapAttribute{
						ElementType: types.SetType{ElemType: types.StringType},
						Optional:    true,
						Description: "Allowed groups at the other identity providers: a map from an identity provider id in identity_provider_ids (not the first) to group names. Emails and email domains count for every provider.",
					},
					"idp_rules": schema.MapNestedAttribute{
						Optional: true,
						Description: "One rule per identity provider (ADR 0051): a map from an identity provider id in identity_provider_ids (the first included) to who may sign in through it. " +
							"A login is allowed when the rule of the provider it came from matches; a provider without a rule lets nobody in. " +
							"With idp_rules, leave everyone, emails, email_domains, groups and idp_groups out. Needs a control plane with idp_rules switched on.",
						NestedObject: schema.NestedAttributeObject{
							Attributes: map[string]schema.Attribute{
								"everyone": schema.BoolAttribute{
									Optional:    true,
									Description: "Allow everyone who can sign in at this identity provider (OIDC and workspace members).",
								},
								"emails": schema.SetAttribute{
									ElementType: types.StringType,
									Optional:    true,
									Description: "Allowed email addresses (lowercase; OIDC and email codes).",
									Validators:  []validator.Set{lowercaseSet},
								},
								"email_domains": schema.SetAttribute{
									ElementType: types.StringType,
									Optional:    true,
									Description: "Allowed email domains (lowercase; OIDC and email codes), for example example.com.",
									Validators:  []validator.Set{lowercaseSet},
								},
								"groups": schema.SetAttribute{
									ElementType: types.StringType,
									Optional:    true,
									Description: "Allowed groups from the provider's groups claim (OIDC), or roles owner, admin and viewer (workspace members).",
								},
								"subjects": schema.SetAttribute{
									ElementType: types.StringType,
									Optional:    true,
									Description: "Allowed exact subjects (sub, 1-256 bytes), for example user:12 for one workspace member.",
								},
							},
						},
					},
				},
			},
			"service_token_ids": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Description: "Service tokens that may call the app without signing in (protected access only).",
			},
			"bypass_paths": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Validators:  []validator.Set{notEmptySet{}},
				Description: "Path prefixes served without sign-in, for example /healthz (at most 20, protected access only; leave it out for none; paid plans with a verified custom domain covering the hostname).",
			},
			"redirect_hostnames": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Validators:  []validator.Set{notEmptySet{}, lowercaseSet},
				Description: "Extra hostnames the edge answers with a permanent redirect (308) to `hostname`, keeping path and query, for example www.example.com or an old domain (at most 10; leave it out for none). Each must be covered by a verified custom domain of the workspace and may not be the hostname or a redirect hostname of any app. The edge issues a certificate for it and applies the app's IP, country, path, rate-limit and ban rules, but never contacts the origin and asks for no sign-in.",
			},
			"alerts_muted": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "Mute this app's traffic alerts (5xx share and no traffic; see `codigate_workspace_alerts`). Origin health alerts are not affected. Defaults to false.",
			},
			"hsts": schema.BoolAttribute{
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
				Description: "The edge adds `Strict-Transport-Security: max-age=31536000` (this hostname only: no includeSubDomains, no preload) to the app's HTTPS responses that carry none; a header the app sends itself wins. Browsers then refuse plain HTTP for this name for a year, also after turning it off. Applied once every edge supports it. Defaults to false.",
			},
			"created_at": schema.StringAttribute{
				Computed:      true,
				Description:   "Creation time (RFC 3339).",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *appResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg appModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Access.ValueString() == "public" {
		for _, a := range []struct {
			name string
			set  bool
		}{
			{"identity_provider_id", !cfg.IdentityProviderID.IsNull()},
			{"identity_provider_ids", !cfg.IdentityProviderIDs.IsNull()},
			{"policy", cfg.Policy != nil},
			{"service_token_ids", !cfg.ServiceTokenIDs.IsNull()},
			{"bypass_paths", !cfg.BypassPaths.IsNull()},
		} {
			if a.set {
				resp.Diagnostics.AddAttributeError(path.Root(a.name), "Not used for public apps", a.name+" only applies to protected access; a public app has no sign-in.")
			}
		}
		return
	}
	if !cfg.IdentityProviderID.IsNull() && !cfg.IdentityProviderIDs.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("identity_provider_ids"), "Conflicting identity providers", "Set identity_provider_id or identity_provider_ids, not both.")
		return
	}
	hasIdp := !cfg.IdentityProviderID.IsNull() || !cfg.IdentityProviderIDs.IsNull()
	if hasIdp && cfg.Policy == nil {
		resp.Diagnostics.AddAttributeError(path.Root("policy"), "Missing policy", "A protected app with an identity provider needs a policy saying who may sign in.")
	}
	if !hasIdp && cfg.Policy != nil {
		resp.Diagnostics.AddAttributeError(path.Root("identity_provider_id"), "Missing identity provider", "A policy needs identity_provider_id or identity_provider_ids.")
	}
	ids, idsKnown := knownStrings(cfg.IdentityProviderIDs)
	if !cfg.IdentityProviderIDs.IsNull() && !cfg.IdentityProviderIDs.IsUnknown() {
		if n := len(cfg.IdentityProviderIDs.Elements()); n < 1 || n > 10 {
			resp.Diagnostics.AddAttributeError(path.Root("identity_provider_ids"), "Wrong number of identity providers", "identity_provider_ids takes 1 to 10 identity providers.")
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				resp.Diagnostics.AddAttributeError(path.Root("identity_provider_ids"), "Duplicate identity provider", id+" is listed more than once.")
			}
			seen[id] = true
		}
	}
	if cfg.Policy != nil {
		validateIdpRules(&cfg, ids, idsKnown, resp)
	}
	if cfg.Policy == nil || cfg.Policy.IdpGroups.IsNull() || cfg.Policy.IdpGroups.IsUnknown() || (!cfg.IdentityProviderIDs.IsNull() && !idsKnown) {
		return
	}
	others := map[string]bool{}
	if len(ids) > 1 {
		for _, id := range ids[1:] {
			others[id] = true
		}
	}
	for id, v := range cfg.Policy.IdpGroups.Elements() {
		if g, ok := v.(types.Set); ok && !g.IsUnknown() && len(g.Elements()) == 0 {
			resp.Diagnostics.AddAttributeError(path.Root("policy").AtName("idp_groups"), "No groups", "Leave "+id+" out of idp_groups instead of giving it no groups.")
		}
		if !others[id] {
			resp.Diagnostics.AddAttributeError(path.Root("policy").AtName("idp_groups"), "Unknown identity provider in idp_groups",
				id+" is not one of identity_provider_ids after the first; groups at the first identity provider go in policy.groups.")
		}
	}
}

// validateIdpRules checks policy.idp_rules: no shared fields next to it, only the app's providers, no empty rules.
func validateIdpRules(cfg *appModel, ids []string, idsKnown bool, resp *resource.ValidateConfigResponse) {
	rules := cfg.Policy.IdpRules
	if rules.IsNull() || rules.IsUnknown() {
		return
	}
	at := path.Root("policy").AtName("idp_rules")
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"everyone", !cfg.Policy.Everyone.IsNull() && !cfg.Policy.Everyone.IsUnknown() && cfg.Policy.Everyone.ValueBool()},
		{"emails", !cfg.Policy.Emails.IsNull()},
		{"email_domains", !cfg.Policy.EmailDomains.IsNull()},
		{"groups", !cfg.Policy.Groups.IsNull()},
		{"idp_groups", !cfg.Policy.IdpGroups.IsNull()},
	} {
		if f.set {
			resp.Diagnostics.AddAttributeError(path.Root("policy").AtName(f.name), "Conflicts with idp_rules",
				"With policy.idp_rules, put "+f.name+" in the rule of each identity provider and leave policy."+f.name+" out.")
		}
	}
	var allowed map[string]bool
	switch {
	case !cfg.IdentityProviderIDs.IsNull():
		if idsKnown {
			allowed = map[string]bool{}
			for _, id := range ids {
				allowed[id] = true
			}
		}
	case !cfg.IdentityProviderID.IsNull() && !cfg.IdentityProviderID.IsUnknown():
		allowed = map[string]bool{cfg.IdentityProviderID.ValueString(): true}
	}
	for id, v := range rules.Elements() {
		if allowed != nil && !allowed[id] {
			resp.Diagnostics.AddAttributeError(at, "Unknown identity provider in idp_rules", id+" is not one of the app's identity providers.")
		}
		obj, ok := v.(types.Object)
		if !ok || obj.IsUnknown() || obj.IsNull() {
			continue
		}
		empty := true
		for name, a := range obj.Attributes() {
			if a.IsUnknown() {
				empty = false
				continue
			}
			if a.IsNull() {
				continue
			}
			switch x := a.(type) {
			case types.Bool:
				if x.ValueBool() {
					empty = false
				}
			case types.Set:
				if len(x.Elements()) == 0 {
					resp.Diagnostics.AddAttributeError(at, "Empty list in idp_rules", "Leave "+name+" out of the rule for "+id+" instead of giving it no values.")
				} else {
					empty = false
				}
			}
		}
		if empty {
			resp.Diagnostics.AddAttributeError(at, "Rule lets nobody in", "The rule for "+id+" allows nobody; leave the provider out of idp_rules or say who may sign in.")
		}
	}
}

// knownStrings returns a list's strings; ok is false when the list or an element is unknown.
func knownStrings(l types.List) ([]string, bool) {
	if l.IsNull() {
		return nil, true
	}
	if l.IsUnknown() {
		return nil, false
	}
	out := make([]string, 0, len(l.Elements()))
	for _, e := range l.Elements() {
		s, ok := e.(types.String)
		if !ok || s.IsUnknown() || s.IsNull() {
			return nil, false
		}
		out = append(out, s.ValueString())
	}
	return out, true
}

// ModifyPlan derives identity_provider_id and identity_provider_ids from whichever of the two is configured.
func (r *appResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var cfgID types.String
	var cfgIDs types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("identity_provider_id"), &cfgID)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("identity_provider_ids"), &cfgIDs)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, ids := types.StringNull(), types.ListNull(types.StringType)
	switch {
	case !cfgIDs.IsNull():
		ids = cfgIDs
		if cfgIDs.IsUnknown() {
			id = types.StringUnknown()
		} else if elems := cfgIDs.Elements(); len(elems) > 0 {
			if first, ok := elems[0].(types.String); ok {
				id = first
			}
		}
	case !cfgID.IsNull():
		id = cfgID
		if cfgID.IsUnknown() {
			ids = types.ListUnknown(types.StringType)
		} else {
			ids = types.ListValueMust(types.StringType, []attr.Value{cfgID})
		}
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("identity_provider_id"), id)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("identity_provider_ids"), ids)...)
}

func (m *appModel) fill(a *client.App) {
	m.ID = types.StringValue(a.ID)
	m.Name = types.StringValue(a.Name)
	m.Hostname = types.StringValue(a.Hostname)
	m.AgentID = strPtrValue(a.AgentID)
	m.Enabled = types.BoolValue(a.Enabled)
	m.Access = types.StringValue(a.Access)
	m.IdentityProviderID = strPtrValue(a.IdpID)
	ids := appIdpIDs(a)
	m.IdentityProviderIDs = types.ListNull(types.StringType)
	if len(ids) > 0 {
		m.IdentityProviderIDs = stringList(ids)
	}
	m.AlertsMuted = types.BoolValue(a.AlertsMuted)
	m.HSTS = types.BoolValue(a.HSTS)
	m.CreatedAt = strPtrValue(a.CreatedAt)
	m.Policy = policyState(m.Policy, a.Policy)
	m.ServiceTokenIDs = emptyIsNull(m.ServiceTokenIDs, a.ServiceTokens)
	m.BypassPaths = emptyIsNull(m.BypassPaths, a.BypassPaths)
	m.RedirectHostnames = emptyIsNull(m.RedirectHostnames, a.RedirectHostnames)
}

var idpGroupsType = types.SetType{ElemType: types.StringType}

// idpGroupsValue keeps a null map in state when the API returns no groups and the config left them out.
func idpGroupsValue(prior types.Map, groups client.IdpGroups) types.Map {
	if len(groups) == 0 && prior.IsNull() {
		return types.MapNull(idpGroupsType)
	}
	elems := make(map[string]attr.Value, len(groups))
	for id, g := range groups {
		elems[id] = stringSet(g)
	}
	return types.MapValueMust(idpGroupsType, elems)
}

var idpRuleAttrTypes = map[string]attr.Type{
	"everyone":      types.BoolType,
	"emails":        types.SetType{ElemType: types.StringType},
	"email_domains": types.SetType{ElemType: types.StringType},
	"groups":        types.SetType{ElemType: types.StringType},
	"subjects":      types.SetType{ElemType: types.StringType},
}

var idpRuleType = types.ObjectType{AttrTypes: idpRuleAttrTypes}

// idpRulesValue keeps nulls in state where the API returns false or empty lists and the prior value was null.
func idpRulesValue(prior types.Map, rules client.IdpRules) types.Map {
	if len(rules) == 0 && prior.IsNull() {
		return types.MapNull(idpRuleType)
	}
	priorElems := map[string]attr.Value{}
	if !prior.IsNull() && !prior.IsUnknown() {
		priorElems = prior.Elements()
	}
	elems := make(map[string]attr.Value, len(rules))
	for id, r := range rules {
		p := map[string]attr.Value{}
		if o, ok := priorElems[id].(types.Object); ok && !o.IsNull() && !o.IsUnknown() {
			p = o.Attributes()
		}
		priorSet := func(name string) types.Set {
			if s, ok := p[name].(types.Set); ok && !s.IsUnknown() {
				return s
			}
			return types.SetNull(types.StringType)
		}
		everyone := types.BoolValue(r.Everyone)
		if pe, ok := p["everyone"].(types.Bool); !r.Everyone && (!ok || pe.IsNull()) {
			everyone = types.BoolNull()
		}
		elems[id] = types.ObjectValueMust(idpRuleAttrTypes, map[string]attr.Value{
			"everyone":      everyone,
			"emails":        emptyIsNull(priorSet("emails"), r.Emails),
			"email_domains": emptyIsNull(priorSet("email_domains"), r.EmailDomains),
			"groups":        emptyIsNull(priorSet("groups"), r.Groups),
			"subjects":      emptyIsNull(priorSet("subjects"), r.Subjects),
		})
	}
	return types.MapValueMust(idpRuleType, elems)
}

type idpRuleModel struct {
	Everyone     types.Bool `tfsdk:"everyone"`
	Emails       types.Set  `tfsdk:"emails"`
	EmailDomains types.Set  `tfsdk:"email_domains"`
	Groups       types.Set  `tfsdk:"groups"`
	Subjects     types.Set  `tfsdk:"subjects"`
}

// accessBody is the PUT /apps/{id}/access body for the planned access; ok is false when there is nothing to send.
func (m *appModel) accessBody(ctx context.Context, diags *diag.Diagnostics) (client.AppAccess, bool) {
	if m.Access.ValueString() == "public" {
		// The API takes absent or array service_tokens and bypass_paths, never null.
		return client.AppAccess{Access: "public", ServiceTokens: []string{}, BypassPaths: []string{}}, true
	}
	if m.IdentityProviderID.IsNull() && m.IdentityProviderIDs.IsNull() {
		return client.AppAccess{}, false
	}
	ids := listStrings(ctx, m.IdentityProviderIDs, diags)
	idpID := optString(m.IdentityProviderID)
	if len(ids) > 0 {
		idpID = &ids[0]
	}
	// One provider goes as idp_id alone, so control planes from before idp_ids keep working.
	if len(ids) < 2 {
		ids = nil
	}
	body := client.AppAccess{
		Access:        "protected",
		IdpID:         idpID,
		IdpIDs:        ids,
		ServiceTokens: nonEmpty(setStrings(ctx, m.ServiceTokenIDs, diags)),
		BypassPaths:   nonEmpty(setStrings(ctx, m.BypassPaths, diags)),
	}
	body.Policy = policyBody(ctx, m.Policy, diags)
	return body, true
}

// policyState is the state of an API policy, keeping null for parts the prior state left out (also for app defaults).
func policyState(prior *policyModel, p *client.Policy) *policyModel {
	if p == nil {
		return nil
	}
	if prior == nil {
		prior = &policyModel{Emails: types.SetNull(types.StringType), EmailDomains: types.SetNull(types.StringType), Groups: types.SetNull(types.StringType),
			IdpGroups: types.MapNull(idpGroupsType), IdpRules: types.MapNull(idpRuleType)}
	}
	return &policyModel{
		Everyone:     types.BoolValue(p.Everyone),
		Emails:       emptyIsNull(prior.Emails, p.Emails),
		EmailDomains: emptyIsNull(prior.EmailDomains, p.EmailDomains),
		Groups:       emptyIsNull(prior.Groups, p.Groups),
		IdpGroups:    idpGroupsValue(prior.IdpGroups, p.IdpGroups),
		IdpRules:     idpRulesValue(prior.IdpRules, p.IdpRules),
	}
}

// policyBody is the API form of a configured policy (also for app defaults).
func policyBody(ctx context.Context, p *policyModel, diags *diag.Diagnostics) *client.Policy {
	if p == nil {
		return nil
	}
	out := &client.Policy{
		Everyone:     p.Everyone.ValueBool(),
		Emails:       nonEmpty(setStrings(ctx, p.Emails, diags)),
		EmailDomains: nonEmpty(setStrings(ctx, p.EmailDomains, diags)),
		Groups:       nonEmpty(setStrings(ctx, p.Groups, diags)),
	}
	if !p.IdpGroups.IsNull() && !p.IdpGroups.IsUnknown() {
		groups := map[string][]string{}
		diags.Append(p.IdpGroups.ElementsAs(ctx, &groups, false)...)
		out.IdpGroups = client.IdpGroups{}
		for id, g := range groups {
			if len(g) > 0 {
				sort.Strings(g)
				out.IdpGroups[id] = g
			}
		}
	}
	if !p.IdpRules.IsNull() && !p.IdpRules.IsUnknown() {
		rules := map[string]idpRuleModel{}
		diags.Append(p.IdpRules.ElementsAs(ctx, &rules, false)...)
		out.IdpRules = client.IdpRules{}
		for id, r := range rules {
			out.IdpRules[id] = client.IdpRule{
				Everyone:     r.Everyone.ValueBool(),
				Emails:       setStrings(ctx, r.Emails, diags),
				EmailDomains: setStrings(ctx, r.EmailDomains, diags),
				Groups:       setStrings(ctx, r.Groups, diags),
				Subjects:     setStrings(ctx, r.Subjects, diags),
			}
		}
	}

	return out
}

func (r *appResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan appModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	redirects := setStrings(ctx, plan.RedirectHostnames, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	a, err := r.client.CreateApp(ctx, plan.Name.ValueString(), plan.Hostname.ValueString(), plan.AgentID.ValueString(), redirects)
	if err != nil {
		apiError(&resp.Diagnostics, "create app", err)
		return
	}
	// Keep the app in state from here on, so a failing access or enabled call does not orphan it.
	plan.ID = types.StringValue(a.ID)
	// An app meant to be off is switched off before its access is set, so it is never public and
	// on during the apply (round 6 #70).
	if !plan.Enabled.IsNull() && !plan.Enabled.ValueBool() && a.Enabled {
		if a, err = r.client.SetAppEnabled(ctx, a.ID, false); err != nil {
			r.saveAfterFailure(ctx, &plan, resp, "set app enabled", err)
			return
		}
	}
	if body, ok := plan.accessBody(ctx, &resp.Diagnostics); ok && !resp.Diagnostics.HasError() {
		if a, err = r.client.SetAppAccess(ctx, a.ID, body); err != nil {
			r.saveAfterFailure(ctx, &plan, resp, "set app access", err)
			return
		}
	}
	if !plan.Enabled.IsNull() && plan.Enabled.ValueBool() != a.Enabled {
		if a, err = r.client.SetAppEnabled(ctx, plan.ID.ValueString(), plan.Enabled.ValueBool()); err != nil {
			r.saveAfterFailure(ctx, &plan, resp, "set app enabled", err)
			return
		}
	}
	if !plan.AlertsMuted.IsNull() && !plan.AlertsMuted.IsUnknown() && plan.AlertsMuted.ValueBool() != a.AlertsMuted {
		if a, err = r.client.UpdateApp(ctx, plan.ID.ValueString(), map[string]any{"alerts_muted": plan.AlertsMuted.ValueBool()}); err != nil {
			r.saveAfterFailure(ctx, &plan, resp, "mute app alerts", err)
			return
		}
	}
	if !plan.HSTS.IsNull() && !plan.HSTS.IsUnknown() && plan.HSTS.ValueBool() != a.HSTS {
		if a, err = r.client.UpdateApp(ctx, plan.ID.ValueString(), map[string]any{"hsts": plan.HSTS.ValueBool()}); err != nil {
			r.saveAfterFailure(ctx, &plan, resp, "set app hsts", err)
			return
		}
	}
	plan.fill(a)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *appResource) saveAfterFailure(ctx context.Context, plan *appModel, resp *resource.CreateResponse, action string, err error) {
	apiError(&resp.Diagnostics, action, err)
	if fresh, gerr := r.client.App(ctx, plan.ID.ValueString()); gerr == nil {
		plan.fill(fresh)
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	}
}

func (r *appResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state appModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	a, err := r.client.App(ctx, state.ID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read app", err)
		return
	}
	state.fill(a)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *appResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state appModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	plan.ID = state.ID

	changes := map[string]any{}
	if !plan.Name.Equal(state.Name) {
		changes["name"] = plan.Name.ValueString()
	}
	if !plan.Hostname.Equal(state.Hostname) {
		changes["hostname"] = plan.Hostname.ValueString()
	}
	if !plan.AgentID.Equal(state.AgentID) {
		changes["agent_id"] = plan.AgentID.ValueString()
	}
	if !plan.AlertsMuted.IsUnknown() && !plan.AlertsMuted.Equal(state.AlertsMuted) {
		changes["alerts_muted"] = plan.AlertsMuted.ValueBool()
	}
	if !plan.HSTS.IsUnknown() && !plan.HSTS.Equal(state.HSTS) {
		changes["hsts"] = plan.HSTS.ValueBool()
	}
	if !plan.RedirectHostnames.Equal(state.RedirectHostnames) {
		redirects := setStrings(ctx, plan.RedirectHostnames, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		if redirects == nil {
			redirects = []string{}
		}
		changes["redirect_hostnames"] = redirects
	}
	if len(changes) > 0 {
		if _, err := r.client.UpdateApp(ctx, id, changes); err != nil {
			apiError(&resp.Diagnostics, "update app", err)
			return
		}
	}

	accessChanged := !plan.Access.Equal(state.Access) || !plan.IdentityProviderID.Equal(state.IdentityProviderID) || !plan.IdentityProviderIDs.Equal(state.IdentityProviderIDs) ||
		!policyEqual(plan.Policy, state.Policy) || !plan.ServiceTokenIDs.Equal(state.ServiceTokenIDs) || !plan.BypassPaths.Equal(state.BypassPaths)
	disable := !plan.Enabled.Equal(state.Enabled) && !plan.Enabled.IsNull() && !plan.Enabled.ValueBool()
	if disable {
		if _, err := r.client.SetAppEnabled(ctx, id, false); err != nil {
			apiError(&resp.Diagnostics, "set app enabled", err)
			return
		}
	}
	if accessChanged {
		body, ok := plan.accessBody(ctx, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		if !ok {
			resp.Diagnostics.AddAttributeError(path.Root("identity_provider_id"), "Cannot remove the identity provider",
				"The API cannot take the identity provider off a protected app. Set another identity provider, make the app public, or replace the app.")
			return
		}
		if _, err := r.client.SetAppAccess(ctx, id, body); err != nil {
			apiError(&resp.Diagnostics, "set app access", err)
			return
		}
	}
	if !plan.Enabled.Equal(state.Enabled) && !disable {
		if _, err := r.client.SetAppEnabled(ctx, id, plan.Enabled.ValueBool()); err != nil {
			apiError(&resp.Diagnostics, "set app enabled", err)
			return
		}
	}
	a, err := r.client.App(ctx, id)
	if err != nil {
		apiError(&resp.Diagnostics, "read app", err)
		return
	}
	plan.fill(a)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func policyEqual(a, b *policyModel) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Everyone.Equal(b.Everyone) && a.Emails.Equal(b.Emails) && a.EmailDomains.Equal(b.EmailDomains) && a.Groups.Equal(b.Groups) && a.IdpGroups.Equal(b.IdpGroups) && a.IdpRules.Equal(b.IdpRules)
}

func (r *appResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state appModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteApp(ctx, state.ID.ValueString()); err != nil && !client.IsNotFound(err) {
		apiError(&resp.Diagnostics, "delete app", err)
	}
}

// ImportState accepts an app id or a hostname.
func (r *appResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := req.ID
	if strings.Contains(id, ".") {
		a, err := r.client.AppByHostname(ctx, id)
		if err != nil {
			apiError(&resp.Diagnostics, "find app by hostname", err)
			return
		}
		id = a.ID
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}
