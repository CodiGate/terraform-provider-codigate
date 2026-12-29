package provider

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/codigate/terraform-provider-codigate/internal/fakeapi"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const (
	testAdminToken  = "cgt_test_admin"
	testViewerToken = "cgt_test_viewer"
)

var factories = map[string]func() (tfprotov6.ProviderServer, error){
	"codigate": providerserver.NewProtocol6WithError(New("test")()),
}

// fake starts an in-memory API for one test and returns it with the provider block that points at it.
func fake(t *testing.T) (*fakeapi.API, string) {
	t.Helper()
	api := fakeapi.New(testAdminToken, testViewerToken)
	srv := api.Start()
	t.Cleanup(srv.Close)
	return api, fmt.Sprintf("provider \"codigate\" {\n  api_url = %q\n  token   = %q\n}\n", srv.URL+"/api/v1", testAdminToken)
}

// idOf reads the id of a resource in state, for drift helpers that run between steps.
func idOf(s *terraform.State, addr string) string {
	if s == nil {
		return ""
	}
	if r, ok := s.RootModule().Resources[addr]; ok {
		return r.Primary.ID
	}
	return ""
}

// removeOutside deletes the object behind addr in the fake, as someone in the dashboard would.
// last is read when the step runs, not when the test case is built.
func removeOutside(api *fakeapi.API, addr string, last **terraform.State) func() {
	return func() { api.Remove(idOf(*last, addr)) }
}

// stateCapture remembers the state after a step so a later PreConfig can find ids.
func stateCapture(dst **terraform.State) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		*dst = s
		return nil
	}
}

func matches(re string) *regexp.Regexp { return regexp.MustCompile(re) }

func TestProviderNeedsToken(t *testing.T) {
	t.Setenv("CODIGATE_API_TOKEN", "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      `data "codigate_workspace" "this" {}`,
			ExpectError: matches(`CODIGATE_API_TOKEN`),
		}},
	})
}

func TestProviderReadsEnvironment(t *testing.T) {
	api := fakeapi.New(testAdminToken, testViewerToken)
	srv := api.Start()
	defer srv.Close()
	t.Setenv("CODIGATE_API_URL", srv.URL+"/api/v1")
	t.Setenv("CODIGATE_API_TOKEN", testViewerToken)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: `data "codigate_workspace" "this" {}`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "id", "ws_fake"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "slug", "acme"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "app_domain", "acme.codigate.app"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "plan", "business"),
				resource.TestCheckNoResourceAttr("data.codigate_workspace.this", "packages.apps"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "limits.apps", "40"),
				resource.TestCheckNoResourceAttr("data.codigate_workspace.this", "limits.max_apps"),
				resource.TestCheckNoResourceAttr("data.codigate_workspace.this", "limits.domains"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "limits.traffic_gb", "5000"),
				resource.TestCheckResourceAttr("data.codigate_workspace.this", "limits.share_mbit", "500"),
			),
		}},
	})
}

func TestViewerTokenCannotWrite(t *testing.T) {
	api := fakeapi.New(testAdminToken, testViewerToken)
	srv := api.Start()
	defer srv.Close()
	cfg := fmt.Sprintf("provider \"codigate\" {\n  api_url = %q\n  token = %q\n}\n", srv.URL+"/api/v1", testViewerToken)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      cfg + `resource "codigate_agent" "a" { name = "x" }`,
			ExpectError: matches(`can only read`),
		}},
	})
}

