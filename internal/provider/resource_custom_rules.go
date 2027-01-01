package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/codigate/terraform-provider-codigate/internal/client"
)

var (
	_ resource.ResourceWithImportState    = (*customRulesResource)(nil)
	_ resource.ResourceWithValidateConfig = (*customRulesResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*customRulesResource)(nil)
)

type customRulesResource struct{ resourceBase }

type customConditionModel struct {
	Field      types.String `tfsdk:"field"`
	Name       types.String `tfsdk:"name"`
	Op         types.String `tfsdk:"op"`
	Values     types.List   `tfsdk:"values"`
	IgnoreCase types.Bool   `tfsdk:"ignore_case"`
	Negate     types.Bool   `tfsdk:"negate"`
}

type customGroupModel struct {
	Conditions []customConditionModel `tfsdk:"conditions"`
}

type customSkipModel struct {
	Remaining types.Bool `tfsdk:"remaining"`
	RateLimit types.Bool `tfsdk:"rate_limit"`
	Challenge types.Bool `tfsdk:"challenge"`
	Waf       types.Bool `tfsdk:"waf"`
	WafRules  types.Set  `tfsdk:"waf_rules"`
}

type customRuleModel struct {
	ID                 types.String       `tfsdk:"id"`
	Name               types.String       `tfsdk:"name"`
	Enabled            types.Bool         `tfsdk:"enabled"`
	Action             types.String       `tfsdk:"action"`
	RateLimitPerMinute types.Int64        `tfsdk:"rate_limit_per_minute"`
	Skip               *customSkipModel   `tfsdk:"skip"`
	Groups             []customGroupModel `tfsdk:"groups"`
}

type customRulesModel struct {
	ID        types.String      `tfsdk:"id"`
	AppID     types.String      `tfsdk:"app_id"`
	Rules     []customRuleModel `tfsdk:"rules"`
	Allowed   types.Bool        `tfsdk:"allowed"`
	Inactive  types.Bool        `tfsdk:"inactive"`
	PathRules types.Int64       `tfsdk:"path_rules"`
	ETag      types.String      `tfsdk:"etag"`
}

func newCustomRulesResource() resource.Resource { return &customRulesResource{} }

func (r *customRulesResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_app_custom_rules"
}

var customFields = []string{"method", "path", "query", "query_param", "header", "cookie", "country", "ip", "asn", "bot", "reputation", "ja4"}

