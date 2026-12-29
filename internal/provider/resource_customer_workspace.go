package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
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

// partnerPlans are the plans a partner chooses for a customer (ADR 0057); partner_nfr is set by Codigate.
var partnerPlans = []string{"partner_basic", "partner_compliance", "business"}

var _ resource.ResourceWithImportState = (*customerWorkspaceResource)(nil)

const createOnly = "Used only when the workspace is created; changing it later changes nothing."

type customerWorkspaceResource struct{ resourceBase }

type customerWorkspaceModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	Plan               types.String `tfsdk:"plan"`
	Slug               types.String `tfsdk:"slug"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	Template           types.String `tfsdk:"template"`
	EntraTenantID      types.String `tfsdk:"entra_tenant_id"`
	EntraClientID      types.String `tfsdk:"entra_client_id"`
	EntraClientSecret  types.String `tfsdk:"entra_client_secret"`
	EmailDomain        types.String `tfsdk:"email_domain"`
	ContactEmail       types.String `tfsdk:"contact_email"`
	FirstAgentToken    types.String `tfsdk:"first_agent_token"`
	EntraConsentURL    types.String `tfsdk:"entra_admin_consent_url"`
}

func newCustomerWorkspaceResource() resource.Resource { return &customerWorkspaceResource{} }

func (r *customerWorkspaceResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_customer_workspace"
}

func (r *customerWorkspaceResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A customer workspace of an MSP partner (ADR 0058). Needs a partner token (cgm_) with the admin role; the partner " +
			"is billed for it from the day it is created. Manage what is inside with a second provider alias whose workspace is this id. A template (tpl_...) sets up login, edge rules, alerts and a first agent at creation. " +
			"Import with the workspace id.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true, Description: "Workspace id, ws_....",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required: true, Description: "Name of the customer (at most 100 characters). Renaming keeps the slug and the app addresses.",
				Validators: []validator.String{stringCheck{desc: "1-100 characters", check: lengthCheck(1, 100)}},
			},
			"plan": schema.StringAttribute{
				Required: true, Description: "partner_basic, partner_compliance or business. A dearer plan is billed from the day of the change.",
				Validators: []validator.String{oneOf(partnerPlans...)},
			},
			"slug": schema.StringAttribute{
				Computed: true, Description: "The workspace's slug: part of its app addresses.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"template": schema.StringAttribute{
				Optional: true, Description: "Template id, tpl_... (partner page or GET /api/v1/partner/templates). " + createOnly,
			},
			"entra_tenant_id": schema.StringAttribute{
				Optional: true, Description: "The customer's Entra tenant id (GUID) or domain, for a template with Entra ID login. " + createOnly,
			},
			"entra_client_id": schema.StringAttribute{
				Optional: true, Description: "Client id of the customer's own Entra app, when the template has no multi-tenant app. " + createOnly,
			},
			"entra_client_secret": schema.StringAttribute{
				Optional: true, Sensitive: true, Description: "Client secret of the customer's own Entra app, with entra_client_id. " + createOnly,
			},
			"email_domain": schema.StringAttribute{
				Optional: true, Description: "The customer's email domain, for a template with email-code login and no domains of its own. " + createOnly,
			},
			"contact_email": schema.StringAttribute{
				Optional: true, Description: "Invite this customer contact as workspace admin, on behalf of the person who made the partner token. " + createOnly,
			},
			"first_agent_token": schema.StringAttribute{
				Computed: true, Sensitive: true, Description: "Token of the template's first agent (cga_...), only known after creation; null without one or after import.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"entra_admin_consent_url": schema.StringAttribute{
				Computed: true, Description: "Where the customer's Entra admin consents once to your multi-tenant app; null otherwise.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				Description: "While true (the default) destroying fails: deleting a customer workspace removes its apps, agents and logs. Set to false and apply first.",
			},
		},
	}
}

func (m *customerWorkspaceModel) fill(c *client.Customer) {
	m.ID = types.StringValue(c.ID)
	m.Name = types.StringValue(c.Name)
	m.Plan = types.StringValue(c.Plan)
	m.Slug = types.StringValue(c.Slug)
	if m.DeletionProtection.IsNull() || m.DeletionProtection.IsUnknown() {
		m.DeletionProtection = types.BoolValue(true)
	}
}

func (r *customerWorkspaceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan customerWorkspaceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	c, setup, err := r.client.CreateCustomer(ctx, client.NewCustomer{
		Name: plan.Name.ValueString(), Plan: plan.Plan.ValueString(), Template: plan.Template.ValueString(),
		EntraTenantID: plan.EntraTenantID.ValueString(), EntraClientID: plan.EntraClientID.ValueString(),
		EntraClientSecret: plan.EntraClientSecret.ValueString(), EmailDomain: plan.EmailDomain.ValueString(),
		ContactEmail: plan.ContactEmail.ValueString(),
	})
	if err != nil {
		apiError(&resp.Diagnostics, "create customer workspace", err)
		return
	}
	plan.fill(c)
	plan.FirstAgentToken, plan.EntraConsentURL = types.StringNull(), types.StringNull()
	if setup != nil {
		plan.FirstAgentToken = types.StringPointerValue(setup.AgentToken)
		plan.EntraConsentURL = types.StringPointerValue(setup.EntraAdminConsentURL)
		if len(setup.Skipped) > 0 {
			resp.Diagnostics.AddWarning("Template parts skipped", "Not in the plan of "+c.Name+", so skipped: "+strings.Join(setup.Skipped, ", ")+".")
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *customerWorkspaceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state customerWorkspaceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	c, err := r.client.Customer(ctx, state.ID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read customer workspace", err)
		return
	}
	state.fill(c)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *customerWorkspaceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state customerWorkspaceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var u client.CustomerUpdate
	if !plan.Name.Equal(state.Name) {
		u.Name = plan.Name.ValueStringPointer()
	}
	if !plan.Plan.Equal(state.Plan) {
		u.Plan = plan.Plan.ValueStringPointer()
	}
	c := &client.Customer{ID: state.ID.ValueString(), Name: state.Name.ValueString(), Plan: state.Plan.ValueString(), Slug: state.Slug.ValueString()}
	if u.Name != nil || u.Plan != nil {
		var err error
		if c, err = r.client.UpdateCustomer(ctx, state.ID.ValueString(), u); err != nil {
			apiError(&resp.Diagnostics, "update customer workspace", err)
			return
		}
	}
	plan.fill(c)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *customerWorkspaceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state customerWorkspaceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.DeletionProtection.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
			"Deleting "+state.Name.ValueString()+" ("+state.ID.ValueString()+") removes its apps, agents and logs. Set deletion_protection = false and apply, then destroy.")
		return
	}
	if err := r.client.DeleteCustomer(ctx, state.ID.ValueString()); err != nil && !client.IsNotFound(err) {
		apiError(&resp.Diagnostics, "delete customer workspace", err)
	}
}

func (r *customerWorkspaceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("deletion_protection"), true)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("first_agent_token"), types.StringNull())...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("entra_admin_consent_url"), types.StringNull())...)
}

type customerWorkspacesDataSource struct{ dataSourceBase }

type customerItemModel struct {
	ID        types.String `tfsdk:"id"`
	Name      types.String `tfsdk:"name"`
	Slug      types.String `tfsdk:"slug"`
	Plan      types.String `tfsdk:"plan"`
	Suspended types.Bool   `tfsdk:"suspended"`
}

type customerWorkspacesModel struct {
	Customers []customerItemModel `tfsdk:"customers"`
}

func newCustomerWorkspacesDataSource() datasource.DataSource { return &customerWorkspacesDataSource{} }

func (d *customerWorkspacesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_customer_workspaces"
}

func (d *customerWorkspacesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = dsschema.Schema{
		Description: "The customer workspaces of the MSP partner of the partner token (cgm_), by name.",
		Attributes: map[string]dsschema.Attribute{
			"customers": dsschema.ListNestedAttribute{
				Computed: true,
				NestedObject: dsschema.NestedAttributeObject{Attributes: map[string]dsschema.Attribute{
					"id":        dsschema.StringAttribute{Computed: true, Description: "Workspace id, ws_...."},
					"name":      dsschema.StringAttribute{Computed: true},
					"slug":      dsschema.StringAttribute{Computed: true},
					"plan":      dsschema.StringAttribute{Computed: true},
					"suspended": dsschema.BoolAttribute{Computed: true, Description: "Codigate suspended the workspace."},
				}},
			},
		},
	}
}

func (d *customerWorkspacesDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	list, err := d.client.Customers(ctx)
	if err != nil {
		apiError(&resp.Diagnostics, "list customer workspaces", err)
		return
	}
	out := customerWorkspacesModel{Customers: []customerItemModel{}}
	for _, c := range list {
		out.Customers = append(out.Customers, customerItemModel{
			ID: types.StringValue(c.ID), Name: types.StringValue(c.Name), Slug: types.StringValue(c.Slug),
			Plan: types.StringValue(c.Plan), Suspended: types.BoolValue(c.Suspended),
		})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}
