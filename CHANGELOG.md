# Changelog

Every release in [github.com/codigate/terraform-provider-codigate](https://github.com/codigate/terraform-provider-codigate/releases) is one commit with the section below as its message, and is published to the Terraform Registry as `codigate/codigate`.

## 0.5.0

- Data source `codigate_workspace`: `packages` is removed. Add-on packages no longer exist (price list v3: plans include apps, extra apps cost €3 a month each), and the control plane stopped sending it, so it was always null. Remove any reference to `packages` from your configuration.
- Data source `codigate_workspace`: `limits.max_apps` (most active apps the plan allows, extra apps included) and `limits.share_mbit` (bandwidth share of the workspace for all its apps together). `limits.apps` is now the number of apps the plan includes, and `limits.traffic_gb` is fair use that is never billed (Free is slowed, paid plans never).
- Descriptions: `codigate_app_edge_rules` no longer calls country lists, rate limit, ban, challenge and WAF paid-only (they work on every plan since price list v3); `codigate_log_destination` says Business plan and up.

## 0.4.0

- Data source `codigate_workspace`: `packages` (the add-on packages for extra apps, agents and own domains on Business and Team) and `limits` (agents, active apps, members, own domains and fair-use traffic in GB that the plan and its packages allow; null means unlimited). Both are null with a control plane from before add-on packages.
- `codigate_app_edge_rules`: `ban.after_waf_blocks` and `ban.after_not_found`, two more ban triggers that each count on their own: requests the firewall (WAF) blocked, and 404 answers (typical for scanners; visitors and service tokens that signed in never count). `after_not_found` defaults to 0 (off). `after_waf_blocks` left out takes the value of `after_rate_limits`, which is how firewall blocks counted before, so existing configurations keep their behaviour without changes. A ban needs at least one trigger above 0; all four are checked at plan time (0-1000).
- New resource `codigate_app_custom_rules` (`/apps/{id}/custom-rules`): an app's firewall rules, an ordered list of rules on method, path, query, query parameters, headers, cookies, country, IP and network (AS number) with the actions block, challenge, login, log, rate_limit and skip; conditions are groups (OR) of conditions (AND), with `negate` and `ignore_case`. Values are checked at plan time in the form the API stores them (uppercase methods and countries, AS numbers as digits, canonical IPs), so there is no drift. Rule ids are kept by name: moving or changing a rule keeps its id, renaming gives a new one. Updates send the last read version (`etag`), so changes made elsewhere between plan and apply fail the apply instead of being overwritten. Business, Team and Internal plans; `allowed`, `inactive` and `path_rules` are read-only. Import by app id or hostname; destroy removes all rules. Needs a control plane with custom rules.
- `codigate_app_edge_rules`: `managed_rules` (default `true`): the managed rules Codigate publishes for actively exploited vulnerabilities (rule ids 1000000-1099999). With the WAF on they follow its mode; a public app without the WAF still gets the emergency rules, which block. `false` opts the app out of both. Before this, an apply turned managed rules back on for an app that had opted out in the dashboard. `waf.exclusions` and `waf.path_exclusions` now also accept managed rule ids (1000000-1099999), so a single managed rule can be switched off. Needs a control plane with managed rules.
- `codigate_workspace_alerts`: `traffic_errors` and `traffic_silent` (both default `true`) switch the per-app traffic alerts on or off: an app's 5xx share jumping (at least 10% of at least 50 requests in an hour) and an app with steady traffic getting none for an hour, each with a recovery message, sent to the webhook and ntfy channels. Leaving them out means on; destroy turns them back on.
- `codigate_app`: `alerts_muted` (default `false`) mutes that app's traffic alerts; origin health alerts are not affected. Data source `codigate_app`: `alerts_muted`.
- `codigate_app`: `redirect_hostnames`, at most 10 extra hostnames (for example `www.example.com` or an old domain) that the edge answers with a permanent redirect (308) to `hostname`, keeping path and query. Each must be covered by a verified domain of the workspace and unused by any app; the edge issues the certificate and applies the app's IP, country, path, rate-limit and ban rules, without reaching the origin or asking for a sign-in. Leaving it out means none; removing it clears them. Data source `codigate_app`: `redirect_hostnames`. Needs edges that understand the new snapshot key.

## 0.3.0

- `codigate_app_edge_rules`: `challenge.skip_paths`, path prefixes where the browser challenge is not shown (for example `/api/` or `/webhooks/`), and `waf.path_exclusions`, CRS attack rules (910000-948999) switched off under one path prefix only (P2-32 in the API). Paths are lowercase, not `/`, without `..`, `%`, `?`, `#`, `;`, `*` or `\`; at most 50 skip paths, 50 path exclusions and 20 rules per path. Leaving them out and setting them to `[]` both mean none, without drift.
- `codigate_app_edge_rules`: the API's limits are checked at plan time: `waf.exclusions` (rule ids 1-999999, at most 100), `challenge.cookie_minutes` (5-1440) and `challenge.auto_per_minute` (10-1000000).
- New resource `codigate_workspace_alerts` (`/workspace/alerts`): the webhook and ntfy channels for origin health alerts. `webhook_url` and `ntfy_url` are sensitive, checked at plan time like the API (`https://` only, at most 2000 characters, no spaces, a host) and each turned off by leaving it out. `signing_secret` (sensitive) is set when Terraform adds the webhook and kept when the URL changes; `has_secret` and `allowed` (the plan allows these channels) are read-only. Import with id `workspace`; destroy turns both channels off. Rotating the secret and sending a test alert stay API-only.
- Data source `codigate_app`: `not_live_reason`, `agent_connected` and `created_at`.

## 0.2.0

- New data source `codigate_identity_provider`: looks up an identity provider by `id` or `name` (for example one made in the dashboard) and returns its type, issuer, client id, scopes, groups claim, redirect URI and whether a client secret is stored. The client secret itself is never returned.
- Fix: `codigate_app` with `access = "public"` was rejected by the API (422 "service tokens field must be an array") because the provider sent `null` for `service_tokens` and `bypass_paths`.

## 0.1.1

- Dependencies: golang.org/x/crypto 0.59.0, golang.org/x/net 0.63.0 and google.golang.org/grpc 1.85.0, for the advisories govulncheck reported in 0.1.0 (GO-2026-5026, -5970, -6061, -6348, -6443, -6603, -6611, -6612, -6617). Do not use 0.1.0.

## 0.1.0

First release.

- Resources: `codigate_agent`, `codigate_app`, `codigate_app_edge_rules`, `codigate_identity_provider`, `codigate_domain`, `codigate_service_token`, `codigate_log_destination`, `codigate_workspace_branding`, all importable.
- Data sources: `codigate_workspace`, `codigate_agent`, `codigate_app`.
- Authentication with a workspace API token (`CODIGATE_API_TOKEN`); viewer tokens can plan and read, admin tokens can apply.