func TestAgentResource(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	var firstToken string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: p + `resource "codigate_agent" "a" { name = "home-lab" }`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_agent.a", "id", matches(`^agt_`)),
					resource.TestCheckResourceAttr("codigate_agent.a", "name", "home-lab"),
					resource.TestMatchResourceAttr("codigate_agent.a", "token", matches(`^cga_`)),
					resource.TestCheckResourceAttrSet("codigate_agent.a", "created_at"),
					func(s *terraform.State) error {
						firstToken = s.RootModule().Resources["codigate_agent.a"].Primary.Attributes["token"]
						return nil
					},
					stateCapture(&last),
				),
			},
			{
				// Renaming keeps the agent and its token.
				Config: p + `resource "codigate_agent" "a" { name = "home-lab-2" }`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_agent.a", "name", "home-lab-2"),
					func(s *terraform.State) error {
						if idOf(s, "codigate_agent.a") != idOf(last, "codigate_agent.a") {
							return fmt.Errorf("rename replaced the agent")
						}
						if got := s.RootModule().Resources["codigate_agent.a"].Primary.Attributes["token"]; got != firstToken {
							return fmt.Errorf("rename changed the token")
						}
						return nil
					},
				),
			},
			{
				// Changing rotate_trigger rotates the token in place.
				Config: p + `resource "codigate_agent" "a" {
  name           = "home-lab-2"
  rotate_trigger = "2026-01"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_agent.a", "rotate_trigger", "2026-01"),
					func(s *terraform.State) error {
						if idOf(s, "codigate_agent.a") != idOf(last, "codigate_agent.a") {
							return fmt.Errorf("rotate replaced the agent")
						}
						got := s.RootModule().Resources["codigate_agent.a"].Primary.Attributes["token"]
						if got == firstToken || !strings.HasPrefix(got, "cga_") {
							return fmt.Errorf("rotate did not issue a new token: %q", got)
						}
						return nil
					},
				),
			},
			{
				ResourceName:            "codigate_agent.a",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"token", "rotate_trigger"},
			},
			{
				// Deleted in the dashboard: the next refresh drops it and plans a create.
				PreConfig:          removeOutside(api, "codigate_agent.a", &last),
				Config:             p + `resource "codigate_agent" "a" { name = "home-lab-2" }`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
		CheckDestroy: func(*terraform.State) error {
			if ids := api.IDs(); len(ids) != 0 {
				return fmt.Errorf("left behind: %v", ids)
			}
			return nil
		},
	})
}

func TestAgentAlertsMuted(t *testing.T) {
	api, p := fake(t)
	agent := func(name, extra string) string {
		return p + fmt.Sprintf("resource \"codigate_agent\" \"a\" {\n  name = %q\n%s\n}\n", name, extra)
	}
	var token string
	sameToken := func(s *terraform.State) error {
		got := s.RootModule().Resources["codigate_agent.a"].Primary.Attributes["token"]
		if token == "" {
			token = got
		}
		if got == "" || got != token {
			return fmt.Errorf("the token changed")
		}
		return nil
	}
	muted := func(want string) resource.TestCheckFunc {
		return resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_agent.a", "alerts_muted", want), sameToken)
	}
	patches := func(want int) resource.TestCheckFunc {
		return func(*terraform.State) error {
			n := 0
			for _, r := range api.Requests() {
				if strings.HasPrefix(r, "PATCH ") {
					n++
				}
			}
			if n != want {
				return fmt.Errorf("%d PATCH requests, want %d", n, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			// Muted from the start; the token survives the second request.
			{Config: agent("laptop", "  alerts_muted = true"), Check: resource.ComposeAggregateTestCheckFunc(muted("true"), patches(1))},
			{ResourceName: "codigate_agent.a", ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"token"}},
			// Name and mute go in one request.
			{Config: agent("server", ""), Check: resource.ComposeAggregateTestCheckFunc(muted("false"), resource.TestCheckResourceAttr("codigate_agent.a", "name", "server"), patches(2))},
			{Config: agent("server", "  alerts_muted = true"), Check: resource.ComposeAggregateTestCheckFunc(muted("true"), patches(3))},
			{Config: agent("server", "  alerts_muted = true"), PlanOnly: true},
		},
	})
}

func TestUnmutedAgentSendsNothingAnOlderControlPlaneRefuses(t *testing.T) {
	api, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: p + `resource "codigate_agent" "a" { name = "nas" }`,
			Check: func(*terraform.State) error {
				for _, r := range api.Requests() {
					if strings.HasPrefix(r, "PATCH ") {
						return fmt.Errorf("unexpected %s", r)
					}
				}
				return nil
			},
		}},
	})
}

func rotations(api *fakeapi.API) int {
	n := 0
	for _, r := range api.Requests() {
		if strings.HasSuffix(r, "/rotate") {
			n++
		}
	}
	return n
}

// An imported agent adopts the configured rotate_trigger without rotating its token, so importing
// a running agent doesn't disconnect it; a later change of the trigger still rotates.
func TestAgentImportAdoptsRotateTrigger(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	cfg := func(trigger string) string {
		return p + fmt.Sprintf("resource \"codigate_agent\" \"a\" {\n  name           = \"home-lab\"\n  rotate_trigger = %q\n}\n", trigger)
	}
	noRotation := func(*terraform.State) error {
		if n := rotations(api); n != 0 {
			return fmt.Errorf("rotated %d times", n)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: cfg("r1"), Check: resource.ComposeAggregateTestCheckFunc(noRotation, stateCapture(&last))},
			{
				// Forget the agent without deleting it, then import it as an existing agent.
				Config: p + "removed {\n  from = codigate_agent.a\n  lifecycle {\n    destroy = false\n  }\n}\n",
			},
			{
				Config:             cfg("r1"),
				ResourceName:       "codigate_agent.a",
				ImportState:        true,
				ImportStatePersist: true,
				ImportStateIdFunc:  func(*terraform.State) (string, error) { return idOf(last, "codigate_agent.a"), nil },
			},
			{
				Config: cfg("r1"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("codigate_agent.a", plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue("codigate_agent.a", tfjsonpath.New("token"), knownvalue.Null()),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_agent.a", "rotate_trigger", "r1"),
					resource.TestCheckNoResourceAttr("codigate_agent.a", "token"),
					noRotation,
				),
			},
			{
				Config: cfg("r2"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_agent.a", "token", matches(`^cga_`)),
					func(*terraform.State) error {
						if n := rotations(api); n != 1 {
							return fmt.Errorf("rotated %d times, want 1", n)
						}
						return nil
					},
				),
			},
		},
	})
}

const idpAndToken = `
resource "codigate_identity_provider" "okta" {
  name          = "Okta"
  issuer        = "https://acme.okta.com/"
  client_id     = "0oa123"
  client_secret = "s3cret"
}

resource "codigate_service_token" "ci" {
  name = "CI"
}

resource "codigate_agent" "a" { name = "home-lab" }
`

// An app configured off is switched off before it becomes public, on update and on create (round 6 #70).
func TestPublicAppConfiguredOffIsNeverLive(t *testing.T) {
	api, p := fake(t)
	api.Preverified = []string{"acme.codigate.app"}
	var last *terraform.State
	x := func(body string) string {
		return `
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
  ` + body + `
}`
	}
	y := `
resource "codigate_app" "y" {
  name     = "Y"
  hostname = "y.acme.codigate.app"
  agent_id = codigate_agent.a.id
  enabled  = false
  access   = "public"
}`
	neverPublic := func(addrs ...string) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			for _, addr := range addrs {
				if id := idOf(s, addr); id == "" || api.WasPublicAndLive(id) {
					return fmt.Errorf("%s (%s) was public and live during the apply", addr, id)
				}
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: p + idpAndToken + x(`identity_provider_id = codigate_identity_provider.okta.id
  policy = { everyone = true }`), Check: stateCapture(&last)},
			{Config: p + idpAndToken + x(`enabled = false
  access  = "public"`) + y, Check: neverPublic("codigate_app.x", "codigate_app.y")},
		},
	})
}

func TestAppResource(t *testing.T) {
	api, p := fake(t)
	// Bypass paths and public access need a verified domain covering the hostname.
	api.Preverified = []string{"acme.codigate.app"}
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				// A new app without access settings is protected but not live yet.
				Config: p + idpAndToken + `
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_app.wiki", "id", matches(`^app_`)),
					resource.TestCheckResourceAttr("codigate_app.wiki", "hostname", "wiki.acme.codigate.app"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "access", "protected"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "enabled", "true"),
					resource.TestCheckNoResourceAttr("codigate_app.wiki", "identity_provider_id"),
				),
			},
			{
				Config: p + idpAndToken + `
resource "codigate_app" "wiki" {
  name                 = "Wiki"
  hostname             = "wiki.acme.codigate.app"
  agent_id             = codigate_agent.a.id
  identity_provider_id = codigate_identity_provider.okta.id
  policy = {
    email_domains = ["acme.com"]
    groups        = ["engineering"]
  }
  service_token_ids = [codigate_service_token.ci.id]
  bypass_paths      = ["/health"]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrPair("codigate_app.wiki", "identity_provider_id", "codigate_identity_provider.okta", "id"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "policy.everyone", "false"),
					resource.TestCheckTypeSetElemAttr("codigate_app.wiki", "policy.email_domains.*", "acme.com"),
					resource.TestCheckTypeSetElemAttr("codigate_app.wiki", "policy.groups.*", "engineering"),
					resource.TestCheckTypeSetElemAttrPair("codigate_app.wiki", "service_token_ids.*", "codigate_service_token.ci", "id"),
					resource.TestCheckTypeSetElemAttr("codigate_app.wiki", "bypass_paths.*", "/health"),
					stateCapture(&last),
				),
			},
			{
				// The data source finds the app by hostname and agrees with the resource.
				Config: p + idpAndToken + `
resource "codigate_app" "wiki" {
  name                 = "Wiki"
  hostname             = "wiki.acme.codigate.app"
  agent_id             = codigate_agent.a.id
  enabled              = false
  identity_provider_id = codigate_identity_provider.okta.id
  policy = {
    email_domains = ["acme.com"]
    groups        = ["engineering"]
  }
  service_token_ids = [codigate_service_token.ci.id]
  bypass_paths      = ["/health"]
}

data "codigate_app" "wiki" {
  hostname   = codigate_app.wiki.hostname
  depends_on = [codigate_app.wiki]
}

data "codigate_agent" "byname" {
  name       = codigate_agent.a.name
  depends_on = [codigate_agent.a]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app.wiki", "enabled", "false"),
					resource.TestCheckResourceAttrPair("data.codigate_app.wiki", "id", "codigate_app.wiki", "id"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "enabled", "false"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "live", "false"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "not_live_reason", "switched off"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "agent_connected", "false"),
					resource.TestCheckResourceAttrSet("data.codigate_app.wiki", "created_at"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "access", "protected"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "url", "https://wiki.acme.codigate.app"),
					resource.TestCheckResourceAttrPair("data.codigate_agent.byname", "id", "codigate_agent.a", "id"),
					resource.TestCheckResourceAttr("data.codigate_agent.byname", "connected", "false"),
					resource.TestCheckResourceAttr("data.codigate_agent.byname", "alerts_muted", "false"),
				),
			},
			{
				ResourceName:      "codigate_app.wiki",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "codigate_app.wiki",
				ImportState:       true,
				ImportStateId:     "wiki.acme.codigate.app",
				ImportStateVerify: true,
			},
			{
				// Public access drops the sign-in settings.
				Config: p + idpAndToken + `
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
  access   = "public"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app.wiki", "access", "public"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "enabled", "true"),
					resource.TestCheckNoResourceAttr("codigate_app.wiki", "identity_provider_id"),
					resource.TestCheckNoResourceAttr("codigate_app.wiki", "policy"),
				),
			},
			{
				PreConfig: removeOutside(api, "codigate_app.wiki", &last),
				Config: p + idpAndToken + `
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
  access   = "public"
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestAppWithoutLoginNeedsVerifiedDomain(t *testing.T) {
	_, p := fake(t)
	app := func(extra string) string {
		return p + `
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
` + extra + `
}`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: app(`access = "public"`), ExpectError: matches(`verified domain that covers x\.acme\.codigate\.app`)},
			{
				Config: p + `
resource "codigate_domain" "d" {
  name   = "acme.verified.test"
  verify = true
}
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.verified.test"
  agent_id = codigate_agent.a.id
  access   = "public"
  depends_on = [codigate_domain.d]
}`,
				Check: resource.TestCheckResourceAttr("codigate_app.x", "access", "public"),
			},
		},
	})
}

