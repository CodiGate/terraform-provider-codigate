package provider

import (
	"fmt"
	"testing"

	"github.com/codigate/terraform-provider-codigate/internal/client"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const customRulesBase = `
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
}
`

const customBlock = `
    {
      name   = "WordPress probes"
      action = "block"
      groups = [
        { conditions = [{ field = "path", op = "starts_with", values = ["/wp-admin", "/wp-login.php"] }] },
        { conditions = [{ field = "path", op = "ends_with", values = [".php"] }] },
      ]
    },`

const customRate = `
    {
      name                  = "Rate limit logins"
      action                = "rate_limit"
      rate_limit_per_minute = 10
      groups = [{ conditions = [
        { field = "method", op = "equals", values = ["POST"] },
        { field = "path", op = "starts_with", values = ["/login"] },
        { field = "country", op = "in", values = ["NL", "BE"], negate = true },
      ] }]
    },`

const customSkip = `
    {
      name    = "Signed webhooks"
      action  = "skip"
      enabled = false
      skip    = { challenge = true, waf_rules = [942100, 1000001] }
      groups = [{ conditions = [
        { field = "header", name = "X-Hub-Signature-256", op = "exists" },
        { field = "asn", op = "in", values = ["36459"] },
      ] }]
    },`

func customConfig(p string, rules ...string) string {
	body := ""
	for _, r := range rules {
		body += r
	}
	return p + customRulesBase + fmt.Sprintf(`
resource "codigate_app_custom_rules" "x" {
  app_id = codigate_app.x.id
  rules = [%s
  ]
}`, body)
}

// ruleID reads the id of the rule with the given name from state.
func ruleID(s *terraform.State, name string) string {
	attrs := s.RootModule().Resources["codigate_app_custom_rules.x"].Primary.Attributes
	for i := 0; i < 50; i++ {
		if attrs[fmt.Sprintf("rules.%d.name", i)] == name {
			return attrs[fmt.Sprintf("rules.%d.id", i)]
		}
	}
	return ""
}

func TestCustomRulesResource(t *testing.T) {
	api, p := fake(t)
	ids := map[string]string{}
	keepIDs := func(s *terraform.State) error {
		for _, n := range []string{"WordPress probes", "Rate limit logins", "Signed webhooks"} {
			ids[n] = ruleID(s, n)
		}
		return nil
	}
	sameIDs := func(names ...string) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			for _, n := range names {
				if got := ruleID(s, n); got == "" || got != ids[n] {
					return fmt.Errorf("rule %q has id %q, want %q", n, got, ids[n])
				}
			}
			return nil
		}
	}
	full := customConfig(p, customBlock, customRate, customSkip)
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: full,
				Check: resource.ComposeAggregateTestCheckFunc(
					stateCapture(&last),
					keepIDs,
					resource.TestCheckResourceAttrPair("codigate_app_custom_rules.x", "id", "codigate_app.x", "id"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.#", "3"),
					resource.TestMatchResourceAttr("codigate_app_custom_rules.x", "rules.0.id", matches(`^cr_`)),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.0.enabled", "true"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.1.groups.0.conditions.2.negate", "true"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.2.enabled", "false"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.2.skip.waf", "false"),
					resource.TestCheckTypeSetElemAttr("codigate_app_custom_rules.x", "rules.2.skip.waf_rules.*", "1000001"),
					resource.TestCheckNoResourceAttr("codigate_app_custom_rules.x", "rules.2.groups.0.conditions.0.values"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "allowed", "true"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "inactive", "false"),
					resource.TestCheckResourceAttrSet("codigate_app_custom_rules.x", "etag"),
				),
			},
			{
				ResourceName:      "codigate_app_custom_rules.x",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "codigate_app_custom_rules.x",
				ImportState:       true,
				ImportStateId:     "x.acme.codigate.app",
				ImportStateVerify: true,
			},
			{
				// Moving a rule and changing another keeps their ids; a renamed rule gets a new one.
				Config: customConfig(p, customSkip, customBlock, `
    {
      name                  = "Rate limit logins"
      action                = "rate_limit"
      rate_limit_per_minute = 20
      groups = [{ conditions = [{ field = "path", op = "starts_with", values = ["/login"] }] }]
    },`),
				Check: resource.ComposeAggregateTestCheckFunc(
					sameIDs("WordPress probes", "Rate limit logins", "Signed webhooks"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.0.name", "Signed webhooks"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.2.rate_limit_per_minute", "20"),
				),
			},
			{
				// Rules changed in the dashboard show up as a diff.
				PreConfig: func() {
					api.SetCustomRulesOutside(idOf(last, "codigate_app.x"), []client.CustomRule{})
				},
				Config:             full,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Rules removed elsewhere come back with new ids.
				Config: full,
				Check:  resource.TestMatchResourceAttr("codigate_app_custom_rules.x", "rules.0.id", matches(`^cr_`)),
			},
			{
				Config: customConfig(p),
				Check:  resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.#", "0"),
			},
		},
		CheckDestroy: func(*terraform.State) error {
			if got := api.CustomRulesFor(idOf(last, "codigate_app.x")); len(got) != 0 {
				return fmt.Errorf("destroy left %d rules", len(got))
			}
			return nil
		},
	})
}

