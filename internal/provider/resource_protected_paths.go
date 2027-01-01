package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/codigate/terraform-provider-codigate/internal/client"
)

var (
	_ resource.ResourceWithImportState    = (*protectedPathsResource)(nil)
	_ resource.ResourceWithValidateConfig = (*protectedPathsResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*protectedPathsResource)(nil)
)

type protectedPathsResource struct{ resourceBase }

type protectAccountModel struct {
	Field           types.String `tfsdk:"field"`
	PerHour         types.Int64  `tfsdk:"per_hour"`
	Apps            types.Bool   `tfsdk:"apps"`
	FailedStatuses  types.Set    `tfsdk:"failed_statuses"`
	FailedRedirects types.Set    `tfsdk:"failed_redirects"`
}

type protectedPathModel struct {
	ID        types.String         `tfsdk:"id"`
	Kind      types.String         `tfsdk:"kind"`
	Mode      types.String         `tfsdk:"mode"`
	Paths     types.Set            `tfsdk:"paths"`
	PerMinute types.Int64          `tfsdk:"per_minute"`
	PerHour   types.Int64          `tfsdk:"per_hour"`
	Alert     types.Bool           `tfsdk:"alert"`
	Check     types.String         `tfsdk:"check"`
	CheckFrom types.Set            `tfsdk:"check_from"`
	Account   *protectAccountModel `tfsdk:"account"`
}

type protectedPathsModel struct {
	ID       types.String         `tfsdk:"id"`
	AppID    types.String         `tfsdk:"app_id"`
	Entries  []protectedPathModel `tfsdk:"entries"`
	Allowed  types.Bool           `tfsdk:"allowed"`
	Inactive types.Bool           `tfsdk:"inactive"`
	ETag     types.String         `tfsdk:"etag"`
}

func newProtectedPathsResource() resource.Resource { return &protectedPathsResource{} }

func (r *protectedPathsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_app_protected_paths"
}