func TestAppRejectsPolicyWithoutProvider(t *testing.T) {
	_, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: p + `
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
  access   = "public"
  policy   = { everyone = true }
}`,
			ExpectError: matches(`(?i)public`),
		}},
	})
}

func TestAppSeveralIdentityProviders(t *testing.T) {
	_, p := fake(t)
	idps := p + idpAndToken + `
resource "codigate_identity_provider" "members" {
  name = "Workspace members"
  type = "members"
}
`
	app := func(access string) string {
		return idps + `
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
` + access + `
}`
	}
	multi := app(`
  identity_provider_ids = [codigate_identity_provider.okta.id, codigate_identity_provider.members.id]
  policy = {
    groups     = ["engineering"]
    emails     = ["ann@acme.com"]
    idp_groups = { (codigate_identity_provider.members.id) = ["admin", "owner"] }
  }`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: multi + `
data "codigate_app" "wiki" {
  id         = codigate_app.wiki.id
  depends_on = [codigate_app.wiki]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_identity_provider.members", "type", "members"),
					resource.TestCheckNoResourceAttr("codigate_identity_provider.members", "issuer"),
					resource.TestCheckResourceAttrPair("codigate_app.wiki", "identity_provider_id", "codigate_identity_provider.okta", "id"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "identity_provider_ids.#", "2"),
					resource.TestCheckResourceAttrPair("codigate_app.wiki", "identity_provider_ids.0", "codigate_identity_provider.okta", "id"),
					resource.TestCheckResourceAttrPair("codigate_app.wiki", "identity_provider_ids.1", "codigate_identity_provider.members", "id"),
					resource.TestCheckResourceAttr("codigate_app.wiki", "policy.idp_groups.%", "1"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "identity_provider_ids.#", "2"),
					resource.TestCheckResourceAttrPair("data.codigate_app.wiki", "identity_provider_ids.1", "codigate_identity_provider.members", "id"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "idp_groups.%", "1"),
				),
			},
			{ResourceName: "codigate_app.wiki", ImportState: true, ImportStateVerify: true},
			{
				// Back to one provider through identity_provider_id: identity_provider_ids follows it.
				Config: app(`
  identity_provider_id = codigate_identity_provider.members.id
  policy               = { groups = ["admin"] }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app.wiki", "identity_provider_ids.#", "1"),
					resource.TestCheckResourceAttrPair("codigate_app.wiki", "identity_provider_ids.0", "codigate_identity_provider.members", "id"),
					resource.TestCheckNoResourceAttr("codigate_app.wiki", "policy.idp_groups"),
				),
			},
			{
				Config: app(`
  identity_provider_id  = codigate_identity_provider.members.id
  identity_provider_ids = [codigate_identity_provider.members.id]
  policy                = { everyone = true }`),
				ExpectError: matches(`Set identity_provider_id or identity_provider_ids`),
			},
			{
				Config: app(`
  identity_provider_ids = ["idp_a", "idp_a"]
  policy                = { everyone = true }`),
				ExpectError: matches(`listed more than once`),
			},
			{
				Config: app(`
  identity_provider_ids = ["idp_a", "idp_b"]
  policy                = { idp_groups = { idp_a = ["x"] } }`),
				ExpectError: matches(`not one of identity_provider_ids after the first`),
			},
			{
				Config: idps + `
resource "codigate_identity_provider" "members2" {
  name = "Members again"
  type = "members"
}`,
				ExpectError: matches(`already has a workspace members provider`),
			},
		},
	})
}

