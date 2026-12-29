package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestAppDefaultsResource(t *testing.T) {
	api, p := fake(t)
	const res = "codigate_workspace_app_defaults.this"
	cfg := func(body string) string {
		return p + `
resource "codigate_identity_provider" "codes" {
  name = "Email codes"
  type = "email"
}
resource "codigate_workspace_app_defaults" "this" {
` + body + `
}`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if d := api.AppDefaults(); d.Access != nil || d.EdgeRules != nil {
				return fmt.Errorf("app defaults not cleared after destroy: %+v", d)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config:      cfg(`  identity_provider_ids = [codigate_identity_provider.codes.id]`),
				ExpectError: matches(`needs a policy`),
			},
			{
				Config: cfg(`
  identity_provider_ids = [codigate_identity_provider.codes.id]
  policy = { email_domains = ["acme.com"] }
  edge_rules = {
    deny_countries        = ["RU"]
    rate_limit_per_minute = 300
    waf                   = { mode = "block" }
  }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "workspace"),
					resource.TestCheckResourceAttrPair(res, "identity_provider_ids.0", "codigate_identity_provider.codes", "id"),
					resource.TestCheckResourceAttr(res, "policy.email_domains.0", "acme.com"),
					resource.TestCheckResourceAttr(res, "edge_rules.waf.mode", "block"),
					resource.TestCheckResourceAttr(res, "edge_rules.managed_rules", "true"),
					resource.TestCheckResourceAttr(res, "edge_rules.rate_limit_per_minute", "300"),
					func(*terraform.State) error {
						d := api.AppDefaults()
						if d.Access == nil || d.EdgeRules == nil || d.EdgeRules.Waf == nil || d.EdgeRules.Waf.Mode != "block" {
							return fmt.Errorf("defaults not stored: %+v", d)
						}
						return nil
					},
				),
			},
			{
				ResourceName:      res,
				ImportState:       true,
				ImportStateId:     "workspace",
				ImportStateVerify: true,
			},
			{
				// Only edge rules: the sign-in default is cleared.
				Config: cfg(`  edge_rules = { allow_countries = ["NL", "BE"] }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(res, "identity_provider_ids"),
					resource.TestCheckNoResourceAttr(res, "policy"),
					resource.TestCheckNoResourceAttr(res, "edge_rules.waf"),
					resource.TestCheckResourceAttr(res, "edge_rules.allow_countries.#", "2"),
					func(*terraform.State) error {
						if d := api.AppDefaults(); d.Access != nil {
							return fmt.Errorf("access default not cleared: %+v", d.Access)
						}
						return nil
					},
				),
			},
		},
	})
}
