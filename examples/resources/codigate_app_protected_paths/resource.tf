# The login page of the app itself. Start with watch: it refuses nobody and counts what enforce would refuse.
resource "codigate_app_protected_paths" "shop" {
  app_id = codigate_app.shop.id
  entries = [
    {
      kind  = "login"
      paths = ["/login", "/api/login"]
      # Team and up. Above this limit a visitor first passes a short browser check.
      account = {
        field           = "email"
        per_hour        = 10
        failed_statuses = [401, 422]
      }
    },
    {
      kind     = "form"
      mode     = "enforce"
      paths    = ["/contact"]
      per_hour = 20
      check    = "always"
    },
  ]
}