func TestAppIdpRules(t *testing.T) {
	_, p := fake(t)
	app := func(access string) string {
		return p + idpAndToken + `
resource "codigate_identity_provider" "members" {
  name = "Workspace members"
  type = "members"
}

resource "codigate_app" "wiki" {
  name                  = "Wiki"
  hostname              = "wiki.acme.codigate.app"
  agent_id              = codigate_agent.a.id
  identity_provider_ids = [codigate_identity_provider.okta.id, codigate_identity_provider.members.id]
` + access + `
}

data "codigate_app" "wiki" {
  id         = codigate_app.wiki.id
  depends_on = [codigate_app.wiki]
}`
	}
	res, rules := "codigate_app.wiki", "policy.idp_rules"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: app(`
  policy = {
    idp_rules = {
      (codigate_identity_provider.okta.id)    = { everyone = true }
      (codigate_identity_provider.members.id) = { groups = ["owner", "admin"], subjects = ["user:12"] }
    }
  }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, rules+".%", "2"),
					resource.TestCheckResourceAttr(res, "policy.everyone", "false"),
					resource.TestCheckNoResourceAttr(res, "policy.emails"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "idp_rules.%", "2"),
				),
			},
			{ResourceName: res, ImportState: true, ImportStateVerify: true},
			{
				// Change one rule; the plan after apply must be empty (no drift from false/empty values).
				Config: app(`
  policy = {
    idp_rules = {
      (codigate_identity_provider.okta.id)    = { emails = ["ann@acme.com"], email_domains = ["acme.com"] }
      (codigate_identity_provider.members.id) = { everyone = true }
    }
  }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, rules+".%", "2"),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "idp_rules.%", "2"),
				),
			},
			{
				// Back to the shared policy.
				Config: app(`
  policy = { everyone = true }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(res, rules),
					resource.TestCheckResourceAttr("data.codigate_app.wiki", "idp_rules.%", "0"),
				),
			},
			{
				Config: app(`
  policy = {
    emails    = ["ann@acme.com"]
    idp_rules = { (codigate_identity_provider.okta.id) = { everyone = true } }
  }`),
				ExpectError: matches(`Conflicts with idp_rules`),
			},
			{
				Config: app(`
  policy = { idp_rules = { idp_other = { everyone = true } } }`),
				ExpectError: matches(`not one of the app's identity providers`),
			},
			{
				Config: app(`
  policy = { idp_rules = { (codigate_identity_provider.okta.id) = { everyone = false } } }`),
				ExpectError: matches(`lets nobody in`),
			},
		},
	})
}

func TestEdgeRulesResource(t *testing.T) {
	api, p := fake(t)
	base := p + `
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
}
`
	full := base + `
resource "codigate_app_edge_rules" "x" {
  app_id          = codigate_app.x.id
  allow_ips       = ["10.0.0.0/8"]
  deny_ips        = ["203.0.113.7"]
  allow_countries = ["NL", "BE"]
  path_rules = [
    { path = "/admin", action = "login" },
    { path = "/.git", action = "block" },
  ]
  rate_limit_per_minute = 600
  ban = {
    after_rate_limits = 3
    window_seconds    = 600
    duration_seconds  = 3600
  }
  challenge = {
    mode            = "auto"
    auto_per_minute = 120
    skip_paths      = ["/api/", "/webhooks/stripe"]
  }
  waf = {
    mode       = "block"
    exclusions = [942100]
    path_exclusions = [
      { path = "/api/search", rules = [942100, 941100] },
      { path = "/cms/", rules = [932100] },
    ]
  }
}`
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: full,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrPair("codigate_app_edge_rules.x", "id", "codigate_app.x", "id"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "allow_countries.*", "NL"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "path_rules.#", "2"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "path_rules.1.path", "/.git"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "rate_limit_per_minute", "600"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "ban.after_failed_logins", "0"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "ban.after_waf_blocks", "3"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "ban.after_not_found", "0"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "challenge.difficulty", "medium"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "challenge.cookie_minutes", "30"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.mode", "block"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "waf.exclusions.*", "942100"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "challenge.skip_paths.#", "2"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "challenge.skip_paths.*", "/webhooks/stripe"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions.#", "2"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions.0.path", "/api/search"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "waf.path_exclusions.0.rules.*", "941100"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions.1.rules.#", "1"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "advanced_allowed", "true"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "managed_rules", "true"),
					stateCapture(&last),
				),
			},
			{
				ResourceName:      "codigate_app_edge_rules.x",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "codigate_app_edge_rules.x",
				ImportState:       true,
				ImportStateId:     "x.acme.codigate.app",
				ImportStateVerify: true,
			},
			{
				// Rules cleared in the dashboard show up as a diff.
				PreConfig:          func() { api.ClearEdgeRules(idOf(last, "codigate_app.x")) },
				Config:             full,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: full,
			},
			{
				// Trimming the config down to one rule clears the rest.
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id   = codigate_app.x.id
  deny_ips = ["203.0.113.7"]
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "allow_ips"),
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "path_rules"),
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "rate_limit_per_minute"),
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "waf"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "deny_ips.#", "1"),
				),
			},
			{
				// Ban triggers (P3-28): each set on its own, 0 turns the firewall trigger off.
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id = codigate_app.x.id
  ban = {
    after_rate_limits = 5
    after_waf_blocks  = 0
    after_not_found   = 40
    window_seconds    = 600
    duration_seconds  = 900
  }
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "ban.after_waf_blocks", "0"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "ban.after_not_found", "40"),
					func(*terraform.State) error {
						for _, r := range api.EdgeRulesFor() {
							if b := r.Ban; b == nil || b.AfterWAFBlocks == nil || *b.AfterWAFBlocks != 0 || b.AfterNotFound != 40 {
								return fmt.Errorf("ban at the API: %+v", b)
							}
						}
						return nil
					},
				),
			},
			{
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id = codigate_app.x.id
  ban    = { window_seconds = 60, duration_seconds = 60 }
}`,
				ExpectError: matches(`Ban never triggers`),
			},
			{
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id = codigate_app.x.id
  ban    = { after_not_found = 1001, window_seconds = 60, duration_seconds = 60 }
}`,
				ExpectError: matches(`after_not_found must be 0-1000`),
			},
			{
				// Managed rules (P3-24): opt out, and exclude a managed rule app-wide and under a path.
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id        = codigate_app.x.id
  deny_ips      = ["203.0.113.7"]
  managed_rules = false
  waf = {
    mode       = "detect"
    exclusions = [1000001]
    path_exclusions = [{ path = "/wp-admin/", rules = [1000002, 942100] }]
  }
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "managed_rules", "false"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "waf.exclusions.*", "1000001"),
					resource.TestCheckTypeSetElemAttr("codigate_app_edge_rules.x", "waf.path_exclusions.0.rules.*", "1000002"),
					func(*terraform.State) error {
						for _, r := range api.EdgeRulesFor() {
							if r.ManagedRules != "off" {
								return fmt.Errorf("managed_rules = %q at the API, want off", r.ManagedRules)
							}
						}
						return nil
					},
				),
			},
			{
				// Leaving it out turns managed rules back on.
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id   = codigate_app.x.id
  deny_ips = ["203.0.113.7"]
}`,
				Check: resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "managed_rules", "true"),
			},
			{
				// The app is deleted outside Terraform: both drop out of state.
				PreConfig: removeOutside(api, "codigate_app.x", &last),
				Config: base + `