func (r *customRulesResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	boolOff := func(desc string) schema.BoolAttribute {
		return schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "The firewall rules (custom rules) of one app: an ordered list of rules on method, path, query, headers, cookies, " +
			"country, IP, network (AS number) or bot class, each with an action. They run after the IP and country lists and the app's path rules " +
			"(codigate_app_edge_rules), and before the rate limit, challenge, WAF and login; the first block, challenge, login or skip that " +
			"matches decides. This resource owns the app's complete list: destroying it removes all rules. Business, Team and Internal plans; " +
			"on other plans only an empty list is accepted, and rules kept from an earlier plan are listed as inactive. Import by app id or hostname.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Same as app_id.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"app_id": schema.StringAttribute{
				Required:      true,
				Description:   "Id of the app.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"rules": schema.ListNestedAttribute{
				Required:    true,
				Description: fmt.Sprintf("The rules, checked top to bottom (at most %d together with the app's path rules; [] for none).", client.MaxCustomRules),
				Validators:  []validator.List{listSize{client.MaxCustomRules}},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id": schema.StringAttribute{
						Computed: true,
						Description: "Id the API gives the rule (cr_...), shown in events as rule:<id>. It stays with the rule's name, " +
							"so renaming a rule gives it a new id and moving it keeps the id.",
					},
					"name": schema.StringAttribute{
						Required: true, Description: "Name, unique within the app, 1-100 characters, without leading or trailing spaces.",
						Validators: []validator.String{stringCheck{desc: "a trimmed name of 1-100 characters", check: func(s string) string {
							if s != strings.TrimSpace(s) {
								return "Remove the leading or trailing spaces: the API stores the name trimmed."
							}
							return lengthCheck(1, 100)(s)
						}}},
					},
					"enabled": schema.BoolAttribute{
						Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						Description: "false keeps the rule but skips it at the edge.",
					},
					"action": schema.StringAttribute{
						Required: true,
						Description: "block, challenge, login (require sign-in), log (record and go on), rate_limit (per IP address; " +
							"needs rate_limit_per_minute) or skip (needs skip).",
						Validators: []validator.String{oneOf("block", "challenge", "login", "log", "rate_limit", "skip")},
					},
					"rate_limit_per_minute": schema.Int64Attribute{
						Optional: true, Description: "Requests per minute per IP address for a rate_limit rule (1-100000).",
						Validators: []validator.Int64{int64Between(1, 100000)},
					},
					"skip": schema.SingleNestedAttribute{
						Optional:    true,
						Description: "What a skip rule leaves out for matching requests; at least one part. A skip never gets past bans, IP and country rules or the login.",
						Attributes: map[string]schema.Attribute{
							"remaining":  boolOff("Skip the rules below this one."),
							"rate_limit": boolOff("Skip the app's rate limit."),
							"challenge":  boolOff("Skip the browser challenge."),
							"waf":        boolOff("Skip the whole WAF."),
							"waf_rules": schema.SetAttribute{
								ElementType: types.Int64Type, Optional: true,
								Description: fmt.Sprintf("Skip only these WAF rules: CRS attack rules (%d-%d) or managed rules (%d-%d), at most %d. Not with waf.",
									client.MinWafAttackRule, client.MaxWafAttackRule, client.MinManagedRule, client.MaxManagedRule, client.MaxCustomSkipWafRule),
								Validators: []validator.Set{
									int64SetRange{min: client.MinWafAttackRule, max: client.MaxWafAttackRule, hint: " (a CRS attack rule such as 942100, or a managed rule)",
										alsoMin: client.MinManagedRule, alsoMax: client.MaxManagedRule},
									setSize{1, client.MaxCustomSkipWafRule},
								},
							},
						},
					},
					"groups": schema.ListNestedAttribute{
						Required: true,
						Description: fmt.Sprintf("Condition groups: the rule matches when every condition of at least one group matches "+
							"(OR of ANDs). 1-%d groups of 1-%d conditions.", client.MaxCustomGroups, client.MaxCustomConditions),
						Validators: []validator.List{listSize{client.MaxCustomGroups}},
						NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
							"conditions": schema.ListNestedAttribute{
								Required:   true,
								Validators: []validator.List{listSize{client.MaxCustomConditions}},
								NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
									"field": schema.StringAttribute{
										Required: true,
										Description: "method, path, query (the whole query string), query_param, header, cookie, country, ip, asn, bot, reputation or ja4. bot takes ai_crawler, " +
											"ai_assistant (both read from the user agent, so a skip rule may not use them) and verified (a search or AI crawler from " +
											"its operator's published addresses); the API accepts it once every edge runs the release that reads it. " +
											"reputation takes abuse (refused or banned on this app in the last 24 hours), hosting and tor; people use those networks too, so prefer challenge over block. " +
											"ja4 takes the JA4 fingerprint of a TLS connection, such as t13d1516h2_8daaf6152771_e5627efa2ab1 (unknown over HTTP/3).",
										Validators: []validator.String{oneOf(customFields...)},
									},
									"name": schema.StringAttribute{
										Optional:    true,
										Description: "Name of the query parameter, header or cookie; only for query_param, header and cookie.",
									},
									"op": schema.StringAttribute{
										Required: true,
										Description: "equals, starts_with, ends_with, contains, regex (RE2), in or exists. method, country, ip, asn, bot, reputation and ja4 " +
											"take equals and in; query takes no in; path takes no exists.",
										Validators: []validator.String{oneOf("equals", "starts_with", "ends_with", "contains", "regex", "in", "exists")},
									},
									"values": schema.ListAttribute{
										ElementType: types.StringType, Optional: true,
										Description: fmt.Sprintf("1-%d values (equals and regex take one; exists takes none, leave it out). "+
											"Write them as stored: uppercase methods and countries, AS numbers as digits, canonical IPs and CIDRs.", client.MaxCustomValues),
									},
									"ignore_case": boolOff("Match text case-insensitively (query, query_param, header, cookie). Paths always match case-insensitively."),
									"negate":      boolOff("The condition matches when the test does not."),
								}},
							},
						}},
					},
				}},
			},
			"allowed": schema.BoolAttribute{Computed: true, Description: "Whether the workspace's plan includes firewall rules."},
			"inactive": schema.BoolAttribute{
				Computed: true, Description: "true when rules are stored but not enforced, because the plan no longer includes them.",
			},
			"path_rules": schema.Int64Attribute{
				Computed: true, Description: "Number of path rules (codigate_app_edge_rules) that run before these rules and count toward the cap.",
			},
			"etag": schema.StringAttribute{
				Computed: true, Description: "Version of the rules; changes made elsewhere between plan and apply make the apply fail instead of being overwritten.",
			},
		},
	}
}

