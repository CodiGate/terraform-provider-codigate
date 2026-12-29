# Both apps live under example.com, a verified codigate_domain. Bypass paths and
# public access need such a domain (and a paid plan); the workspace app domain
# does not count.
resource "codigate_app" "wiki" {
  name                 = "Wiki"
  hostname             = "wiki.example.com"
  agent_id             = codigate_agent.home.id
  identity_provider_id = codigate_identity_provider.okta.id
  policy = {
    email_domains = ["example.com"]
    groups        = ["engineering"]
  }
  service_token_ids = [codigate_service_token.ci.id]
  bypass_paths      = ["/health"]
}

# Staff sign in with Okta (group engineering), workspace members with the admin
# or owner role through Codigate; the sign-in page lists them in this order.
resource "codigate_app" "grafana" {
  name                  = "Grafana"
  hostname              = "grafana.example.com"
  agent_id              = codigate_agent.home.id
  identity_provider_ids = [codigate_identity_provider.okta.id, codigate_identity_provider.members.id]
  policy = {
    groups     = ["engineering"]
    idp_groups = { (codigate_identity_provider.members.id) = ["admin", "owner"] }
  }
}

resource "codigate_app" "status" {
  name     = "Status page"
  hostname = "status.example.com"
  agent_id = codigate_agent.home.id
  access   = "public"
}

# The main site answers on example.com; the edge sends www.example.com and an
# old domain to it with a 308 redirect (same path and query), without a second app.
resource "codigate_app" "site" {
  name               = "Website"
  hostname           = "example.com"
  agent_id           = codigate_agent.home.id
  access             = "public"
  redirect_hostnames = ["www.example.com", "old-example.com"]
}