resource "codigate_app_edge_rules" "x" {
  app_id   = codigate_app.x.id
  deny_ips = ["203.0.113.7"]
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// The path-scoped parts (P2-32) give no drift whether they are left out, set to [] or filled in,
// and the API's limits are checked at plan time.
func TestEdgeRulesPathScopes(t *testing.T) {
	_, p := fake(t)
	base := p + `
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name     = "X"
  hostname = "x.acme.codigate.app"
  agent_id = codigate_agent.a.id
}
`
	rules := func(challenge, waf string) string {
		return base + `
resource "codigate_app_edge_rules" "x" {
  app_id    = codigate_app.x.id
  challenge = {
    mode = "on"
` + challenge + `
  }
  waf = {
    mode = "detect"
` + waf + `
  }
}`
	}
	empty := resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:           rules("", ""),
				ConfigPlanChecks: empty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "challenge.skip_paths"),
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions"),
				),
			},
			{
				Config:           rules("skip_paths = []", "path_exclusions = []"),
				ConfigPlanChecks: empty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "challenge.skip_paths.#", "0"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions.#", "0"),
				),
			},
			{
				Config:           rules(`skip_paths = ["/api/"]`, `path_exclusions = [{ path = "/upload", rules = [920420] }]`),
				ConfigPlanChecks: empty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "challenge.skip_paths.#", "1"),
					resource.TestCheckResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions.0.path", "/upload"),
				),
			},
			{
				ResourceName:      "codigate_app_edge_rules.x",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// Leaving them out again clears them.
				Config:           rules("", ""),
				ConfigPlanChecks: empty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "challenge.skip_paths"),
					resource.TestCheckNoResourceAttr("codigate_app_edge_rules.x", "waf.path_exclusions"),
				),
			},
			{Config: rules(`skip_paths = ["/API/"]`, ""), ExpectError: matches(`stores paths lowercase`)},
			{Config: rules(`skip_paths = ["/"]`, ""), ExpectError: matches(`covers the whole app`)},
			{Config: rules(`skip_paths = ["/a/../b"]`, ""), ExpectError: matches(`not a valid path`)},
			{Config: rules("", `path_exclusions = [{ path = "/api", rules = [200002] }]`), ExpectError: matches(`CRS attack rule`)},
			{Config: rules("", `path_exclusions = [{ path = "/api", rules = [] }]`), ExpectError: matches(`Must have 1 to 20 items`)},
			{
				Config:      rules("", `path_exclusions = [{ path = "/api", rules = [942100] }, { path = "/api", rules = [941100] }]`),
				ExpectError: matches(`Duplicate path`),
			},
			{Config: rules("", `exclusions = [0]`), ExpectError: matches(`Invalid rule id`)},
			{
				// Destroy runs with the last config, so end on a valid one.
				Config:           rules(`skip_paths = ["/api/"]`, ""),
				ConfigPlanChecks: empty,
			},
		},
	})
}

