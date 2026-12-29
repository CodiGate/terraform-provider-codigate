# Every new app in the workspace starts with a login through the company's Entra ID and a blocking WAF.
# Changing these defaults never changes existing apps.
resource "codigate_workspace_app_defaults" "this" {
  identity_provider_ids = [codigate_identity_provider.entra.id]
  policy = {
    email_domains = ["example.com"]
  }

  edge_rules = {
    allow_countries       = ["NL", "BE", "DE"]
    rate_limit_per_minute = 600
    waf = {
      mode = "block"
    }
  }
}
