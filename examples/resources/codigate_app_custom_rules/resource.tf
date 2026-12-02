# Firewall rules run top to bottom, after the app's path rules (codigate_app_edge_rules).
# A rule matches when all conditions of at least one group match.
resource "codigate_app_custom_rules" "wiki" {
  app_id = codigate_app.wiki.id
  rules = [
    {
      name   = "WordPress probes"
      action = "block"
      groups = [
        { conditions = [{ field = "path", op = "starts_with", values = ["/wp-admin", "/wp-login.php", "/xmlrpc.php"] }] },
      ]
    },
    {
      # Scrapers and scanners run on cloud networks; real visitors rarely do.
      name   = "Challenge hosting networks"
      action = "challenge"
      groups = [{ conditions = [{ field = "asn", op = "in", values = ["16509", "14061", "24940", "16276"] }] }]
    },
    {
      name                  = "Rate limit logins"
      action                = "rate_limit"
      rate_limit_per_minute = 10
      groups = [{ conditions = [
        { field = "method", op = "equals", values = ["POST"] },
        { field = "path", op = "starts_with", values = ["/login"] },
      ] }]
    },
    {
      name   = "Admin only from the Netherlands"
      action = "block"
      groups = [{ conditions = [
        { field = "path", op = "starts_with", values = ["/admin"] },
        { field = "country", op = "in", values = ["NL"], negate = true },
      ] }]
    },
    {
      # Signed webhooks carry JSON the WAF may flag; skip one rule, not the whole WAF.
      name   = "Signed webhooks"
      action = "skip"
      skip   = { challenge = true, waf_rules = [942100] }
      groups = [{ conditions = [
        { field = "path", op = "starts_with", values = ["/webhooks/"] },
        { field = "header", name = "X-Hub-Signature-256", op = "exists" },
      ] }]
    },
  ]
}