var (
	accountFieldRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:\-\[\]]{0,63}$`)
	appIDRe        = regexp.MustCompile(`^app_[a-z0-9]{1,40}$`)
)

func (r *protectedPathsResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "The app's own login, signup and password reset pages, and other forms, with limits on the attempts. Codigate counts requests that " +
			"send something (not opening the page) on each edge. Start with mode watch: it refuses nobody and counts what enforce would have refused. " +
			"This resource owns the app's complete list: destroying it removes all entries. Starter and up; limits per account from Team. " +
			"Import by app id or hostname.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true, Description: "Same as app_id.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"app_id": schema.StringAttribute{
				Required: true, Description: "Id of the app.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"entries": schema.ListNestedAttribute{
				Required:    true,
				Description: fmt.Sprintf("The pages, at most %d entries; [] for none.", client.MaxProtectedPaths),
				Validators:  []validator.List{listSize{client.MaxProtectedPaths}},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id": schema.StringAttribute{
						Computed: true, Description: "Id the API gives the entry (pp_...), shown in events. It stays as long as the entry keeps one of its paths.",
					},
					"kind": schema.StringAttribute{
						Required: true, Description: "login, signup, reset (password reset) or form (another form).",
						Validators: []validator.String{oneOf("login", "signup", "reset", "form")},
					},
					"mode": schema.StringAttribute{
						Optional: true, Computed: true, Default: stringdefault.StaticString("watch"),
						Description: "watch (default) only counts; enforce refuses attempts above the limits with a 429 and asks for the browser check.",
						Validators:  []validator.String{oneOf("watch", "enforce")},
					},
					"paths": schema.SetAttribute{
						ElementType: types.StringType, Required: true,
						Description: "1-10 paths, lowercase, each in one entry only. A path covers everything below it. Use the path the form is sent to, often /api/login and not only /login.",
						Validators:  []validator.Set{scopePathSet, setSize{1, client.MaxProtectedValues}},
					},
					"per_minute": schema.Int64Attribute{
						Optional: true, Computed: true, Default: int64default.StaticInt64(10),
						Description: "Attempts per minute per IP address, on each edge (1-100000). Defaults to 10.", Validators: []validator.Int64{int64Between(1, 100000)},
					},
					"per_hour": schema.Int64Attribute{
						Optional: true, Computed: true, Default: int64default.StaticInt64(60),
						Description: "Attempts per hour per IP address, on each edge (1-1000000). Defaults to 60.", Validators: []validator.Int64{int64Between(1, 1000000)},
					},
					"alert": schema.BoolAttribute{
						Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						Description: "Alert when the paths get unusually many attempts. Defaults to true.",
					},
					"check": schema.StringAttribute{
						Optional: true, Computed: true, Default: stringdefault.StaticString("suspicious"),
						Description: "Who gets a short browser check first: suspicious (default: visitors from Tor or a hosting network, addresses refused on this app in the last " +
							"24 hours, and with alert on everyone while there are unusually many attempts), always or off. Mobile apps and scripts can't pass it.",
						Validators: []validator.String{oneOf("off", "suspicious", "always")},
					},
					"check_from": schema.SetAttribute{
						ElementType: types.StringType, Optional: true,
						Description: "1-5 ids of other apps in the workspace, such as the website of an API on its own hostname. The bot check script on those apps then " +
							"counts here, in the header X-Codigate-Check.",
						Validators: []validator.Set{setSize{1, client.MaxCheckFrom}, setCheck{desc: "app ids (app_...)", check: func(s string) string {
							if !appIDRe.MatchString(s) {
								return fmt.Sprintf("%q is not an app id (app_...).", s)
							}
							return ""
						}}},
					},
					"account": schema.SingleNestedAttribute{
						Optional:    true,
						Description: "Limit per account as well, over all IP addresses (Team and up). Above it a visitor passes the browser check first, so the real user can still log in.",
						Attributes: map[string]schema.Attribute{
							"field": schema.StringAttribute{
								Required: true, Description: "Name of the account field in the form or JSON body, such as email, user[email] or user.email.",
								Validators: []validator.String{stringCheck{desc: "a field name", check: func(s string) string {
									if !accountFieldRe.MatchString(s) {
										return fmt.Sprintf("%q is not a field name, such as email or user[email].", s)
									}
									return ""
								}}},
							},
							"per_hour": schema.Int64Attribute{
								Optional: true, Computed: true, Default: int64default.StaticInt64(10),
								Description: "Attempts per account per hour, on each edge (1-10000). Defaults to 10.", Validators: []validator.Int64{int64Between(1, 10000)},
							},
							"apps": schema.BoolAttribute{
								Optional: true, Computed: true, Default: booldefault.StaticBool(false),
								Description: "A mobile app or another service uses these paths too. It can't pass a browser check, so the limit per account then only counts and the check doesn't run.",
							},
							"failed_statuses": schema.SetAttribute{
								ElementType: types.Int64Type, Optional: true,
								Description: "Login only: status codes (200-499, at most 10) that mean a wrong password. With this, or failed_redirects, a browser that logged in is recognised for 30 days (cookie __Host-cg_known).",
								Validators:  []validator.Set{int64SetRange{min: 200, max: 499}, setSize{1, client.MaxFailedStatuses}},
							},
							"failed_redirects": schema.SetAttribute{
								ElementType: types.StringType, Optional: true,
								Description: "Login only: a redirect to one of these paths (at most 5) means a wrong password.",
								Validators:  []validator.Set{scopePathSet, setSize{1, client.MaxFailedRedirects}},
							},
						},
					},
				}},
			},
			"allowed":  schema.BoolAttribute{Computed: true, Description: "Whether the workspace's plan includes protected paths."},
			"inactive": schema.BoolAttribute{Computed: true, Description: "true when entries are stored but not running, because the plan no longer includes them."},
			"etag": schema.StringAttribute{
				Computed: true, Description: "Version of the list; changes made elsewhere between plan and apply make the apply fail instead of being overwritten.",
			},
		},
	}
}

// knownSetStrings returns the values of a set that are known already.
func knownSetStrings(s types.Set) []string {
	var out []string
	for _, v := range s.Elements() {
		if sv, ok := v.(types.String); ok && !sv.IsUnknown() && !sv.IsNull() {
			out = append(out, sv.ValueString())
		}
	}
	return out
}

func (r *protectedPathsResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var list types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("entries"), &list)...)
	if resp.Diagnostics.HasError() || list.IsUnknown() {
		return
	}
	var cfg protectedPathsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	seen := map[string]bool{}
	for i, e := range cfg.Entries {
		at := path.Root("entries").AtListIndex(i)
		for _, p := range knownSetStrings(e.Paths) {
			if seen[p] {
				resp.Diagnostics.AddAttributeError(at.AtName("paths"), "Duplicate path", fmt.Sprintf("%q is in more than one entry.", p))
			}
			seen[p] = true
		}
		a := e.Account
		if a == nil {
			continue
		}
		if !e.Kind.IsUnknown() && e.Kind.ValueString() != "login" && (!a.FailedStatuses.IsNull() || !a.FailedRedirects.IsNull()) {
			resp.Diagnostics.AddAttributeError(at.AtName("account"), "Not used", "Only a login page has a failed answer: leave failed_statuses and failed_redirects out.")
		}
		if a.Apps.ValueBool() && e.Check.ValueString() == "always" {
			resp.Diagnostics.AddAttributeError(at.AtName("check"), "Check and apps", "A mobile app or another service can't pass the browser check. Use suspicious or off.")
		}
	}
}

// ModifyPlan keeps the id of an entry that keeps one of its paths, so its counts and events stay with it.
func (r *protectedPathsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	var list types.List
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("entries"), &list)...)
	if resp.Diagnostics.HasError() || list.IsUnknown() {
		return
	}
	var plan, state protectedPathsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	byPath := map[string]string{}
	for _, s := range state.Entries {
		for _, p := range knownSetStrings(s.Paths) {
			byPath[p] = s.ID.ValueString()
		}
	}
	used := map[string]bool{}
	for i := range plan.Entries {
		e := &plan.Entries[i]
		// A list compares by position: the id Terraform kept may be that of another entry.
		e.ID = types.StringUnknown()
		for _, p := range knownSetStrings(e.Paths) {
			if id := byPath[p]; id != "" && !used[id] {
				e.ID, used[id] = types.StringValue(id), true
				break
			}
		}
	}
	if !req.Plan.Raw.Equal(req.State.Raw) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("entries"), plan.Entries)...)
	}
}

func (m *protectedPathsModel) toClient(ctx context.Context, diags *diag.Diagnostics) []client.ProtectedPath {
	out := make([]client.ProtectedPath, 0, len(m.Entries))
	for _, e := range m.Entries {
		p := client.ProtectedPath{
			ID: e.ID.ValueString(), Kind: e.Kind.ValueString(), Mode: e.Mode.ValueString(), Paths: setStrings(ctx, e.Paths, diags),
			PerMinute: e.PerMinute.ValueInt64(), PerHour: e.PerHour.ValueInt64(), Alert: e.Alert.ValueBool(), Check: e.Check.ValueString(),
		}
		if !e.CheckFrom.IsNull() {
			p.CheckFrom = setStrings(ctx, e.CheckFrom, diags)
		}
		if a := e.Account; a != nil {
			p.Account = &client.ProtectAccount{Field: a.Field.ValueString(), PerHour: a.PerHour.ValueInt64(), Apps: a.Apps.ValueBool(), FailedStatuses: []int64{}, FailedRedirects: []string{}}
			if !a.FailedStatuses.IsNull() {
				diags.Append(a.FailedStatuses.ElementsAs(ctx, &p.Account.FailedStatuses, false)...)
			}
			if !a.FailedRedirects.IsNull() {
				p.Account.FailedRedirects = setStrings(ctx, a.FailedRedirects, diags)
			}
		}
		out = append(out, p)
	}
	return out
}

func (m *protectedPathsModel) fillComputed(v *client.ProtectedPathsView) {
	m.ID = types.StringValue(v.AppID)
	m.AppID = types.StringValue(v.AppID)
	m.Allowed = types.BoolValue(v.Allowed)
	m.Inactive = types.BoolValue(v.Inactive)
	m.ETag = types.StringValue(v.ETag)
}

// fill replaces the entries with what the API stores, for Read and import.
func (m *protectedPathsModel) fill(v *client.ProtectedPathsView) {
	m.fillComputed(v)
	m.Entries = make([]protectedPathModel, 0, len(v.ProtectedPaths))
	for _, p := range v.ProtectedPaths {
		e := protectedPathModel{
			ID: types.StringValue(p.ID), Kind: types.StringValue(p.Kind), Mode: types.StringValue(p.Mode), Paths: stringSet(p.Paths),
			PerMinute: types.Int64Value(p.PerMinute), PerHour: types.Int64Value(p.PerHour), Alert: types.BoolValue(p.Alert), Check: types.StringValue(p.Check),
			CheckFrom: types.SetNull(types.StringType),
		}
		if len(p.CheckFrom) > 0 {
			e.CheckFrom = stringSet(p.CheckFrom)
		}
		if a := p.Account; a != nil {
			e.Account = &protectAccountModel{Field: types.StringValue(a.Field), PerHour: types.Int64Value(a.PerHour), Apps: types.BoolValue(a.Apps),
				FailedStatuses: types.SetNull(types.Int64Type), FailedRedirects: types.SetNull(types.StringType)}
			if len(a.FailedStatuses) > 0 {
				e.Account.FailedStatuses = int64Set(a.FailedStatuses)
			}
			if len(a.FailedRedirects) > 0 {
				e.Account.FailedRedirects = stringSet(a.FailedRedirects)
			}
		}
		m.Entries = append(m.Entries, e)
	}
}

func (r *protectedPathsResource) apply(ctx context.Context, plan *protectedPathsModel, etag string, diags *diag.Diagnostics) bool {
	if plan.Entries == nil {
		plan.Entries = []protectedPathModel{}
	}
	entries := plan.toClient(ctx, diags)
	if diags.HasError() {
		return false
	}
	v, err := r.client.SetProtectedPaths(ctx, plan.AppID.ValueString(), entries, etag)
	if client.IsPreconditionFailed(err) {
		diags.AddError("Protected paths changed elsewhere",
			"The app's login and signup pages changed in the dashboard, the API or another run after Terraform read them. Run terraform plan again to see the change, then apply.")
		return false
	}
	if err != nil {
		apiError(diags, "set protected paths", err)
		return false
	}
	if len(v.ProtectedPaths) != len(plan.Entries) {
		diags.AddError("Unexpected API response", fmt.Sprintf("Sent %d protected paths, the API returned %d.", len(plan.Entries), len(v.ProtectedPaths)))
		return false
	}
	plan.fillComputed(v)
	for i := range plan.Entries {
		plan.Entries[i].ID = types.StringValue(v.ProtectedPaths[i].ID)
	}
	return true
}

func (r *protectedPathsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan protectedPathsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The resource takes over whatever the app has, like codigate_app_custom_rules.
	if r.apply(ctx, &plan, "", &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *protectedPathsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state protectedPathsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	v, err := r.client.ProtectedPaths(ctx, state.AppID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read protected paths", err)
		return
	}
	state.fill(v)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *protectedPathsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state protectedPathsModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if r.apply(ctx, &plan, state.ETag.ValueString(), &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *protectedPathsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state protectedPathsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := r.client.SetProtectedPaths(ctx, state.AppID.ValueString(), nil, ""); err != nil && !client.IsNotFound(err) {
		apiError(&resp.Diagnostics, "remove protected paths", err)
	}
}

func (r *protectedPathsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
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
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("app_id"), id)...)
}