func TestIdentityProviderResource(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: p + `
resource "codigate_identity_provider" "okta" {
  name          = "Okta"
  issuer        = "https://acme.okta.com"
  client_id     = "0oa123"
  client_secret = "s3cret"
  scopes        = ["groups"]
}
resource "codigate_identity_provider" "mail" {
  name = "Email code"
  type = "email"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_identity_provider.okta", "id", matches(`^idp_`)),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "type", "oidc"),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "has_client_secret", "true"),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "groups_claim", "groups"),
					resource.TestMatchResourceAttr("codigate_identity_provider.okta", "redirect_uri", matches(`/oidc/callback$`)),
					resource.TestCheckResourceAttr("codigate_identity_provider.mail", "type", "email"),
					stateCapture(&last),
				),
			},
			{
				Config: p + `
resource "codigate_identity_provider" "okta" {
  name         = "Okta SSO"
  issuer       = "https://acme.okta.com"
  client_id    = "0oa456"
  scopes       = ["groups"]
  groups_claim = "roles"
}
resource "codigate_identity_provider" "mail" {
  name = "Email code"
  type = "email"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "name", "Okta SSO"),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "client_id", "0oa456"),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "groups_claim", "roles"),
					resource.TestCheckResourceAttr("codigate_identity_provider.okta", "has_client_secret", "false"),
					func(s *terraform.State) error {
						if idOf(s, "codigate_identity_provider.okta") != idOf(last, "codigate_identity_provider.okta") {
							return fmt.Errorf("update replaced the identity provider")
						}
						return nil
					},
				),
			},
			{
				ResourceName:            "codigate_identity_provider.okta",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"client_secret"},
			},
			{
				PreConfig: removeOutside(api, "codigate_identity_provider.mail", &last),
				Config: p + `
resource "codigate_identity_provider" "mail" {
  name = "Email code"
  type = "email"
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestIdentityProviderDataSource(t *testing.T) {
	_, p := fake(t)
	resources := `
resource "codigate_identity_provider" "okta" {
  name          = "Okta"
  issuer        = "https://acme.okta.com"
  client_id     = "0oa123"
  client_secret = "s3cret"
  scopes        = ["groups"]
}
resource "codigate_identity_provider" "mail" {
  name = "Email code"
  type = "email"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: p + resources},
			{
				Config: p + resources + `
data "codigate_identity_provider" "byname" {
  name = "Okta"
}
data "codigate_identity_provider" "byid" {
  id = codigate_identity_provider.mail.id
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrPair("data.codigate_identity_provider.byname", "id", "codigate_identity_provider.okta", "id"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "type", "oidc"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "issuer", "https://acme.okta.com"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "client_id", "0oa123"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "scopes.#", "1"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "scopes.0", "groups"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "groups_claim", "groups"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byname", "has_client_secret", "true"),
					resource.TestMatchResourceAttr("data.codigate_identity_provider.byname", "redirect_uri", matches(`/oidc/callback$`)),
					resource.TestCheckNoResourceAttr("data.codigate_identity_provider.byname", "client_secret"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byid", "name", "Email code"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byid", "type", "email"),
					resource.TestCheckNoResourceAttr("data.codigate_identity_provider.byid", "issuer"),
					resource.TestCheckNoResourceAttr("data.codigate_identity_provider.byid", "redirect_uri"),
					resource.TestCheckResourceAttr("data.codigate_identity_provider.byid", "has_client_secret", "false"),
				),
			},
			{
				Config: p + resources + `
resource "codigate_identity_provider" "okta2" {
  name      = "Okta"
  issuer    = "https://other.okta.com"
  client_id = "0oa999"
}
data "codigate_identity_provider" "byname" {
  name       = "Okta"
  depends_on = [codigate_identity_provider.okta2]
}`,
				ExpectError: matches(`Ambiguous identity provider name`),
			},
		},
	})
}

func TestDomainResource(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: p + `
resource "codigate_domain" "pending" { name = "example.com" }
resource "codigate_domain" "ok" {
  name   = "acme.verified.test"
  verify = true
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_domain.pending", "id", matches(`^dom_`)),
					resource.TestCheckResourceAttr("codigate_domain.pending", "name", "example.com"),
					resource.TestCheckResourceAttr("codigate_domain.pending", "verified", "false"),
					resource.TestCheckResourceAttr("codigate_domain.pending", "challenge_type", "TXT"),
					resource.TestCheckResourceAttr("codigate_domain.pending", "challenge_name", "_codigate-challenge.example.com"),
					resource.TestMatchResourceAttr("codigate_domain.pending", "challenge_value", matches(`^codigate-verify=`)),
					resource.TestCheckResourceAttr("codigate_domain.ok", "verified", "true"),
					resource.TestCheckResourceAttrSet("codigate_domain.ok", "verified_at"),
					stateCapture(&last),
				),
			},
			{
				ResourceName:            "codigate_domain.pending",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"verify"},
			},
			{
				ResourceName:            "codigate_domain.ok",
				ImportState:             true,
				ImportStateId:           "acme.verified.test",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"verify"},
			},
			{
				PreConfig: removeOutside(api, "codigate_domain.pending", &last),
				Config: p + `
resource "codigate_domain" "pending" { name = "example.com" }
resource "codigate_domain" "ok" {
  name   = "acme.verified.test"
  verify = true
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestDomainVerifyWarnsUntilTheRecordExists(t *testing.T) {
	_, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			// The record is not there yet: apply succeeds with a warning, verified stays false.
			Config: p + `
resource "codigate_domain" "d" {
  name   = "example.org"
  verify = true
}`,
			Check:              resource.TestCheckResourceAttr("codigate_domain.d", "verified", "false"),
			ExpectNonEmptyPlan: true,
		}},
	})
}

func TestServiceTokenResource(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	cfg := p + `
resource "codigate_service_token" "ci" {
  name            = "CI"
  expires_in_days = 90
}
resource "codigate_service_token" "mtls" {
  name = "Scanner"
  type = "certificate"
}`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_service_token.ci", "id", matches(`^svc_`)),
					resource.TestMatchResourceAttr("codigate_service_token.ci", "secret", matches(`^cgs_`)),
					resource.TestCheckResourceAttrSet("codigate_service_token.ci", "expires_at"),
					resource.TestCheckResourceAttr("codigate_service_token.mtls", "type", "certificate"),
					resource.TestMatchResourceAttr("codigate_service_token.mtls", "generated_certificate", matches(`BEGIN CERTIFICATE`)),
					resource.TestMatchResourceAttr("codigate_service_token.mtls", "private_key", matches(`BEGIN PRIVATE KEY`)),
					resource.TestCheckResourceAttrSet("codigate_service_token.mtls", "pkcs12"),
					resource.TestCheckResourceAttrSet("codigate_service_token.mtls", "cert_sha256"),
					stateCapture(&last),
				),
			},
			{
				ResourceName:            "codigate_service_token.ci",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"secret", "expires_in_days"},
			},
			{
				PreConfig:          removeOutside(api, "codigate_service_token.ci", &last),
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestLogDestinationResource(t *testing.T) {
	api, p := fake(t)
	var last *terraform.State
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: p + `
resource "codigate_log_destination" "siem" {
  type        = "https"
  name        = "SIEM"
  streams     = ["access", "audit"]
  url         = "https://siem.example.com/ingest"
  auth_header = "Authorization: Bearer abc"
}
resource "codigate_log_destination" "syslog" {
  type    = "syslog"
  name    = "Syslog"
  streams = ["audit"]
  host    = "logs.example.com"
}
resource "codigate_log_destination" "s3" {
  type       = "s3"
  name       = "Archive"
  streams    = ["access"]
  endpoint   = "https://s3.eu-central-1.amazonaws.com"
  region     = "eu-central-1"
  bucket     = "acme-logs"
  access_key = "AKIA123"
  secret_key = "shh"
  enabled    = false
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_log_destination.siem", "id", matches(`^ldst_`)),
					resource.TestMatchResourceAttr("codigate_log_destination.siem", "signing_secret", matches(`^whsec_`)),
					resource.TestCheckResourceAttr("codigate_log_destination.siem", "auth_header", "Authorization: Bearer abc"),
					resource.TestCheckResourceAttr("codigate_log_destination.syslog", "port", "6514"),
					resource.TestCheckResourceAttr("codigate_log_destination.s3", "enabled", "false"),
					resource.TestCheckResourceAttr("codigate_log_destination.s3", "secret_key", "shh"),
					stateCapture(&last),
				),
			},
			{
				// Updates keep the signing secret, can drop the auth header and set a CA.
				Config: p + `
resource "codigate_log_destination" "siem" {
  type    = "https"
  name    = "SIEM"
  streams = ["audit"]
  url     = "https://siem.example.com/v2"
  ca_pem  = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
}
resource "codigate_log_destination" "syslog" {
  type     = "syslog"
  name     = "Syslog"
  streams  = ["audit"]
  host     = "logs.example.com"
  port     = 514
  app_name = "codigate"
}
resource "codigate_log_destination" "s3" {
  type       = "s3"
  name       = "Archive"
  streams    = ["access"]
  endpoint   = "https://s3.eu-central-1.amazonaws.com"
  region     = "eu-central-1"
  bucket     = "acme-logs"
  prefix     = "codigate/"
  access_key = "AKIA123"
  secret_key = "shh"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_log_destination.siem", "url", "https://siem.example.com/v2"),
					resource.TestCheckNoResourceAttr("codigate_log_destination.siem", "auth_header"),
					resource.TestCheckResourceAttrSet("codigate_log_destination.siem", "ca_sha256"),
					func(s *terraform.State) error {
						before := last.RootModule().Resources["codigate_log_destination.siem"].Primary.Attributes["signing_secret"]
						after := s.RootModule().Resources["codigate_log_destination.siem"].Primary.Attributes["signing_secret"]
						if before != after {
							return fmt.Errorf("signing secret changed on update")
						}
						return nil
					},
					resource.TestCheckResourceAttr("codigate_log_destination.syslog", "port", "514"),
					resource.TestCheckResourceAttr("codigate_log_destination.syslog", "app_name", "codigate"),
					resource.TestCheckResourceAttr("codigate_log_destination.s3", "prefix", "codigate/"),
					resource.TestCheckResourceAttr("codigate_log_destination.s3", "enabled", "true"),
				),
			},
			{
				ResourceName:            "codigate_log_destination.syslog",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{},
			},
			{
				ResourceName:            "codigate_log_destination.siem",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"signing_secret", "ca_pem"},
			},
			{
				PreConfig: removeOutside(api, "codigate_log_destination.syslog", &last),
				Config: p + `
resource "codigate_log_destination" "syslog" {
  type     = "syslog"
  name     = "Syslog"
  streams  = ["audit"]
  host     = "logs.example.com"
  port     = 514
  app_name = "codigate"
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestBrandingResource(t *testing.T) {
	api, p := fake(t)
	// A 1x1 PNG.
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: p + fmt.Sprintf(`
resource "codigate_workspace_branding" "this" {
  accent = "#0f766e"
  logo   = %q
}`, png),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_workspace_branding.this", "id", "workspace"),
					resource.TestCheckResourceAttr("codigate_workspace_branding.this", "accent", "#0f766e"),
					resource.TestMatchResourceAttr("codigate_workspace_branding.this", "logo_data_url", matches(`^data:image/png;base64,`)),
				),
			},
			{
				ResourceName:      "codigate_workspace_branding.this",
				ImportState:       true,
				ImportStateId:     "workspace",
				ImportStateVerify: true,
			},
			{
				// Logo dropped from config: it is removed from the workspace.
				Config: p + `
resource "codigate_workspace_branding" "this" {
  accent = "#0f766e"
}`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("codigate_workspace_branding.this", "logo"),
					resource.TestCheckNoResourceAttr("codigate_workspace_branding.this", "logo_data_url"),
				),
			},
			{
				// Branding reset in the dashboard: Terraform puts it back.
				PreConfig: func() { api.Remove("branding") },
				Config: p + `
resource "codigate_workspace_branding" "this" {
  accent = "#0f766e"
}`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestAlertsResource(t *testing.T) {
	api, p := fake(t)
	const res = "codigate_workspace_alerts.this"
	cfg := func(body string) string {
		return p + "\nresource \"codigate_workspace_alerts\" \"this\" {\n" + body + "\n}"
	}
	var secret string
	keep := func(v string) error { secret = v; return nil }
	same := func(v string) error {
		if v != secret {
			return fmt.Errorf("signing_secret changed from %q to %q", secret, v)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if a := api.Alerts(); a.WebhookURL != nil || a.NtfyURL != nil || a.HasSecret || !a.TrafficErrors || !a.TrafficSilent {
				return fmt.Errorf("alert channels not off (or traffic kinds not back on) after destroy: %+v", a)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// Nothing set: the resource exists with both channels off.
				Config: cfg(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "workspace"),
					resource.TestCheckResourceAttr(res, "allowed", "true"),
					resource.TestCheckResourceAttr(res, "has_secret", "false"),
					resource.TestCheckNoResourceAttr(res, "webhook_url"),
					resource.TestCheckNoResourceAttr(res, "signing_secret"),
					resource.TestCheckResourceAttr(res, "traffic_errors", "true"),
					resource.TestCheckResourceAttr(res, "traffic_silent", "true"),
				),
			},
			{
				// The traffic alert kinds (P3-22e) can be turned off one by one.
				Config: cfg(`  traffic_silent = false`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "traffic_errors", "true"),
					resource.TestCheckResourceAttr(res, "traffic_silent", "false"),
					func(*terraform.State) error {
						if a := api.Alerts(); !a.TrafficErrors || a.TrafficSilent {
							return fmt.Errorf("traffic kinds not stored: %+v", a)
						}
						return nil
					},
				),
			},
			{
				// Left out again: back to the default (on).
				Config: cfg(`  webhook_url = "https://hooks.example.com/codigate"
  ntfy_url    = "https://ntfy.sh/acme-alerts"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue(res, tfjsonpath.New("signing_secret")),
					plancheck.ExpectKnownValue(res, tfjsonpath.New("has_secret"), knownvalue.Bool(true)),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "webhook_url", "https://hooks.example.com/codigate"),
					resource.TestCheckResourceAttr(res, "ntfy_url", "https://ntfy.sh/acme-alerts"),
					resource.TestCheckResourceAttr(res, "has_secret", "true"),
					resource.TestMatchResourceAttr(res, "signing_secret", matches(`^whsec_`)),
					resource.TestCheckResourceAttrWith(res, "signing_secret", keep),
				),
			},
			{
				// The API never returns the secret again.
				ResourceName:            res,
				ImportState:             true,
				ImportStateId:           "workspace",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"signing_secret"},
			},
			{
				ResourceName:  res,
				ImportState:   true,
				ImportStateId: "nope",
				ExpectError:   matches(`Unexpected import id`),
			},
			{
				// A new webhook URL keeps the secret; dropping ntfy turns it off.
				Config: cfg(`  webhook_url = "https://hooks.example.com/other"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectKnownValue(res, tfjsonpath.New("has_secret"), knownvalue.Bool(true)),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "webhook_url", "https://hooks.example.com/other"),
					resource.TestCheckNoResourceAttr(res, "ntfy_url"),
					resource.TestCheckResourceAttrWith(res, "signing_secret", same),
				),
			},
			{
				// Channels turned off in the dashboard: Terraform puts them back.
				PreConfig:          func() { api.Remove("alerts") },
				Config:             cfg(`  webhook_url = "https://hooks.example.com/other"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Re-adding the webhook makes a new secret.
				Config: cfg(`  webhook_url = "https://hooks.example.com/other"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "has_secret", "true"),
					resource.TestCheckResourceAttrWith(res, "signing_secret", func(v string) error {
						if v == "" || v == secret {
							return fmt.Errorf("expected a new signing secret, got %q", v)
						}
						return nil
					}),
				),
			},
			{
				// No webhook: no secret.
				Config: cfg(`  ntfy_url = "https://ntfy.sh/acme-alerts"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(res, "webhook_url"),
					resource.TestCheckResourceAttr(res, "has_secret", "false"),
					resource.TestCheckNoResourceAttr(res, "signing_secret"),
				),
			},
			{Config: cfg(`  webhook_url = "http://hooks.example.com"`), ExpectError: matches(`https:// URL`)},
			{Config: cfg(`  ntfy_url = ""`), ExpectError: matches(`leave the attribute out`)},
			{Config: cfg(`  ntfy_url = " https://ntfy.sh/x"`), ExpectError: matches(`spaces`)},
			{Config: cfg(fmt.Sprintf(`  webhook_url = "https://example.com/%s"`, strings.Repeat("a", 1990))), ExpectError: matches(`at most 2000`)},
			{
				// A plan without alert channels refuses new ones (Free plan).
				PreConfig:   func() { api.AlertsBlocked = true },
				Config:      cfg(`  ntfy_url = "https://ntfy.sh/other"`),
				ExpectError: matches(`Starter plan`),
			},
			{
				// Removing channels works on every plan; destroy runs with this config.
				Config: cfg(""),
				Check:  resource.TestCheckResourceAttr(res, "allowed", "false"),
			},
		},
	})
}

