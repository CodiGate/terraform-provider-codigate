# Every customer workspace of the partner behind an MSP partner token (any role).
data "codigate_customer_workspaces" "all" {
  provider = codigate.partner
}

output "customers" {
  value = { for c in data.codigate_customer_workspaces.all.customers : c.name => c.id }
}