var (
	methodRe = regexp.MustCompile(`^[A-Z]{1,20}$`)
	ja4Re    = regexp.MustCompile(`^t[0-9s][0-9][di][0-9]{4}[0-9a-z]{2}_[0-9a-f]{12}_[0-9a-f]{12}$`)
	asnRe    = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	tokenRe  = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
)

// customValueMsg checks one value in the form the API stores it, so the plan matches what comes back.
func customValueMsg(field, op, v string) string {
	if v == "" || len(v) > 1024 {
		return "Values are 1 to 1024 characters."
	}
	switch field {
	case "method":
		if !methodRe.MatchString(v) {
			return fmt.Sprintf("%q is not an uppercase HTTP method (for example POST).", v)
		}
	case "country":
		if !countryRe.MatchString(v) {
			return fmt.Sprintf("%q is not an uppercase two-letter country code (for example NL).", v)
		}
	case "asn":
		if !asnRe.MatchString(v) {
			return fmt.Sprintf("%q is not an AS number; write the digits only (13335, not AS13335).", v)
		}
	case "bot":
		if !slices.Contains(client.CustomRuleBotClasses, v) {
			return fmt.Sprintf("%q is not a bot class (ai_crawler, ai_assistant or verified, in lower case).", v)
		}
	case "reputation":
		if !slices.Contains(client.CustomRuleReputations, v) {
			return fmt.Sprintf("%q is not a warning sign (abuse, hosting or tor, in lower case).", v)
		}
	case "ja4":
		if !ja4Re.MatchString(v) {
			return fmt.Sprintf("%q is not a JA4 fingerprint, such as t13d1516h2_8daaf6152771_e5627efa2ab1.", v)
		}
	case "ip":
		return canonicalIP.check(v)
	case "path":
		if (op == "equals" || op == "starts_with" || op == "in") && !strings.HasPrefix(v, "/") {
			return fmt.Sprintf("%q must start with /.", v)
		}
	}
	return ""
}

