package provider

import (
	"fmt"
	"testing"

	"github.com/codigate/terraform-provider-codigate/internal/client"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const protectLogin = `
    {
      kind  = "login"
      paths = ["/login", "/api/login"]
      account = {
        field            = "user[email]"
        failed_statuses  = [401, 422]
        failed_redirects = ["/login"]
      }
    },`

const protectForm = `
    {
      kind       = "form"
      mode       = "enforce"
      paths      = ["/contact"]
      per_hour   = 20
      alert      = false
      check      = "always"
      check_from = [codigate_app.web.id]
    },`

func protectConfig(p string, entries ...string) string {
	body := ""
	for _, e := range entries {
		body += e
	}
	return p + customRulesBase + fmt.Sprintf(`
resource "codigate_app" "web" {
  name     = "Web"
  hostname = "www.acme.codigate.app"
  agent_id = codigate_agent.a.id
}
resource "codigate_app_protected_paths" "x" {
  app_id  = codigate_app.x.id
  entries = [%s
  ]
}`, body)
}

func TestProtectedPathsResource(t *testing.T) {
	api, p := fake(t)
	const res = "codigate_app_protected_paths.x"
	entryID := func(s *terraform.State, i int) string {
		return s.RootModule().Resources[res].Primary.Attributes[fmt.Sprintf("entries.%d.id", i)]
	}
	var login, form string
	var last *terraform.State
	full := protectConfig(p, protectLogin, protectForm)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: full,
				Check: resource.ComposeAggregateTestCheckFunc(
					stateCapture(&last),
					func(s *terraform.State) error { login, form = entryID(s, 0), entryID(s, 1); return nil },
					resource.TestMatchResourceAttr(res, "entries.0.id", matches(`^pp_`)),
					resource.TestCheckResourceAttr(res, "entries.0.mode", "watch"),
					resource.TestCheckResourceAttr(res, "entries.0.per_minute", "10"),
					resource.TestCheckResourceAttr(res, "entries.0.per_hour", "60"),
					resource.TestCheckResourceAttr(res, "entries.0.alert", "true"),
					resource.TestCheckResourceAttr(res, "entries.0.check", "suspicious"),
					resource.TestCheckResourceAttr(res, "entries.0.account.per_hour", "10"),
					resource.TestCheckNoResourceAttr(res, "entries.0.check_from"),
					resource.TestCheckTypeSetElemAttrPair(res, "entries.1.check_from.*", "codigate_app.web", "id"),
					resource.TestCheckNoResourceAttr(res, "entries.1.account"),
				),
			},
			{Config: full, PlanOnly: true},
			{ResourceName: res, ImportState: true, ImportStateVerify: true},
			{ResourceName: res, ImportState: true, ImportStateId: "x.acme.codigate.app", ImportStateVerify: true},
			{
				// Moving an entry, or changing it while one path stays, keeps the id.
				Config: protectConfig(p, protectForm, `
    {
      kind  = "signup"
      paths = ["/register"]
    },
    {
      kind  = "login"
      mode  = "enforce"
      paths = ["/login"]
    },`),
				Check: func(s *terraform.State) error {
					if entryID(s, 0) != form || entryID(s, 2) != login || entryID(s, 1) == login || entryID(s, 1) == form || entryID(s, 1) == "" {
						return fmt.Errorf("ids %s %s %s, want %s, a new one, %s", entryID(s, 0), entryID(s, 1), entryID(s, 2), form, login)
					}
					return nil
				},
			},
			{
				PreConfig:          func() { api.SetProtectedPathsOutside(idOf(last, "codigate_app.x"), []client.ProtectedPath{}) },
				Config:             full,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: full},
			{Config: protectConfig(p), Check: resource.TestCheckResourceAttr(res, "entries.#", "0")},
			{Config: full},
		},
		CheckDestroy: func(*terraform.State) error {
			if got := api.ProtectedPathsFor(idOf(last, "codigate_app.x")); len(got) != 0 {
				return fmt.Errorf("destroy left %d entries", len(got))
			}
			return nil
		},
	})
}

func TestProtectedPathsValidation(t *testing.T) {
	_, p := fake(t)
	for _, c := range []struct{ name, entries, err string }{
		{"path twice", `{ kind = "login", paths = ["/login"] }, { kind = "form", paths = ["/login"] },`, `more than one entry`},
		{"uppercase path", `{ kind = "login", paths = ["/Login"] },`, `(?i)lowercase`},
		{"no path", `{ kind = "login", paths = [] },`, `1`},
		{"kind", `{ kind = "admin", paths = ["/x"] },`, `login`},
		{"failed answer on a signup", `{ kind = "signup", paths = ["/x"], account = { field = "email", failed_statuses = [401] } },`, `Only a login page`},
		{"apps and always", `{ kind = "login", paths = ["/x"], check = "always", account = { field = "email", apps = true } },`, `can't pass`},
		{"field name", `{ kind = "login", paths = ["/x"], account = { field = "a&b" } },`, `not a field name`},
		{"check_from", `{ kind = "login", paths = ["/x"], check_from = ["www.example.com"] },`, `not an app id`},
	} {
		t.Run(c.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: protectConfig(p, c.entries), PlanOnly: true, ExpectError: matches(c.err)}},
			})
		})
	}
}
