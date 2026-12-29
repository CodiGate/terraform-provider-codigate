# An MSP partner token (cgm_..., admin role) creates customer workspaces.
provider "codigate" {
  alias = "partner"
  token = var.partner_token
}

resource "codigate_customer_workspace" "dentist" {
  provider = codigate.partner
  name     = "Tandartspraktijk Zuid"
  plan     = "partner_basic"

  # Optional, used only at creation: login, edge rules, alerts and a first agent from a template.
  template        = "tpl_01m9tgq6641x46amt6ep6de00x"
  entra_tenant_id = "tandartszuid.onmicrosoft.com"
  contact_email   = "it@tandartszuid.nl"
}

output "dentist_agent_token" {
  value     = codigate_customer_workspace.dentist.first_agent_token
  sensitive = true
}

# The same token manages resources inside a customer with one provider block per customer.
# Use a fixed ws_ id here: a provider cannot depend on a resource created in the same run.
provider "codigate" {
  alias     = "dentist"
  token     = var.partner_token
  workspace = "ws_01m9tgq6641x46amt6ep6de00x"
}

resource "codigate_agent" "dentist_nas" {
  provider = codigate.dentist
  name     = "nas"
}