func (r *customRulesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg customRulesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	names := map[string]bool{}
	for i, rule := range cfg.Rules {
		at := path.Root("rules").AtListIndex(i)
		if !rule.Name.IsUnknown() && !rule.Name.IsNull() {
			if names[rule.Name.ValueString()] {
				resp.Diagnostics.AddAttributeError(at.AtName("name"), "Duplicate name", "Give each rule its own name: the provider uses it to keep rule ids.")
			}
			names[rule.Name.ValueString()] = true
		}
		if !rule.Action.IsUnknown() {
			action := rule.Action.ValueString()
			if (action == "rate_limit") != !rule.RateLimitPerMinute.IsNull() {
				resp.Diagnostics.AddAttributeError(at.AtName("rate_limit_per_minute"), "rate_limit_per_minute",
					"Set rate_limit_per_minute for action rate_limit, and only then.")
			}
			if (action == "skip") != (rule.Skip != nil) {
				resp.Diagnostics.AddAttributeError(at.AtName("skip"), "skip", "Set skip for action skip, and only then.")
			}
		}
		if s := rule.Skip; s != nil {
			known := !s.Remaining.IsUnknown() && !s.RateLimit.IsUnknown() && !s.Challenge.IsUnknown() && !s.Waf.IsUnknown() && !s.WafRules.IsUnknown()
			if known && !s.Remaining.ValueBool() && !s.RateLimit.ValueBool() && !s.Challenge.ValueBool() && !s.Waf.ValueBool() && s.WafRules.IsNull() {
				resp.Diagnostics.AddAttributeError(at.AtName("skip"), "Nothing to skip", "Set at least one of remaining, rate_limit, challenge, waf or waf_rules.")
			}
			if s.Waf.ValueBool() && !s.WafRules.IsNull() {
				resp.Diagnostics.AddAttributeError(at.AtName("skip").AtName("waf_rules"), "waf and waf_rules", "Skip the whole WAF or some of its rules, not both.")
			}
		}
		if len(rule.Groups) == 0 {
			resp.Diagnostics.AddAttributeError(at.AtName("groups"), "No conditions", "A rule needs at least one condition group.")
		}
		for g, group := range rule.Groups {
			if len(group.Conditions) == 0 {
				resp.Diagnostics.AddAttributeError(at.AtName("groups").AtListIndex(g).AtName("conditions"), "No conditions", "A group needs at least one condition.")
			}
			for c, cond := range group.Conditions {
				cat := at.AtName("groups").AtListIndex(g).AtName("conditions").AtListIndex(c)
				validateCondition(ctx, cat, cond, &resp.Diagnostics)
				if rule.Action.ValueString() == "skip" && trustsBotUserAgent(ctx, cond) {
					resp.Diagnostics.AddAttributeError(cat.AtName("values"), "Spoofable bot class",
						"A skip rule can only use bot \"verified\": ai_crawler and ai_assistant read the user agent, which anyone can send.")
				}
			}
		}
	}
}

// trustsBotUserAgent reports a non-negated bot condition that a spoofed user agent could satisfy (ADR 0059).
func trustsBotUserAgent(ctx context.Context, c customConditionModel) bool {
	if c.Field.ValueString() != "bot" || c.Negate.ValueBool() || c.Values.IsUnknown() || c.Values.IsNull() {
		return false
	}
	var values []string
	if c.Values.ElementsAs(ctx, &values, true).HasError() {
		return false
	}
	for _, v := range values {
		if v != "verified" {
			return true
		}
	}
	return false
}

func validateCondition(ctx context.Context, at path.Path, c customConditionModel, diags *diag.Diagnostics) {
	if c.Field.IsUnknown() || c.Op.IsUnknown() {
		return
	}
	field, op := c.Field.ValueString(), c.Op.ValueString()
	if ops, ok := client.CustomRuleFieldOps[field]; ok && !slices.Contains(ops, op) {
		diags.AddAttributeError(at.AtName("op"), "Operator", fmt.Sprintf("%s takes the operators %s.", field, strings.Join(ops, ", ")))
	}
	named := field == "query_param" || field == "header" || field == "cookie"
	if !c.Name.IsUnknown() {
		n := c.Name.ValueString()
		switch {
		case named && (c.Name.IsNull() || n == ""):
			diags.AddAttributeError(at.AtName("name"), "Missing name", fmt.Sprintf("%s needs the name of the parameter, header or cookie.", field))
		case named && (n != strings.TrimSpace(n) || len(n) > 100 || (field != "query_param" && !tokenRe.MatchString(n))):
			diags.AddAttributeError(at.AtName("name"), "Invalid name", fmt.Sprintf("%q is not a valid %s name.", n, field))
		case !named && !c.Name.IsNull():
			diags.AddAttributeError(at.AtName("name"), "Not used", "name only goes with query_param, header and cookie.")
		}
	}
	if c.IgnoreCase.ValueBool() && slices.Contains([]string{"method", "country", "ip", "asn", "bot", "reputation", "ja4", "path"}, field) {
		msg := fmt.Sprintf("ignore_case does not go with %s.", field)
		if field == "path" {
			msg = "Paths always match case-insensitively; leave ignore_case out."
		}
		diags.AddAttributeError(at.AtName("ignore_case"), "ignore_case", msg)
	}
	if c.Values.IsUnknown() {
		return
	}
	if op == "exists" {
		if !c.Values.IsNull() {
			diags.AddAttributeError(at.AtName("values"), "Not used", "exists takes no values; leave values out.")
		}
		return
	}
	var values []string
	diags.Append(c.Values.ElementsAs(ctx, &values, true)...)
	if len(values) < 1 || len(values) > client.MaxCustomValues {
		diags.AddAttributeError(at.AtName("values"), "Values", fmt.Sprintf("%s takes 1 to %d values.", op, client.MaxCustomValues))
		return
	}
	if (op == "equals" || op == "regex") && len(values) != 1 {
		diags.AddAttributeError(at.AtName("values"), "Values", op+" takes one value.")
	}
	seen := map[string]bool{}
	for _, v := range values {
		if seen[v] {
			diags.AddAttributeError(at.AtName("values"), "Duplicate value", fmt.Sprintf("%q is listed twice.", v))
		}
		seen[v] = true
		if msg := customValueMsg(field, op, v); msg != "" {
			diags.AddAttributeError(at.AtName("values"), "Invalid value", msg)
		}
	}
}

