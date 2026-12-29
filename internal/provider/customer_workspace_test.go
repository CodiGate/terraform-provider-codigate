package provider

import (
	"fmt"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const testPartnerToken = "cgm_partner"

func TestCustomerWorkspaceResource(t *testing.T) {
	api, _ := fake(t)
	srv := api.Start()
	t.Cleanup(srv.Close)
	api.PartnerToken = testPartnerToken
	existing := api.AddCustomer("Garage", "partner_basic")
	const res = "codigate_customer_workspace.dentist"
	cfg := func(body string) string {
		return fmt.Sprintf(`
provider "codigate" {
  api_url = %[1]q
  token   = %[2]q
}
data "codigate_customer_workspaces" "all" {
  depends_on = [codigate_customer_workspace.dentist]
}
resource "codigate_customer_workspace" "dentist" {
%[4]s
}`, srv.URL+"/api/v1", testPartnerToken, existing, body)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if c := api.Customers(); len(c) != 1 || c[0].ID != existing {
				return fmt.Errorf("only the customer made outside Terraform should be left: %+v", c)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config:      cfg(`  name = "Tandarts"` + "\n" + `  plan = "partner_nfr"`),
				ExpectError: matches(`partner_basic`),
			},
			{
				Config: cfg(`  name = "Tandarts"` + "\n" + `  plan = "partner_basic"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(res, "id"),
					resource.TestCheckResourceAttr(res, "slug", "tandarts"),
					resource.TestCheckResourceAttr(res, "deletion_protection", "true"),
					resource.TestCheckResourceAttr("data.codigate_customer_workspaces.all", "customers.#", "2"),
				),
			},
			{
				Config: cfg(`  name = "Tandarts Zuid"` + "\n" + `  plan = "partner_compliance"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "name", "Tandarts Zuid"),
					resource.TestCheckResourceAttr(res, "plan", "partner_compliance"),
					resource.TestCheckResourceAttr(res, "slug", "tandarts"),
				),
			},
			{
				Config:      cfg(`  name = "Tandarts Zuid"` + "\n" + `  plan = "partner_compliance"`),
				Destroy:     true,
				ExpectError: matches(`Deletion protection is on`),
			},
			{
				Config: cfg(`  name = "Tandarts Zuid"` + "\n" + `  plan = "partner_compliance"` + "\n" + `  deletion_protection = false`),
			},
			{
				ResourceName: res, ImportState: true, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"deletion_protection"},
			},
		},
	})
}

// A provider with workspace set manages that customer's resources with the partner token.
func TestPartnerTokenInCustomerWorkspace(t *testing.T) {
	api, _ := fake(t)
	srv := api.Start()
	t.Cleanup(srv.Close)
	api.PartnerToken = testPartnerToken
	garage := api.AddCustomer("Garage", "partner_basic")
	cfg := func(ws string) string {
		return fmt.Sprintf(`
provider "codigate" {
  api_url   = %q
  token     = %q
  workspace = %q
}
resource "codigate_agent" "nas" {
  name = "nas"
}`, srv.URL+"/api/v1", testPartnerToken, ws)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      cfg("ws_unknown"),
				ExpectError: matches(`not one of your customers`),
			},
			{
				Config: cfg(garage),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_agent.nas", "name", "nas"),
					func(*terraform.State) error {
						if !slices.Contains(api.WorkspaceHeaders, garage) {
							return fmt.Errorf("Codigate-Workspace not sent: %v", api.WorkspaceHeaders)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestCustomerWorkspaceFromTemplate(t *testing.T) {
	api, _ := fake(t)
	srv := api.Start()
	t.Cleanup(srv.Close)
	api.PartnerToken = testPartnerToken
	api.Templates = map[string][]string{"tpl_m365": {"entra_tenant_id"}}
	const res = "codigate_customer_workspace.dentist"
	cfg := func(body string) string {
		return fmt.Sprintf(`
provider "codigate" {
  api_url = %q
  token   = %q
}
resource "codigate_customer_workspace" "dentist" {
  name                = "Tandarts"
  plan                = "partner_basic"
  template            = "tpl_m365"
  contact_email       = "it@tandarts.nl"
  deletion_protection = false
%s
}`, srv.URL+"/api/v1", testPartnerToken, body)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg(""), ExpectError: matches(`entra_tenant_id`)},
			{
				Config: cfg(`  entra_tenant_id = "contoso.onmicrosoft.com"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "first_agent_token", "cga_from_template"),
					resource.TestCheckNoResourceAttr(res, "entra_admin_consent_url"),
				),
			},
			{
				// Create-only inputs: changing them later keeps the workspace and the agent token.
				Config: cfg(`  entra_tenant_id = "fabrikam.onmicrosoft.com"`),
				Check:  resource.TestCheckResourceAttr(res, "first_agent_token", "cga_from_template"),
			},
		},
	})
}