// Values the API would rewrite, and combinations it refuses, fail at plan time.
func TestCustomRulesValidation(t *testing.T) {
	_, p := fake(t)
	rule := func(action, extra, conds string) string {
		return fmt.Sprintf(`
    {
      name   = "r"
      action = %q
      %s
      groups = [{ conditions = [%s] }]
    },`, action, extra, conds)
	}
	path := `{ field = "path", op = "starts_with", values = ["/x"] }`
	for _, c := range []struct{ name, rules, err string }{
		{"lowercase method", rule("block", "", `{ field = "method", op = "equals", values = ["post"] }`), `uppercase HTTP method`},
		{"AS prefix", rule("block", "", `{ field = "asn", op = "in", values = ["AS13335"] }`), `digits only`},
		{"non-canonical CIDR", rule("block", "", `{ field = "ip", op = "in", values = ["10.0.0.1/8"] }`), `Write "10.0.0.1/8" as "10.0.0.0/8"`},
		{"ignore_case on path", rule("block", "", `{ field = "path", op = "contains", values = ["x"], ignore_case = true }`), `always match case-insensitively`},
		{"values on exists", rule("block", "", `{ field = "cookie", name = "s", op = "exists", values = ["x"] }`), `exists takes no values`},
		{"header without name", rule("block", "", `{ field = "header", op = "contains", values = ["x"] }`), `needs the name`},
		{"name on path", rule("block", "", `{ field = "path", name = "x", op = "contains", values = ["x"] }`), `name only goes with`},
		{"operator", rule("block", "", `{ field = "country", op = "contains", values = ["NL"] }`), `country takes the operators`},
		{"two values for equals", rule("block", "", `{ field = "path", op = "equals", values = ["/a", "/b"] }`), `equals takes one value`},
		{"rate limit without number", rule("rate_limit", "", path), `Set rate_limit_per_minute`},
		{"skip without parts", rule("skip", "skip = {}", path), `Nothing to skip`},
		{"skip waf and rules", rule("skip", "skip = { waf = true, waf_rules = [942100] }", path), `not both`},
		{"unknown bot class", rule("block", "", `{ field = "bot", op = "in", values = ["googlebot"] }`), `not a bot class`},
		{"bot ignore_case", rule("block", "", `{ field = "bot", op = "in", values = ["verified"], ignore_case = true }`), `ignore_case does not go with bot`},
		{"bot operator", rule("block", "", `{ field = "bot", op = "contains", values = ["ai"] }`), `bot takes the operators`},
		{"skip on spoofable bot", rule("skip", "skip = { challenge = true }", `{ field = "bot", op = "in", values = ["verified", "ai_crawler"] }`), `can only use bot "verified"`},
		{"unknown warning sign", rule("block", "", `{ field = "reputation", op = "in", values = ["vpn"] }`), `not a warning sign`},
		{"ja4", rule("block", "", `{ field = "ja4", op = "equals", values = ["t13d"] }`), `not a JA4 fingerprint`},
		{"ja4 ignore_case", rule("block", "", `{ field = "ja4", op = "equals", values = ["t13d1516h2_8daaf6152771_e5627efa2ab1"], ignore_case = true }`), `ignore_case does not go with ja4`},
		{"duplicate names", rule("block", "", path) + rule("log", "", path), `Duplicate name`},
		{"untrimmed name", `{ name = " r", action = "block", groups = [{ conditions = [` + path + `] }] },`, `leading or trailing spaces`},
	} {
		t.Run(c.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: customConfig(p, c.rules), PlanOnly: true, ExpectError: matches(c.err)}},
			})
		})
	}
}

// On a plan without firewall rules, rules are refused and an empty list is fine.
func TestCustomRulesPlanGate(t *testing.T) {
	api, p := fake(t)
	api.CustomRulesBlocked = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: customConfig(p, customBlock), ExpectError: matches(`Business and Team plans`)},
			{
				Config: customConfig(p),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "allowed", "false"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "inactive", "false"),
				),
			},
		},
	})
}

// The bot field (P3-46, ADR 0059): block self-declared AI crawlers, let verified crawlers past the checks.
func TestCustomRulesBotField(t *testing.T) {
	_, p := fake(t)
	bots := `
    {
      name   = "Block AI crawlers"
      action = "block"
      groups = [{ conditions = [{ field = "bot", op = "in", values = ["ai_crawler", "ai_assistant"] }] }]
    },
    {
      name   = "Verified bots skip checks"
      action = "skip"
      skip   = { rate_limit = true, challenge = true }
      groups = [{ conditions = [
        { field = "bot", op = "equals", values = ["verified"] },
        { field = "bot", op = "in", values = ["ai_crawler", "ai_assistant"], negate = true },
      ] }]
    },`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: customConfig(p, bots),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.#", "2"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.0.groups.0.conditions.0.field", "bot"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.0.groups.0.conditions.0.values.1", "ai_assistant"),
					resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.1.groups.0.conditions.1.negate", "true"),
				),
			},
			{Config: customConfig(p, bots), PlanOnly: true},
			{
				// The warning signs and the TLS fingerprint (ADR 0067).
				Config: customConfig(p, `
    {
      name   = "Suspicious logins"
      action = "challenge"
      groups = [
        { conditions = [{ field = "reputation", op = "in", values = ["tor", "abuse"] }] },
        { conditions = [{ field = "ja4", op = "equals", values = ["t13d1516h2_8daaf6152771_e5627efa2ab1"] }] },
      ]
    },`),
				Check: resource.TestCheckResourceAttr("codigate_app_custom_rules.x", "rules.0.groups.1.conditions.0.field", "ja4"),
			},
		},
	})
}