func TestDataSourcesNotFound(t *testing.T) {
	_, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      p + `data "codigate_app" "x" { hostname = "nope.example.com" }`,
				ExpectError: matches(`(?i)no app`),
			},
			{
				Config:      p + `data "codigate_agent" "x" { name = "nope" }`,
				ExpectError: matches(`(?i)no agent`),
			},
			{
				Config:      p + `data "codigate_identity_provider" "x" { name = "nope" }`,
				ExpectError: matches(`(?i)no identity provider`),
			},
			{
				Config:      p + `data "codigate_identity_provider" "x" { id = "idp_nope" }`,
				ExpectError: matches(`(?i)not found|404`),
			},
			{
				Config:      p + `data "codigate_identity_provider" "x" {}`,
				ExpectError: matches(`Set exactly one of id and name`),
			},
		},
	})
}

// Acceptance tests run against a real workspace: TF_ACC=1 CODIGATE_API_TOKEN=... (admin) and
// optionally CODIGATE_API_URL. They create and destroy one agent and one app under the
// workspace's app domain.
func TestAccAgentAndApp(t *testing.T) {
	if os.Getenv("CODIGATE_API_TOKEN") == "" {
		t.Skip("set CODIGATE_API_TOKEN (admin) and TF_ACC=1 to run acceptance tests")
	}
	suffix := strings.ToLower(fmt.Sprintf("%x", os.Getpid()))
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
data "codigate_workspace" "this" {}

resource "codigate_agent" "acc" { name = "tf-acc-%[1]s" }

resource "codigate_app" "acc" {
  name     = "tf-acc-%[1]s"
  hostname = "tf-acc-%[1]s.${data.codigate_workspace.this.app_domain}"
  agent_id = codigate_agent.acc.id
  enabled  = false
}`, suffix),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("codigate_agent.acc", "token", matches(`^cga_`)),
					resource.TestCheckResourceAttr("codigate_app.acc", "enabled", "false"),
				),
			},
			{
				ResourceName:            "codigate_agent.acc",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"token", "rotate_trigger"},
			},
			{
				ResourceName:      "codigate_app.acc",
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

func TestAppAlertsMuted(t *testing.T) {
	api, p := fake(t)
	app := func(muted string) string {
		return p + `
resource "codigate_agent" "a" { name = "laptop" }
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
` + muted + `
}`
	}
	muted := func(want bool) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			a, ok := api.AppByHostname("wiki.acme.codigate.app")
			if !ok || a.AlertsMuted != want {
				return fmt.Errorf("alerts_muted in the API: %+v, want %v", a, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: app(""),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "alerts_muted", "false"), muted(false)),
			},
			{
				Config: app("  alerts_muted = true"),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "alerts_muted", "true"), muted(true)),
			},
			{
				Config: app(""),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "alerts_muted", "false"), muted(false)),
			},
		},
	})
}

func TestAppHSTS(t *testing.T) {
	api, p := fake(t)
	app := func(extra string) string {
		return p + `