// ModifyPlan keeps rule ids with their names: a rule that moves, or changes anything but its name,
// keeps its id, so hits and events keep pointing at it.
func (r *customRulesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	var plan, state customRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	byName := map[string]string{}
	for _, s := range state.Rules {
		if !s.ID.IsNull() && !s.ID.IsUnknown() {
			byName[s.Name.ValueString()] = s.ID.ValueString()
		}
	}
	changed := false
	for i := range plan.Rules {
		p := &plan.Rules[i]
		if !p.ID.IsUnknown() || p.Name.IsUnknown() {
			continue
		}
		if id, ok := byName[p.Name.ValueString()]; ok {
			p.ID = types.StringValue(id)
			changed = true
		}
	}
	if changed {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("rules"), plan.Rules)...)
	}
}

func (m *customRulesModel) toClient(ctx context.Context, diags *diag.Diagnostics) []client.CustomRule {
	out := make([]client.CustomRule, 0, len(m.Rules))
	for _, r := range m.Rules {
		cr := client.CustomRule{Name: r.Name.ValueString(), Enabled: r.Enabled.ValueBool(), Action: r.Action.ValueString(), Groups: [][]client.CustomCondition{}}
		if !r.ID.IsUnknown() && !r.ID.IsNull() {
			cr.ID = r.ID.ValueString()
		}
		if !r.RateLimitPerMinute.IsNull() {
			cr.RateLimit = &client.RateLimit{PerMinute: r.RateLimitPerMinute.ValueInt64()}
		}
		if s := r.Skip; s != nil {
			cr.Skip = &client.CustomSkip{Remaining: s.Remaining.ValueBool(), RateLimit: s.RateLimit.ValueBool(), Challenge: s.Challenge.ValueBool(), Waf: s.Waf.ValueBool(), WafRules: []int64{}}
			if !s.WafRules.IsNull() {
				diags.Append(s.WafRules.ElementsAs(ctx, &cr.Skip.WafRules, false)...)
			}
		}
		for _, g := range r.Groups {
			group := make([]client.CustomCondition, 0, len(g.Conditions))
			for _, c := range g.Conditions {
				cc := client.CustomCondition{Field: c.Field.ValueString(), Name: optString(c.Name), Op: c.Op.ValueString(), Values: []string{},
					IgnoreCase: c.IgnoreCase.ValueBool(), Negate: c.Negate.ValueBool()}
				if !c.Values.IsNull() {
					diags.Append(c.Values.ElementsAs(ctx, &cc.Values, false)...)
				}
				group = append(group, cc)
			}
			cr.Groups = append(cr.Groups, group)
		}
		out = append(out, cr)
	}
	return out
}

func (m *customRulesModel) fillComputed(v *client.CustomRulesView) {
	m.ID = types.StringValue(v.AppID)
	m.AppID = types.StringValue(v.AppID)
	m.Allowed = types.BoolValue(v.Allowed)
	m.Inactive = types.BoolValue(v.Inactive)
	m.PathRules = types.Int64Value(v.PathRules)
	m.ETag = types.StringValue(v.ETag)
}

// fill replaces the rules with what the API stores, for Read and import.
func (m *customRulesModel) fill(v *client.CustomRulesView) {
	m.fillComputed(v)
	m.Rules = make([]customRuleModel, 0, len(v.Rules))
	for _, r := range v.Rules {
		rule := customRuleModel{
			ID: types.StringValue(r.ID), Name: types.StringValue(r.Name), Enabled: types.BoolValue(r.Enabled), Action: types.StringValue(r.Action),
			RateLimitPerMinute: types.Int64Null(), Groups: make([]customGroupModel, 0, len(r.Groups)),
		}
		if r.RateLimit != nil {
			rule.RateLimitPerMinute = types.Int64Value(r.RateLimit.PerMinute)
		}
		if s := r.Skip; s != nil {
			rule.Skip = &customSkipModel{Remaining: types.BoolValue(s.Remaining), RateLimit: types.BoolValue(s.RateLimit), Challenge: types.BoolValue(s.Challenge),
				Waf: types.BoolValue(s.Waf), WafRules: types.SetNull(types.Int64Type)}
			if len(s.WafRules) > 0 {
				rule.Skip.WafRules = int64Set(s.WafRules)
			}
		}
		for _, g := range r.Groups {
			group := customGroupModel{Conditions: make([]customConditionModel, 0, len(g))}
			for _, c := range g {
				cond := customConditionModel{Field: types.StringValue(c.Field), Name: strPtrValue(c.Name), Op: types.StringValue(c.Op),
					Values: types.ListNull(types.StringType), IgnoreCase: types.BoolValue(c.IgnoreCase), Negate: types.BoolValue(c.Negate)}
				if c.Op != "exists" {
					cond.Values = stringList(c.Values)
				}
				group.Conditions = append(group.Conditions, cond)
			}
			rule.Groups = append(rule.Groups, group)
		}
		m.Rules = append(m.Rules, rule)
	}
}

func (r *customRulesResource) apply(ctx context.Context, plan *customRulesModel, etag string, diags *diag.Diagnostics) bool {
	rules := plan.toClient(ctx, diags)
	if diags.HasError() {
		return false
	}
	v, err := r.client.SetCustomRules(ctx, plan.AppID.ValueString(), rules, etag)
	if client.IsPreconditionFailed(err) {
		diags.AddError("Firewall rules changed elsewhere",
			"The app's firewall rules changed in the dashboard, the API or another run after Terraform read them. Run terraform plan again to see the change, then apply.")
		return false
	}
	if err != nil {
		apiError(diags, "set firewall rules", err)
		return false
	}
	if len(v.Rules) != len(plan.Rules) {
		diags.AddError("Unexpected API response", fmt.Sprintf("Sent %d firewall rules, the API returned %d.", len(plan.Rules), len(v.Rules)))
		return false
	}
	plan.fillComputed(v)
	for i := range plan.Rules {
		plan.Rules[i].ID = types.StringValue(v.Rules[i].ID)
	}
	return true
}

func (r *customRulesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan customRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Rules == nil {
		plan.Rules = []customRuleModel{}
	}
	// The resource takes over whatever the app has, like codigate_app_edge_rules.
	if r.apply(ctx, &plan, "", &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *customRulesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state customRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	v, err := r.client.CustomRules(ctx, state.AppID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read firewall rules", err)
		return
	}
	state.fill(v)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *customRulesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state customRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Rules == nil {
		plan.Rules = []customRuleModel{}
	}
	if r.apply(ctx, &plan, state.ETag.ValueString(), &resp.Diagnostics) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *customRulesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state customRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := r.client.SetCustomRules(ctx, state.AppID.ValueString(), nil, ""); err != nil && !client.IsNotFound(err) {
		apiError(&resp.Diagnostics, "remove firewall rules", err)
	}
}

func (r *customRulesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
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