resource "codigate_agent" "a" { name = "laptop" }
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
` + extra + `
}
data "codigate_app" "wiki" { id = codigate_app.wiki.id }`
	}
	inAPI := func(want bool) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			a, ok := api.AppByHostname("wiki.acme.codigate.app")
			if !ok || a.HSTS != want {
				return fmt.Errorf("hsts in the API: %+v, want %v", a, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: app(""), Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "hsts", "false"), inAPI(false))},
			{Config: app("  hsts = true"), Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "hsts", "true"), inAPI(true))},
			{Config: app("  hsts = true"), Check: resource.TestCheckResourceAttr("data.codigate_app.wiki", "hsts", "true")},
			{Config: app(""), Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "hsts", "false"), inAPI(false))},
		},
	})
}

func TestAppCreatedWithHSTS(t *testing.T) {
	api, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: p + `
resource "codigate_agent" "a" { name = "laptop" }
resource "codigate_app" "wiki" {
  name     = "Wiki"
  hostname = "wiki.acme.codigate.app"
  agent_id = codigate_agent.a.id
  hsts     = true
}`,
			Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.wiki", "hsts", "true"),
				func(*terraform.State) error {
					if a, ok := api.AppByHostname("wiki.acme.codigate.app"); !ok || !a.HSTS {
						return fmt.Errorf("hsts not set in the API: %+v", a)
					}
					return nil
				}),
		}},
	})
}

func TestAppCreatedMuted(t *testing.T) {
	_, p := fake(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: p + `
resource "codigate_agent" "a" { name = "laptop" }
resource "codigate_app" "wiki" {
  name         = "Wiki"
  hostname     = "wiki.acme.codigate.app"
  agent_id     = codigate_agent.a.id
  alerts_muted = true
}`,
			Check: resource.TestCheckResourceAttr("codigate_app.wiki", "alerts_muted", "true"),
		}},
	})
}

func TestAppRedirectHostnames(t *testing.T) {
	api, p := fake(t)
	app := func(extra string) string {
		return p + `
resource "codigate_domain" "d" {
  name   = "acme.verified.test"
  verify = true
}
resource "codigate_agent" "a" { name = "a" }
resource "codigate_app" "x" {
  name       = "X"
  hostname   = "acme.verified.test"
  agent_id   = codigate_agent.a.id
  depends_on = [codigate_domain.d]
` + extra + `
}
data "codigate_app" "x" { id = codigate_app.x.id }`
	}
	inAPI := func(want ...string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			a, ok := api.AppByHostname("acme.verified.test")
			if !ok || strings.Join(a.RedirectHostnames, ",") != strings.Join(want, ",") {
				return fmt.Errorf("redirect_hostnames in the API: %+v, want %v", a, want)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: app(`redirect_hostnames = ["www.elsewhere.test"]`), ExpectError: matches(`Verify a domain that covers www\.elsewhere\.test`)},
			{Config: app(`redirect_hostnames = ["WWW.acme.verified.test"]`), ExpectError: matches(`lowercase`)},
			{
				Config: app(`redirect_hostnames = ["www.acme.verified.test", "old.acme.verified.test"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("codigate_app.x", "redirect_hostnames.#", "2"),
					resource.TestCheckTypeSetElemAttr("codigate_app.x", "redirect_hostnames.*", "www.acme.verified.test"),
					resource.TestCheckTypeSetElemAttr("data.codigate_app.x", "redirect_hostnames.*", "old.acme.verified.test"),
					inAPI("old.acme.verified.test", "www.acme.verified.test"),
				),
			},
			{
				Config: app(`redirect_hostnames = ["www.acme.verified.test"]`),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr("codigate_app.x", "redirect_hostnames.#", "1"), inAPI("www.acme.verified.test")),
			},
			{
				Config: app(""),
				Check:  resource.ComposeAggregateTestCheckFunc(resource.TestCheckNoResourceAttr("codigate_app.x", "redirect_hostnames"), inAPI()),
			},
		},
	})
}
