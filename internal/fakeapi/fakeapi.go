// Package fakeapi is an in-memory stand-in for the Codigate workspace API (/api/v1), for the
// provider's unit tests and local end-to-end runs. It mirrors the shapes, status codes and
// normalizations of control-plane/app/Http/Controllers/Api, not every validation rule.
package fakeapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/codigate/terraform-provider-codigate/internal/client"
)

// API is the fake. AdminToken may read and write, ViewerToken may only read.
type API struct {
	AdminToken  string
	ViewerToken string
	// AppDomain is the workspace's app domain; app hostnames under it are live without a verified domain.
	AppDomain string
	// Preverified lists domains that count as verified without being in the API, like ones verified
	// before Terraform managed the workspace. Public apps and bypass paths need one, as in the real API.
	Preverified []string

	mu         sync.Mutex
	seq        int
	agents     map[string]*client.Agent
	apps       map[string]*client.App
	edge       map[string]client.EdgeRules
	custom     map[string][]client.CustomRule
	protect    map[string][]client.ProtectedPath
	protectSeq int
	ifMatch    string
	idps       map[string]*idp
	domains    map[string]*client.Domain
	tokens     map[string]*client.ServiceToken
	logs       map[string]*logDest
	branding   client.Branding
	alerts     alerts
	// appDefaults are the defaults for new apps (P3-67), stored as sent.
	appDefaults client.AppDefaults
	// publicLive records apps that were ever public and live at once.
	publicLive map[string]bool
	// AlertsBlocked makes the workspace's plan refuse new alert channels, like the Free plan.
	AlertsBlocked bool
	// CustomRulesBlocked makes the plan refuse custom rules (only an empty list is accepted), like Starter.
	CustomRulesBlocked bool
	requests           []string
	// PartnerToken is an admin partner token (cgm_, ADR 0058): /partner routes, and the workspace routes for a
	// customer named in Codigate-Workspace (all customers share this fake's one workspace).
	PartnerToken string
	customers    map[string]*client.Customer
	// WorkspaceHeaders are the Codigate-Workspace headers of requests so far.
	WorkspaceHeaders []string
	// Templates are the partner's templates (tpl_...) with the customer fields each asks for.
	Templates map[string][]string
}

type alerts struct {
	webhook, ntfy, secret *string
	// errorsOff and silentOff are the traffic alert kinds turned off (both default on).
	errorsOff, silentOff bool
}

type idp struct {
	client.IdentityProvider
	secret string
}

type logDest struct {
	client.LogDestination
	authHeader, secretKey string
}

// New returns an empty fake for one workspace.
func New(adminToken, viewerToken string) *API {
	return &API{
		AdminToken: adminToken, ViewerToken: viewerToken, AppDomain: "acme.codigate.app",
		agents: map[string]*client.Agent{}, apps: map[string]*client.App{}, edge: map[string]client.EdgeRules{},
		custom: map[string][]client.CustomRule{}, protect: map[string][]client.ProtectedPath{}, idps: map[string]*idp{}, domains: map[string]*client.Domain{}, tokens: map[string]*client.ServiceToken{},
		logs: map[string]*logDest{}, branding: client.Branding{Allowed: true}, customers: map[string]*client.Customer{},
	}
}

// Start serves the fake on a local httptest server; the API base URL is server.URL + "/api/v1".
func (a *API) Start() *httptest.Server { return httptest.NewServer(a) }

// Requests lists "METHOD /path" of every request so far.
func (a *API) Requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.requests...)
}

// Remove deletes an object by id behind Terraform's back, to simulate drift. The id
// "branding" resets the workspace branding, "alerts" turns the alert channels off.
func (a *API) Remove(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id == "branding" {
		a.branding.Accent, a.branding.Logo = nil, nil
		return
	}
	if id == "alerts" {
		a.alerts = alerts{}
		return
	}
	delete(a.agents, id)
	delete(a.apps, id)
	delete(a.edge, id)
	delete(a.custom, id)
	delete(a.protect, id)
	delete(a.idps, id)
	delete(a.domains, id)
	delete(a.tokens, id)
	delete(a.logs, id)
}

// EdgeRulesFor returns the stored edge rules of every app, as the API keeps them.
func (a *API) EdgeRulesFor() []client.EdgeRules {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]client.EdgeRules, 0, len(a.edge))
	for _, r := range a.edge {
		out = append(out, r)
	}
	return out
}

// ClearEdgeRules resets an app's edge rules behind Terraform's back.
func (a *API) ClearEdgeRules(appID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.edge, appID)
}

// SetAgentConnected marks an agent as connected, as a running agent would.
func (a *API) SetAgentConnected(id string, connected bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ag, ok := a.agents[id]; ok {
		ag.Connected = connected
	}
}

// IDs returns the ids of every stored object, for assertions.
func (a *API) IDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range []func() []string{
		func() []string { return keys(a.agents) }, func() []string { return keys(a.apps) },
		func() []string { return keys(a.idps) }, func() []string { return keys(a.domains) },
		func() []string { return keys(a.tokens) }, func() []string { return keys(a.logs) },
	} {
		out = append(out, m()...)
	}
	sort.Strings(out)
	return out
}

func keys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

type apiError struct {
	status int
	msg    string
	errors map[string][]string
}

func notFound() *apiError { return &apiError{status: 404, msg: "Not found."} }

func invalid(field, msg string) *apiError {
	return &apiError{status: 422, msg: msg, errors: map[string][]string{field: {msg}}}
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	a.ifMatch = r.Header.Get("If-Match")
	w.Header().Set("Content-Type", "application/json")
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if h := r.Header.Get("Codigate-Workspace"); h != "" {
		a.WorkspaceHeaders = append(a.WorkspaceHeaders, h)
	}
	partner := auth == a.PartnerToken && auth != ""
	if strings.HasPrefix(r.URL.Path, "/api/v1/partner") {
		var body map[string]any
		if r.Method != http.MethodGet && r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		if !partner {
			writeError(w, &apiError{status: 401, msg: "The partner API takes a partner token."})
			return
		}
		status, out, err := a.partnerRoute(r.Method, strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/partner"), "/"), body)
		switch {
		case err != nil:
			writeError(w, err)
		case out == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(out)
		}
		return
	}
	switch {
	case partner:
		if h := r.Header.Get("Codigate-Workspace"); h == "" {
			writeError(w, &apiError{status: 400, msg: "A partner token needs the header Codigate-Workspace: ws_..."})
			return
		} else if a.customers[h] == nil {
			writeError(w, &apiError{status: 404, msg: "Workspace " + h + " is not one of your customers."})
			return
		}
	case auth == a.AdminToken && auth != "":
	case auth == a.ViewerToken && auth != "":
		if r.Method != http.MethodGet {
			writeError(w, &apiError{status: 403, msg: "This token can only read."})
			return
		}
	default:
		writeError(w, &apiError{status: 401, msg: "Unauthenticated."})
		return
	}
	route, ok := strings.CutPrefix(r.URL.Path, "/api/v1")
	if !ok {
		writeError(w, notFound())
		return
	}
	var body map[string]any
	if r.Body != nil && r.Method != http.MethodGet {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if body == nil {
		body = map[string]any{}
	}
	status, out, err := a.route(r.Method, strings.Split(strings.Trim(route, "/"), "/"), body)
	if err != nil {
		writeError(w, err)
		return
	}
	if out == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func writeError(w http.ResponseWriter, e *apiError) {
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": e.msg, "errors": e.errors})
}

func data(v any) map[string]any { return map[string]any{"data": v} }

func (a *API) route(method string, seg []string, b map[string]any) (int, any, *apiError) {
	key := method + " " + seg[0]
	switch len(seg) {
	case 1:
		switch key {
		case "GET workspace":
			return 200, map[string]any{"id": "ws_fake", "name": "Acme", "slug": "acme", "app_domain": a.AppDomain, "plan": "business", "suspended": false,
				"limits": map[string]any{"agents": nil, "apps": 40, "max_apps": nil, "members": 100, "domains": nil, "traffic_gb": 5000, "share_mbit": 500}}, nil
		case "GET agents":
			return 200, data(sorted(a.agents, func(x *client.Agent) string { return x.Name })), nil
		case "POST agents":
			return a.createAgent(b)
		case "GET apps":
			list := sorted(a.apps, func(x *client.App) string { return x.Hostname })
			for _, x := range list {
				a.refreshApp(x)
			}
			return 200, data(list), nil
		case "POST apps":
			return a.createApp(b)
		case "GET identity-providers":
			return 200, data(sorted(a.idps, func(x *idp) string { return x.Name })), nil
		case "POST identity-providers":
			return a.saveIdp(nil, b)
		case "GET domains":
			return 200, data(sorted(a.domains, func(x *client.Domain) string { return x.Name })), nil
		case "POST domains":
			return a.createDomain(b)
		case "GET service-tokens":
			return 200, data(sorted(a.tokens, func(x *client.ServiceToken) string { return x.Name })), nil
		case "POST service-tokens":
			return a.createToken(b)
		case "GET log-destinations":
			return 200, data(sorted(a.logs, func(x *logDest) string { return x.Name })), nil
		case "POST log-destinations":
			return a.saveLog(nil, b)
		}
	case 2:
		id := seg[1]
		switch key {
		case "GET workspace", "PUT workspace", "DELETE workspace":
			if id == "branding" {
				return a.brandingRoute(method, b)
			}
			if id == "alerts" && method != "DELETE" {
				return a.alertsRoute(method, b)
			}
			if id == "app-defaults" && method != "DELETE" {
				return a.appDefaultsRoute(method, b)
			}
		case "GET agents", "PATCH agents", "DELETE agents":
			ag, ok := a.agents[id]
			if !ok {
				return 0, nil, notFound()
			}
			switch method {
			case "GET":
				return 200, data(ag), nil
			case "PATCH":
				muted, hasMuted := b["alerts_muted"]
				if _, hasName := b["name"]; hasName || !hasMuted {
					name, e := str(b, "name", true, 100)
					if e != nil {
						return 0, nil, e
					}
					ag.Name = name
				}
				if hasMuted {
					on, isBool := muted.(bool)
					if !isBool {
						return 0, nil, invalid("alerts_muted", "The alerts muted field must be true or false.")
					}
					ag.AlertsMuted = on
				}
				return 200, data(ag), nil
			}
			for _, x := range a.apps {
				if x.AgentID != nil && *x.AgentID == id {
					return 0, nil, invalid("agent", "Delete or move the apps that use this agent first.")
				}
			}
			delete(a.agents, id)
			return 0, nil, nil
		case "GET apps", "PATCH apps", "DELETE apps":
			x, ok := a.apps[id]
			if !ok {
				return 0, nil, notFound()
			}
			switch method {
			case "GET":
				a.refreshApp(x)
				return 200, data(x), nil
			case "PATCH":
				return a.updateApp(x, b)
			}
			delete(a.apps, id)
			delete(a.edge, id)
			return 0, nil, nil
		case "GET identity-providers", "PATCH identity-providers", "DELETE identity-providers":
			p, ok := a.idps[id]
			if !ok {
				return 0, nil, notFound()
			}
			switch method {
			case "GET":
				return 200, data(p), nil
			case "PATCH":
				return a.saveIdp(p, b)
			}
			for _, x := range a.apps {
				if slices.Contains(x.IdpIDs, id) || (x.IdpID != nil && *x.IdpID == id) {
					return 0, nil, invalid("identity_provider", "Apps still log in with this identity provider.")
				}
			}
			delete(a.idps, id)
			return 0, nil, nil
		case "GET domains", "DELETE domains":
			d, ok := a.domains[id]
			if !ok {
				return 0, nil, notFound()
			}
			if method == "GET" {
				return 200, data(d), nil
			}
			delete(a.domains, id)
			return 0, nil, nil
		case "GET service-tokens", "DELETE service-tokens":
			t, ok := a.tokens[id]
			if !ok {
				return 0, nil, notFound()
			}
			if method == "GET" {
				return 200, data(a.presentToken(t)), nil
			}
			delete(a.tokens, id)
			for _, x := range a.apps {
				x.ServiceTokens = without(x.ServiceTokens, id)
			}
			return 0, nil, nil
		case "GET log-destinations", "PATCH log-destinations", "DELETE log-destinations":
			l, ok := a.logs[id]
			if !ok {
				return 0, nil, notFound()
			}
			switch method {
			case "GET":
				return 200, data(l.LogDestination), nil
			case "PATCH":
				return a.saveLog(l, b)
			}
			delete(a.logs, id)
			return 0, nil, nil
		}
	case 3:
		id, sub := seg[1], seg[2]
		switch key + "/" + sub {
		case "POST agents/rotate":
			ag, ok := a.agents[id]
			if !ok {
				return 0, nil, notFound()
			}
			return 200, map[string]any{"data": ag, "token": a.secret("cga_")}, nil
		case "PUT apps/access", "PUT apps/enabled", "GET apps/edge-rules", "PUT apps/edge-rules":
			x, ok := a.apps[id]
			if !ok {
				return 0, nil, notFound()
			}
			switch sub {
			case "access":
				return a.setAccess(x, b)
			case "enabled":
				en, _ := b["enabled"].(bool)
				x.Enabled = en
				a.refreshApp(x)
				return 200, data(x), nil
			}
			if method == "PUT" {
				var rules client.EdgeRules
				raw, _ := json.Marshal(b)
				if err := json.Unmarshal(raw, &rules); err != nil {
					return 0, nil, invalid("rules", "Invalid edge rules.")
				}
				if e := normalizeEdgeRules(&rules); e != nil {
					return 0, nil, e
				}
				a.edge[id] = rules
			}
			return 200, data(a.edgeView(id)), nil
		case "GET apps/custom-rules", "PUT apps/custom-rules":
			if _, ok := a.apps[id]; !ok {
				return 0, nil, notFound()
			}
			if method == "PUT" {
				return a.setCustomRules(id, b)
			}
			return 200, data(a.customView(id)), nil
		case "GET apps/protected-paths", "PUT apps/protected-paths":
			if _, ok := a.apps[id]; !ok {
				return 0, nil, notFound()
			}
			if method == "PUT" {
				return a.setProtected(id, b)
			}
			return 200, data(a.protectView(id)), nil
		case "POST domains/verify":
			d, ok := a.domains[id]
			if !ok {
				return 0, nil, notFound()
			}
			if !strings.HasSuffix(d.Name, ".verified.test") {
				return 0, nil, invalid("domain", "No TXT record "+d.Challenge.Name+" with the expected value yet.")
			}
			now := stamp()
			d.Verified, d.VerifiedAt, d.ExpiresAt = true, &now, nil
			return 200, data(d), nil
		}
	}
	return 0, nil, notFound()
}

func (a *API) nextID(prefix string) string {
	a.seq++
	return fmt.Sprintf("%s%06d", prefix, a.seq)
}

func (a *API) secret(prefix string) string {
	a.seq++
	sum := sha256.Sum256([]byte(fmt.Sprint(prefix, a.seq)))
	return prefix + hex.EncodeToString(sum[:16])
}

func stamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

func ptr(s string) *string { return &s }

func sorted[T any](m map[string]T, by func(T) string) []T {
	out := make([]T, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return by(out[i]) < by(out[j]) })
	return out
}

func without(list []string, v string) []string {
	out := []string{}
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func str(b map[string]any, key string, required bool, max int) (string, *apiError) {
	v, ok := b[key]
	if !ok || v == nil {
		if required {
			return "", invalid(key, "The "+key+" field is required.")
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", invalid(key, "The "+key+" field must be a string.")
	}
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", invalid(key, "The "+key+" field is required.")
	}
	if max > 0 && len(s) > max {
		return "", invalid(key, fmt.Sprintf("The %s field must not be greater than %d characters.", key, max))
	}
	return s, nil
}

func strs(b map[string]any, key string) []string {
	out := []string{}
	l, _ := b[key].([]any)
	for _, v := range l {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (a *API) createAgent(b map[string]any) (int, any, *apiError) {
	name, e := str(b, "name", true, 100)
	if e != nil {
		return 0, nil, e
	}
	ag := &client.Agent{ID: a.nextID("agt_"), Name: name, CreatedAt: ptr(stamp())}
	a.agents[ag.ID] = ag
	return 201, map[string]any{"data": ag, "token": a.secret("cga_")}, nil
}

func (a *API) hostname(b map[string]any) (string, *apiError) {
	h, e := str(b, "hostname", true, 253)
	if e != nil {
		return "", e
	}
	h = client.NormalizeHostname(h)
	if !strings.Contains(h, ".") {
		return "", invalid("hostname", "Enter a full hostname, for example app.example.com.")
	}
	return h, nil
}

func (a *API) hostnameTaken(h, except string) bool {
	for _, x := range a.apps {
		if x.Hostname == h && x.ID != except {
			return true
		}
		if x.ID != except && slices.Contains(x.RedirectHostnames, h) {
			return true
		}
	}
	return false
}

// redirects checks redirect_hostnames like the API (P3-23): at most 10, valid, covered by a verified
// domain, not the app's own hostname and not used by another app.
func (a *API) redirects(b map[string]any, appID, main string) ([]string, *apiError) {
	v, ok := b["redirect_hostnames"]
	if !ok || v == nil {
		return nil, nil
	}
	if _, isList := v.([]any); !isList {
		return nil, invalid("redirect_hostnames", "The redirect hostnames field must be an array.")
	}
	raw := strs(b, "redirect_hostnames")
	for i := range raw {
		raw[i] = client.NormalizeHostname(raw[i])
	}
	out := uniqueSorted(raw)
	if len(out) > 10 {
		return nil, invalid("redirect_hostnames", "At most 10 redirect hostnames per app.")
	}
	for _, h := range out {
		switch {
		case !strings.Contains(h, "."):
			return nil, invalid("redirect_hostnames", `"`+h+`" is not a valid hostname.`)
		case h == main:
			return nil, invalid("redirect_hostnames", h+" is the app's own hostname.")
		case !a.verifiedDomainCovers(h):
			return nil, invalid("redirect_hostnames", "Verify a domain that covers "+h+" first: a redirect hostname must be on one of your own domains.")
		case a.hostnameTaken(h, appID):
			return nil, invalid("redirect_hostnames", h+" is already in use by another app. Delete that app or remove the name there first.")
		}
	}
	return out, nil
}

func (a *API) createApp(b map[string]any) (int, any, *apiError) {
	name, e := str(b, "name", true, 100)
	if e != nil {
		return 0, nil, e
	}
	h, e := a.hostname(b)
	if e != nil {
		return 0, nil, e
	}
	if a.hostnameTaken(h, "") {
		return 0, nil, invalid("hostname", "This hostname is already in use.")
	}
	agentID, e := str(b, "agent_id", true, 0)
	if e != nil {
		return 0, nil, e
	}
	if _, ok := a.agents[agentID]; !ok {
		return 0, nil, invalid("agent_id", "Unknown agent.")
	}
	redirects, e := a.redirects(b, "", h)
	if e != nil {
		return 0, nil, e
	}
	if redirects == nil {
		redirects = []string{}
	}
	x := &client.App{ID: a.nextID("app_"), Name: name, Hostname: h, AgentID: &agentID, Access: "protected",
		ServiceTokens: []string{}, BypassPaths: []string{}, RedirectHostnames: redirects, Enabled: true, CreatedAt: ptr(stamp())}
	a.apps[x.ID] = x
	a.refreshApp(x)
	return 201, data(x), nil
}

func (a *API) updateApp(x *client.App, b map[string]any) (int, any, *apiError) {
	if _, ok := b["name"]; ok {
		name, e := str(b, "name", true, 100)
		if e != nil {
			return 0, nil, e
		}
		x.Name = name
	}
	if _, ok := b["hostname"]; ok {
		h, e := a.hostname(b)
		if e != nil {
			return 0, nil, e
		}
		if a.hostnameTaken(h, x.ID) {
			return 0, nil, invalid("hostname", "This hostname is already in use.")
		}
		x.Hostname = h
	}
	if _, ok := b["agent_id"]; ok {
		id, e := str(b, "agent_id", true, 0)
		if e != nil {
			return 0, nil, e
		}
		if _, ok := a.agents[id]; !ok {
			return 0, nil, invalid("agent_id", "Unknown agent.")
		}
		x.AgentID = &id
	}
	if v, ok := b["alerts_muted"]; ok {
		muted, isBool := v.(bool)
		if !isBool {
			return 0, nil, invalid("alerts_muted", "The alerts muted field must be true or false.")
		}
		x.AlertsMuted = muted
	}
	if v, ok := b["hsts"]; ok {
		on, isBool := v.(bool)
		if !isBool {
			return 0, nil, invalid("hsts", "The hsts field must be true or false.")
		}
		x.HSTS = on
	}
	redirects, e := a.redirects(b, x.ID, x.Hostname)
	if e != nil {
		return 0, nil, e
	}
	if redirects != nil {
		x.RedirectHostnames = redirects
	}
	a.refreshApp(x)
	return 200, data(x), nil
}

func (a *API) setAccess(x *client.App, b map[string]any) (int, any, *apiError) {
	access, _ := b["access"].(string)
	// Like the API's "sometimes|array" rules: a key that is present must hold an array, never null.
	for _, k := range []string{"service_tokens", "bypass_paths"} {
		if v, ok := b[k]; ok {
			if _, isList := v.([]any); !isList {
				return 0, nil, invalid(k, "The "+strings.ReplaceAll(k, "_", " ")+" field must be an array.")
			}
		}
	}
	switch access {
	case "public":
		if !a.verifiedDomainCovers(x.Hostname) {
			return 0, nil, invalid("access", "Public apps need a verified domain that covers "+x.Hostname+".")
		}
		x.Access, x.IdpID, x.IdpIDs, x.Policy, x.ServiceTokens, x.BypassPaths = "public", nil, []string{}, nil, []string{}, []string{}
	case "protected":
		idpID, _ := b["idp_id"].(string)
		ids := []string{idpID}
		if raw, ok := b["idp_ids"]; ok && raw != nil {
			if _, isList := raw.([]any); !isList {
				return 0, nil, invalid("idp_ids", "The idp ids field must be an array.")
			}
			ids = strs(b, "idp_ids")
			if len(ids) < 1 || len(ids) > 10 {
				return 0, nil, invalid("idp_ids", "The idp ids field must have between 1 and 10 items.")
			}
			if idpID != "" && idpID != ids[0] {
				return 0, nil, invalid("idp_id", "The idp id must be the first of idp_ids.")
			}
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if _, ok := a.idps[id]; !ok {
				return 0, nil, invalid("identity_provider", "Unknown identity provider.")
			}
			if seen[id] {
				return 0, nil, invalid("idp_ids", "The idp ids field has a duplicate value.")
			}
			seen[id] = true
		}
		raw, _ := json.Marshal(b["policy"])
		var pol client.Policy
		if err := json.Unmarshal(raw, &pol); err != nil || b["policy"] == nil {
			return 0, nil, invalid("policy", "The policy field is required when access is protected.")
		}
		pol.Emails, pol.EmailDomains, pol.Groups = lowerSorted(pol.Emails), lowerSorted(pol.EmailDomains), uniqueSorted(pol.Groups)
		otherGroups := 0
		for id, groups := range pol.IdpGroups {
			if !seen[id] || id == ids[0] {
				return 0, nil, invalid("policy.idp_groups", "Groups can only name the app's other identity providers.")
			}
			pol.IdpGroups[id] = uniqueSorted(groups)
			if len(pol.IdpGroups[id]) == 0 {
				delete(pol.IdpGroups, id)
			}
			otherGroups += len(pol.IdpGroups[id])
		}
		ruleEntries := 0
		if len(pol.IdpRules) > 0 {
			if pol.Everyone || len(pol.Emails)+len(pol.EmailDomains)+len(pol.Groups)+len(pol.IdpGroups) > 0 {
				return 0, nil, invalid("policy.idp_rules", "With idp_rules the rest of the policy must be empty.")
			}
			for id, r := range pol.IdpRules {
				if !seen[id] {
					return 0, nil, invalid("policy.idp_rules", "Rules can only name the app's identity providers.")
				}
				r.Emails, r.EmailDomains, r.Groups, r.Subjects = lowerSorted(r.Emails), lowerSorted(r.EmailDomains), uniqueSorted(r.Groups), uniqueSorted(r.Subjects)
				n := len(r.Emails) + len(r.EmailDomains) + len(r.Groups) + len(r.Subjects)
				if !r.Everyone && n == 0 {
					return 0, nil, invalid("policy.idp_rules", "The rule for "+id+" lets nobody in.")
				}
				pol.IdpRules[id] = r
				ruleEntries += n + 1
			}
		}
		if !pol.Everyone && len(pol.Emails)+len(pol.EmailDomains)+len(pol.Groups)+otherGroups+ruleEntries == 0 {
			return 0, nil, invalid("policy", "The policy lets nobody in.")
		}
		paths := uniqueSorted(strs(b, "bypass_paths"))
		if len(paths) > 0 && !a.verifiedDomainCovers(x.Hostname) {
			return 0, nil, invalid("access", "Bypass paths need a verified domain that covers "+x.Hostname+".")
		}
		first := ids[0]
		x.Access, x.IdpID, x.IdpIDs, x.Policy = "protected", &first, ids, &pol
		if _, ok := b["service_tokens"]; ok {
			ids := uniqueSorted(strs(b, "service_tokens"))
			for _, id := range ids {
				if _, ok := a.tokens[id]; !ok {
					return 0, nil, invalid("service_tokens", "Unknown service token: "+id+".")
				}
			}
			x.ServiceTokens = ids
		}
		if _, ok := b["bypass_paths"]; ok {
			x.BypassPaths = paths
		}
	default:
		return 0, nil, invalid("access", "The selected access is invalid.")
	}
	a.refreshApp(x)
	return 200, data(x), nil
}

func lowerSorted(l []string) []string {
	for i := range l {
		l[i] = strings.ToLower(strings.TrimSpace(l[i]))
	}
	return uniqueSorted(l)
}

func uniqueSorted(l []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range l {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func (a *API) verifiedDomainCovers(h string) bool {
	covers := func(name string) bool { return h == name || strings.HasSuffix(h, "."+name) }
	for _, name := range a.Preverified {
		if covers(name) {
			return true
		}
	}
	for _, d := range a.domains {
		if d.Verified && covers(d.Name) {
			return true
		}
	}
	return false
}

func (a *API) refreshApp(x *client.App) {
	covered := strings.HasSuffix(x.Hostname, "."+a.AppDomain) || a.verifiedDomainCovers(x.Hostname)
	var reason string
	switch {
	case !x.Enabled:
		reason = "switched off"
	case !covered:
		reason = "needs a verified domain"
	case x.Access != "public" && (x.IdpID == nil || x.Policy == nil):
		reason = "needs access settings"
	}
	x.Live = reason == ""
	if x.Live && x.Access == "public" {
		if a.publicLive == nil {
			a.publicLive = map[string]bool{}
		}
		a.publicLive[x.ID] = true
	}
	x.NotLiveReason = nil
	if reason != "" {
		x.NotLiveReason = &reason
	}
}

func (a *API) edgeView(appID string) client.EdgeRulesView {
	return client.EdgeRulesView{AppID: appID, Rules: presentRules(a.edge[appID]), AdvancedAllowed: true, Inactive: []string{}}
}

// presentRules fills the parts the API always returns, as the control plane's EdgeRules::present.
func presentRules(r client.EdgeRules) client.EdgeRules {
	for _, l := range []*[]string{&r.AllowIPs, &r.DenyIPs, &r.AllowCountries, &r.DenyCountries} {
		if *l == nil {
			*l = []string{}
		}
	}
	if r.Paths == nil {
		r.Paths = []client.PathRule{}
	}
	if r.Waf == nil || r.Waf.Mode == "" {
		r.Waf = &client.Waf{Mode: "off"}
	}
	if r.Waf.Exclusions == nil {
		r.Waf.Exclusions = []int64{}
	}
	if r.Waf.PathExclusions == nil {
		r.Waf.PathExclusions = []client.WafPathExclusion{}
	}
	if r.Challenge != nil && r.Challenge.SkipPaths == nil {
		c := *r.Challenge
		c.SkipPaths = []string{}
		r.Challenge = &c
	}
	if r.ManagedRules == "" {
		r.ManagedRules = "on"
	}
	return r
}

// appDefaultsRoute serves GET and PUT /workspace/app-defaults (P3-67).
func (a *API) appDefaultsRoute(method string, b map[string]any) (int, any, *apiError) {
	if method == "PUT" {
		for k := range b {
			if k != "access" && k != "edge_rules" {
				return 0, nil, invalid("app_defaults", "Unknown fields: "+k+".")
			}
		}
		var in client.AppDefaults
		raw, _ := json.Marshal(b)
		if err := json.Unmarshal(raw, &in); err != nil {
			return 0, nil, invalid("app_defaults", "Invalid app defaults.")
		}
		if in.Access != nil {
			if len(in.Access.IdentityProviders) == 0 {
				return 0, nil, invalid("access.identity_providers", "The access.identity_providers field is required.")
			}
			for _, id := range in.Access.IdentityProviders {
				if _, ok := a.idps[id]; !ok {
					return 0, nil, invalid("identity_provider", "Unknown identity provider.")
				}
			}
			if in.Access.Policy == nil {
				in.Access.Policy = &client.Policy{}
			}
		}
		if in.EdgeRules != nil {
			if e := normalizeEdgeRules(in.EdgeRules); e != nil {
				return 0, nil, e
			}
		}
		a.appDefaults = in
	}
	out := client.AppDefaults{Access: a.appDefaults.Access}
	if a.appDefaults.EdgeRules != nil {
		r := presentRules(*a.appDefaults.EdgeRules)
		out.EdgeRules = &r
	}
	return 200, data(out), nil
}

// AppDefaults returns the stored defaults for new apps.
func (a *API) AppDefaults() client.AppDefaults {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.appDefaults
}

func (a *API) saveIdp(p *idp, b map[string]any) (int, any, *apiError) {
	creating := p == nil
	if creating {
		typ := "oidc"
		if t, ok := b["type"].(string); ok && t != "" {
			typ = t
		}
		if typ != "oidc" && typ != "email" && typ != "members" {
			return 0, nil, invalid("type", "The selected type is invalid.")
		}
		if typ == "members" {
			for _, q := range a.idps {
				if q.Type == "members" {
					return 0, nil, invalid("type", "The workspace already has a workspace members provider.")
				}
			}
		}
		p = &idp{IdentityProvider: client.IdentityProvider{Type: typ, Scopes: []string{}}}
	}
	if _, ok := b["name"]; ok || creating {
		name, e := str(b, "name", true, 100)
		if e != nil {
			return 0, nil, e
		}
		p.Name = name
	}
	if p.Type == "oidc" {
		if _, ok := b["issuer"]; ok || creating {
			iss, e := str(b, "issuer", true, 255)
			if e != nil {
				return 0, nil, e
			}
			if !strings.HasPrefix(iss, "https://") {
				return 0, nil, invalid("issuer", "The issuer must be an https URL.")
			}
			p.Issuer = strings.TrimRight(iss, "/")
		}
		if _, ok := b["client_id"]; ok || creating {
			cid, e := str(b, "client_id", true, 255)
			if e != nil {
				return 0, nil, e
			}
			p.ClientID = cid
		}
		if s, _ := b["client_secret"].(string); s != "" {
			p.secret = s
		}
		if rm, _ := b["remove_client_secret"].(bool); rm {
			p.secret = ""
		}
		if _, ok := b["scopes"]; ok {
			p.Scopes = strs(b, "scopes")
		}
		if _, ok := b["groups_claim"]; ok {
			g, _ := str(b, "groups_claim", false, 64)
			p.GroupsClaim = g
		}
		if p.GroupsClaim == "" {
			p.GroupsClaim = "groups"
		}
		p.RedirectURI = "https://auth.codigate.test/oidc/callback"
	}
	p.HasClientSecret = p.secret != ""
	if creating {
		p.ID = a.nextID("idp_")
		a.idps[p.ID] = p
		return 201, data(p), nil
	}
	return 200, data(p), nil
}

func (a *API) createDomain(b map[string]any) (int, any, *apiError) {
	name, e := str(b, "name", true, 253)
	if e != nil {
		return 0, nil, e
	}
	name = client.NormalizeHostname(name)
	for _, d := range a.domains {
		if d.Name == name {
			return 0, nil, invalid("name", "This domain is already added.")
		}
	}
	expires := time.Now().UTC().AddDate(0, 0, 7).Format("2006-01-02T15:04:05Z")
	d := &client.Domain{ID: a.nextID("dom_"), Name: name, ExpiresAt: &expires, Challenge: client.DomainChallenge{
		Type: "TXT", Name: "_codigate-challenge." + name, Host: "_codigate-challenge", Value: a.secret("codigate-verify="),
	}}
	a.domains[d.ID] = d
	return 201, data(d), nil
}

func (a *API) presentToken(t *client.ServiceToken) client.ServiceToken {
	out := *t
	out.Secret, out.Certificate, out.PrivateKey, out.PKCS12, out.PKCS12Password = nil, nil, nil, nil, nil
	out.Apps = []string{}
	for _, x := range sorted(a.apps, func(x *client.App) string { return x.Hostname }) {
		for _, id := range x.ServiceTokens {
			if id == t.ID {
				out.Apps = append(out.Apps, x.ID)
			}
		}
	}
	return out
}

func (a *API) createToken(b map[string]any) (int, any, *apiError) {
	name, e := str(b, "name", true, 100)
	if e != nil {
		return 0, nil, e
	}
	typ := "secret"
	if s, ok := b["type"].(string); ok && s != "" {
		typ = s
	}
	t := &client.ServiceToken{ID: a.nextID("svc_"), Name: name, Type: typ, Apps: []string{}, CreatedAt: ptr(stamp())}
	if d, ok := b["expires_in_days"].(float64); ok {
		if d < 1 || d > 3650 {
			return 0, nil, invalid("expires_in_days", "The expires in days field must be between 1 and 3650.")
		}
		t.ExpiresAt = ptr(time.Now().UTC().AddDate(0, 0, int(d)).Format("2006-01-02T15:04:05Z"))
	}
	out := *t
	switch typ {
	case "secret":
		out.Secret = ptr(a.secret("cgs_"))
	case "certificate":
		pem, _ := b["certificate"].(string)
		if pem == "" {
			pem = "-----BEGIN CERTIFICATE-----\n" + a.secret("") + "\n-----END CERTIFICATE-----"
			out.PrivateKey = ptr("-----BEGIN PRIVATE KEY-----\n" + a.secret("") + "\n-----END PRIVATE KEY-----")
			out.PKCS12 = ptr(base64.StdEncoding.EncodeToString([]byte(a.secret("p12"))))
			out.PKCS12Password = ptr(a.secret(""))
		}
		sum := sha256.Sum256([]byte(strings.TrimSpace(pem)))
		fp := hex.EncodeToString(sum[:])
		for _, o := range a.tokens {
			if o.CertSHA256 != nil && *o.CertSHA256 == fp {
				return 0, nil, invalid("certificate", "Another service token already uses this certificate.")
			}
		}
		exp := time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02T15:04:05Z")
		t.CertSHA256, t.CertExpiresAt = &fp, &exp
		out.CertSHA256, out.CertExpiresAt = &fp, &exp
		out.Certificate = &pem
	default:
		return 0, nil, invalid("type", "The selected type is invalid.")
	}
	a.tokens[t.ID] = t
	return 201, data(out), nil
}

var logFields = map[string][]string{
	"https":  {"url"},
	"syslog": {"host", "port", "app_name"},
	"s3":     {"endpoint", "region", "bucket", "prefix", "access_key"},
}

func (a *API) saveLog(l *logDest, b map[string]any) (int, any, *apiError) {
	if s, _ := b["auth_header"].(string); s != "" && !authHeaderRe.MatchString(s) {
		return 0, nil, invalid("auth_header", `Use the form "Header-Name: value" on one line.`)
	}
	creating := l == nil
	if creating {
		typ, _ := b["type"].(string)
		if _, ok := logFields[typ]; !ok {
			return 0, nil, invalid("type", "The selected type is invalid.")
		}
		l = &logDest{LogDestination: client.LogDestination{Type: typ, Enabled: true, Config: map[string]any{}, Status: "ok"}}
	}
	if _, ok := b["name"]; ok || creating {
		name, e := str(b, "name", true, 100)
		if e != nil {
			return 0, nil, e
		}
		l.Name = name
	}
	if _, ok := b["streams"]; ok || creating {
		streams := uniqueSorted(strs(b, "streams"))
		if len(streams) == 0 {
			return 0, nil, invalid("streams", "The streams field is required.")
		}
		for _, s := range streams {
			if s != "access" && s != "audit" {
				return 0, nil, invalid("streams", "The selected stream is invalid.")
			}
		}
		l.Streams = streams
	}
	if en, ok := b["enabled"].(bool); ok {
		l.Enabled = en
	}
	cfg := map[string]any{}
	for _, f := range logFields[l.Type] {
		v, present := b[f]
		if !present {
			v = l.Config[f]
		}
		switch x := v.(type) {
		case string:
			if s := strings.TrimSpace(x); s != "" {
				cfg[f] = s
			}
		case float64:
			cfg[f] = x
		}
	}
	if l.Type == "syslog" {
		if _, ok := cfg["port"]; !ok {
			cfg["port"] = float64(6514)
		}
	}
	required := map[string][]string{"https": {"url"}, "syslog": {"host"}, "s3": {"endpoint", "region", "bucket", "access_key"}}
	for _, f := range required[l.Type] {
		if _, ok := cfg[f]; !ok {
			return 0, nil, invalid(f, "The "+f+" field is required.")
		}
	}
	l.Config = cfg
	if s, _ := b["auth_header"].(string); s != "" {
		l.authHeader = s
	}
	if c, _ := b["clear_auth_header"].(bool); c {
		l.authHeader = ""
	}
	if s, _ := b["secret_key"].(string); s != "" {
		l.secretKey = s
	}
	if l.Type == "s3" && l.secretKey == "" {
		return 0, nil, invalid("secret_key", "The secret key field is required.")
	}
	if v, ok := b["ca_pem"]; ok {
		pem, _ := v.(string)
		if pem = strings.TrimSpace(pem); pem == "" {
			l.CaSHA256 = nil
		} else {
			sum := sha256.Sum256([]byte(pem))
			l.CaSHA256 = ptr(hex.EncodeToString(sum[:]))
		}
	}
	l.HasAuthHeader, l.HasSecretKey = l.authHeader != "", l.secretKey != ""
	if !creating {
		return 200, data(l.LogDestination), nil
	}
	l.ID = a.nextID("ldst_")
	a.logs[l.ID] = l
	out := l.LogDestination
	if l.Type == "https" {
		out.SigningSecret = ptr(a.secret("whsec_"))
	}
	return 201, data(out), nil
}

func (a *API) brandingRoute(method string, b map[string]any) (int, any, *apiError) {
	switch method {
	case "GET":
		return 200, a.branding, nil
	case "DELETE":
		a.branding.Accent, a.branding.Logo = nil, nil
		return 0, nil, nil
	}
	if v, ok := b["accent"]; ok {
		if s, _ := v.(string); s == "" {
			a.branding.Accent = nil
		} else {
			s = strings.ToLower(s)
			if len(s) != 7 || s[0] != '#' {
				return 0, nil, invalid("accent", "The accent must be a #rrggbb color.")
			}
			a.branding.Accent = &s
		}
	}
	if s, _ := b["logo"].(string); s != "" {
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(raw) == 0 {
			return 0, nil, invalid("logo", "The logo must be a base64 PNG, JPEG, SVG or WebP image.")
		}
		mime := http.DetectContentType(raw)
		if strings.HasPrefix(strings.TrimSpace(string(raw)), "<svg") {
			mime = "image/svg+xml"
		}
		a.branding.Logo = ptr("data:" + strings.Split(mime, ";")[0] + ";base64," + base64.StdEncoding.EncodeToString(raw))
	}
	if rm, _ := b["remove_logo"].(bool); rm {
		a.branding.Logo = nil
	}
	return 200, a.branding, nil
}

func (a *API) alertsView(secret *string) client.Alerts {
	return client.Alerts{Allowed: !a.AlertsBlocked, WebhookURL: a.alerts.webhook, HasSecret: a.alerts.secret != nil, NtfyURL: a.alerts.ntfy, SigningSecret: secret,
		TrafficErrors: !a.alerts.errorsOff, TrafficSilent: !a.alerts.silentOff}
}

// alertsRoute mirrors SetAlertChannels: both URLs must be present, "" or null clears a channel,
// URLs are trimmed, a new webhook gets a signing secret that is returned once.
func (a *API) alertsRoute(method string, b map[string]any) (int, any, *apiError) {
	if method == "GET" {
		return 200, a.alertsView(nil), nil
	}
	urls := map[string]*string{}
	for _, f := range []string{"webhook_url", "ntfy_url"} {
		v, ok := b[f]
		if !ok {
			return 0, nil, invalid(f, "The "+f+" field must be present.")
		}
		if v == nil {
			urls[f] = nil
			continue
		}
		s, isStr := v.(string)
		if !isStr {
			return 0, nil, invalid(f, "The "+f+" field must be a string.")
		}
		if s = strings.TrimSpace(s); s == "" {
			urls[f] = nil
			continue
		}
		if len(s) > client.AlertURLMax || !strings.HasPrefix(s, "https://") || strings.ContainsAny(s, " \t") {
			return 0, nil, invalid(f, "The "+f+" field must be a valid URL.")
		}
		urls[f] = &s
	}
	kinds := map[string]*bool{}
	for _, f := range []string{"traffic_errors", "traffic_silent"} {
		if v, ok := b[f]; ok {
			on, isBool := v.(bool)
			if !isBool {
				return 0, nil, invalid(f, "The "+f+" field must be true or false.")
			}
			kinds[f] = &on
		}
	}
	wh, nt := urls["webhook_url"], urls["ntfy_url"]
	same := func(x, y *string) bool { return (x == nil && y == nil) || (x != nil && y != nil && *x == *y) }
	adding := (wh != nil && !same(wh, a.alerts.webhook)) || (nt != nil && !same(nt, a.alerts.ntfy))
	if adding && a.AlertsBlocked {
		return 0, nil, invalid("alerts", "Webhook and ntfy alerts need the Starter plan or higher.")
	}
	var secret *string
	a.alerts.webhook, a.alerts.ntfy = wh, nt
	if on := kinds["traffic_errors"]; on != nil {
		a.alerts.errorsOff = !*on
	}
	if on := kinds["traffic_silent"]; on != nil {
		a.alerts.silentOff = !*on
	}
	if wh == nil {
		a.alerts.secret = nil
	} else if a.alerts.secret == nil {
		secret = ptr(a.secret("whsec_"))
		a.alerts.secret = secret
	}
	return 200, a.alertsView(secret), nil
}

var authHeaderRe = regexp.MustCompile(`^[A-Za-z0-9-]+:[ \t]*\S[^\r\n]*$`)

// normalizeEdgeRules applies the API's checks and rewrites (control-plane EdgeRules) to the parts
// the provider shapes itself: challenge.skip_paths and the WAF rule lists. Like the API, empty
// lists are stored as absent.
func normalizeEdgeRules(r *client.EdgeRules) *apiError {
	if b := r.Ban; b != nil && b.AfterWAFBlocks == nil {
		n := b.AfterRateLimits
		b.AfterWAFBlocks = &n
	}
	switch r.ManagedRules {
	case "", "on":
		r.ManagedRules = ""
	case "off":
	default:
		return invalid("managed_rules", "Managed rules must be on or off.")
	}
	if c := r.Challenge; c != nil {
		if c.Mode == "off" {
			r.Challenge = nil
		} else {
			var out []string
			seen := map[string]bool{}
			for _, p := range c.SkipPaths {
				p = strings.ToLower(p)
				if seen[p] {
					continue
				}
				if !client.IsScopePath(p) {
					return invalid("challenge.skip_paths", fmt.Sprintf("%q is not a valid path.", p))
				}
				seen[p] = true
				out = append(out, p)
			}
			if len(out) > client.MaxChallengeSkipPath {
				return invalid("challenge.skip_paths", "At most 50 paths.")
			}
			c.SkipPaths = out
		}
	}
	w := r.Waf
	if w == nil {
		return nil
	}
	if w.Mode == "off" || w.Mode == "" {
		r.Waf = nil
		return nil
	}
	ids := map[int64]bool{}
	var excl []int64
	for _, n := range w.Exclusions {
		if n < 1 || n > client.MaxWafRuleID {
			return invalid("waf.exclusions", fmt.Sprintf("%d is not a rule id.", n))
		}
		if !ids[n] {
			ids[n] = true
			excl = append(excl, n)
		}
	}
	if len(excl) > client.MaxWafExclusions {
		return invalid("waf.exclusions", "At most 100 excluded rules.")
	}
	sort.Slice(excl, func(i, j int) bool { return excl[i] < excl[j] })
	w.Exclusions = excl
	var order []string
	byPath := map[string]map[int64]bool{}
	for _, e := range w.PathExclusions {
		p := strings.ToLower(strings.TrimSpace(e.Path))
		if p == "" && len(e.Rules) == 0 {
			continue
		}
		if !client.IsScopePath(p) {
			return invalid("waf.path_exclusions", fmt.Sprintf("%q is not a valid path.", p))
		}
		if byPath[p] == nil {
			byPath[p] = map[int64]bool{}
			order = append(order, p)
		}
		for _, n := range e.Rules {
			if (n < client.MinWafAttackRule || n > client.MaxWafAttackRule) && (n < client.MinManagedRule || n > client.MaxManagedRule) {
				return invalid("waf.path_exclusions", fmt.Sprintf("%d is not an attack rule id.", n))
			}
			byPath[p][n] = true
		}
	}
	var paths []client.WafPathExclusion
	for _, p := range order {
		if len(byPath[p]) == 0 {
			continue
		}
		if len(byPath[p]) > client.MaxWafPathRules {
			return invalid("waf.path_exclusions", fmt.Sprintf("At most 20 rules for %q.", p))
		}
		rules := make([]int64, 0, len(byPath[p]))
		for n := range byPath[p] {
			rules = append(rules, n)
		}
		sort.Slice(rules, func(i, j int) bool { return rules[i] < rules[j] })
		paths = append(paths, client.WafPathExclusion{Path: p, Rules: rules})
	}
	if len(paths) > client.MaxWafPathExclusions {
		return invalid("waf.path_exclusions", "At most 50 paths with exclusions.")
	}
	w.PathExclusions = paths
	return nil
}

// Alerts returns the workspace's alert channels as GET /workspace/alerts would.
func (a *API) Alerts() client.Alerts {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.alertsView(nil)
}

// AppByHostname returns a copy of the app with this hostname.
func (a *API) AppByHostname(h string) (client.App, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, x := range a.apps {
		if x.Hostname == h {
			return *x, true
		}
	}
	return client.App{}, false
}

// SetCustomRulesOutside replaces an app's custom rules behind Terraform's back, as the dashboard would.
func (a *API) SetCustomRulesOutside(appID string, rules []client.CustomRule) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.custom[appID] = rules
}

// CustomRulesFor returns the stored custom rules of an app.
func (a *API) CustomRulesFor(appID string) []client.CustomRule {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.custom[appID]
}

func (a *API) customView(appID string) client.CustomRulesView {
	rules := a.custom[appID]
	if rules == nil {
		rules = []client.CustomRule{}
	}
	raw, _ := json.Marshal(rules)
	return client.CustomRulesView{
		AppID: appID, Rules: rules, Allowed: !a.CustomRulesBlocked, Inactive: a.CustomRulesBlocked && len(rules) > 0,
		PathRules: int64(len(a.edge[appID].Paths)), MaxRules: client.MaxCustomRules, ETag: fmt.Sprintf(`"%x"`, sha256.Sum256(raw)),
	}
}

// setCustomRules mirrors the API's normalisation where Terraform could see it: ids, uppercase methods
// and countries, AS prefixes, a dropped ignore_case on paths, skip parts and empty value lists.
func (a *API) setCustomRules(appID string, b map[string]any) (int, any, *apiError) {
	if a.ifMatch != "" && a.ifMatch != a.customView(appID).ETag {
		return 0, nil, &apiError{status: 412, msg: "The custom rules changed since you read them. Read them again and retry."}
	}
	var in struct {
		Rules []client.CustomRule `json:"rules"`
	}
	raw, _ := json.Marshal(b)
	if err := json.Unmarshal(raw, &in); err != nil || in.Rules == nil {
		return 0, nil, invalid("rules", "Custom rules must be a list.")
	}
	if len(in.Rules) > 0 && a.CustomRulesBlocked {
		return 0, nil, invalid("rules", "Custom rules are part of the Business and Team plans.")
	}
	if len(in.Rules) > client.MaxCustomRules {
		return 0, nil, invalid("rules", "At most 50 custom rules per app.")
	}
	seen := map[string]bool{}
	for i := range in.Rules {
		r := &in.Rules[i]
		key := fmt.Sprintf("rules.%d", i)
		if r.ID == "" {
			r.ID = a.nextID("cr_fake")
		}
		if seen[r.ID] {
			return 0, nil, invalid(key, "Rule id "+r.ID+" is used twice.")
		}
		seen[r.ID] = true
		r.Name = strings.TrimSpace(r.Name)
		r.EdgeError = nil
		if r.Action != "rate_limit" {
			r.RateLimit = nil
		}
		if r.Action != "skip" {
			r.Skip = nil
		} else if r.Skip == nil || (!r.Skip.Remaining && !r.Skip.RateLimit && !r.Skip.Challenge && !r.Skip.Waf && len(r.Skip.WafRules) == 0) {
			return 0, nil, invalid(key, "A skip rule must leave something out.")
		} else if r.Skip.WafRules == nil {
			r.Skip.WafRules = []int64{}
		}
		if len(r.Groups) == 0 {
			return 0, nil, invalid(key, "1 to 5 condition groups.")
		}
		for _, g := range r.Groups {
			for j := range g {
				c := &g[j]
				ops, ok := client.CustomRuleFieldOps[c.Field]
				if !ok || !slices.Contains(ops, c.Op) {
					return 0, nil, invalid(key, "Unknown field or operator.")
				}
				if c.Values == nil {
					c.Values = []string{}
				}
				for k, v := range c.Values {
					switch c.Field {
					case "method", "country":
						c.Values[k] = strings.ToUpper(strings.TrimSpace(v))
					case "asn":
						c.Values[k] = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(v), "AS"), "as")
					case "bot":
						c.Values[k] = strings.ToLower(strings.TrimSpace(v))
						if !slices.Contains(client.CustomRuleBotClasses, c.Values[k]) {
							return 0, nil, invalid(key, "Not a bot class.")
						}
						if r.Action == "skip" && !c.Negate && c.Values[k] != "verified" {
							return 0, nil, invalid(key, "A skip rule can only use bot verified.")
						}
					}
				}
				if c.Field == "path" {
					c.IgnoreCase = false
				}
				if c.Name != nil && *c.Name == "" {
					c.Name = nil
				}
			}
		}
	}
	a.custom[appID] = in.Rules
	return 200, data(a.customView(appID)), nil
}

// Customers lists the partner's customer workspaces (ADR 0058).
func (a *API) Customers() []client.Customer {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []client.Customer{}
	for _, c := range sorted(a.customers, func(c *client.Customer) string { return c.Name }) {
		out = append(out, *c)
	}
	return out
}

// AddCustomer adds a customer workspace behind Terraform's back.
func (a *API) AddCustomer(name, plan string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.nextID("ws_")
	a.customers[id] = &client.Customer{ID: id, Name: name, Slug: strings.ToLower(strings.ReplaceAll(name, " ", "-")), Plan: plan}
	return id
}

func (a *API) partnerRoute(method, rest string, b map[string]any) (int, any, *apiError) {
	plan := func(required bool) (string, *apiError) {
		p, err := str(b, "plan", required, 32)
		if err == nil && p != "" && p != "partner_basic" && p != "partner_compliance" && p != "business" {
			return "", invalid("plan", "Choose one of: Partner Basic, Partner Compliance, Business.")
		}
		return p, err
	}
	if rest == "customers" {
		switch method {
		case "GET":
			return 200, data(sorted(a.customers, func(c *client.Customer) string { return c.Name })), nil
		case "POST":
			name, err := str(b, "name", true, 100)
			if err != nil {
				return 0, nil, err
			}
			p, err := plan(true)
			if err != nil {
				return 0, nil, err
			}
			setup := map[string]any{"agent": nil, "agent_token": nil, "entra_admin_consent_url": nil, "invited": nil, "skipped": []string{}}
			if t, _ := b["template"].(string); t != "" {
				asks, ok := a.Templates[t]
				if !ok {
					return 0, nil, invalid("template", "Unknown template.")
				}
				for _, f := range asks {
					if v, _ := b[f].(string); v == "" {
						return 0, nil, invalid(f, "The template needs "+f+".")
					}
				}
				setup["agent"], setup["agent_token"] = "agt_tpl", "cga_from_template"
			}
			if v, _ := b["contact_email"].(string); v != "" {
				setup["invited"] = v
			}
			id := a.nextID("ws_")
			a.customers[id] = &client.Customer{ID: id, Name: name, Slug: strings.ToLower(strings.ReplaceAll(name, " ", "-")), Plan: p}
			return 201, map[string]any{"data": a.customers[id], "setup": setup}, nil
		}
	}
	id, ok := strings.CutPrefix(rest, "customers/")
	if !ok {
		return 0, nil, notFound()
	}
	c := a.customers[id]
	if c == nil {
		return 0, nil, notFound()
	}
	switch method {
	case "GET":
		return 200, data(c), nil
	case "PATCH":
		if _, set := b["name"]; set {
			name, err := str(b, "name", true, 100)
			if err != nil {
				return 0, nil, err
			}
			c.Name = name
		}
		p, err := plan(false)
		if err != nil {
			return 0, nil, err
		}
		if p != "" {
			c.Plan = p
		}
		return 200, data(c), nil
	case "DELETE":
		delete(a.customers, id)
		return 204, nil, nil
	}
	return 0, nil, notFound()
}

// WasPublicAndLive says whether the app was ever reachable without a login.
func (a *API) WasPublicAndLive(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.publicLive[id]
}

// SetProtectedPathsOutside replaces an app's protected paths behind Terraform's back.
func (a *API) SetProtectedPathsOutside(appID string, list []client.ProtectedPath) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.protect[appID] = list
}

// ProtectedPathsFor returns the stored protected paths of an app.
func (a *API) ProtectedPathsFor(appID string) []client.ProtectedPath {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.protect[appID]
}

func (a *API) protectView(appID string) client.ProtectedPathsView {
	list := a.protect[appID]
	if list == nil {
		list = []client.ProtectedPath{}
	}
	raw, _ := json.Marshal(list)
	return client.ProtectedPathsView{AppID: appID, ProtectedPaths: list, Allowed: true, ETag: fmt.Sprintf(`"%x"`, sha256.Sum256(raw))}
}

// setProtected mirrors the API where Terraform could see it: ids, one entry per path, and check_from
// as other apps of the workspace.
func (a *API) setProtected(appID string, b map[string]any) (int, any, *apiError) {
	if a.ifMatch != "" && a.ifMatch != a.protectView(appID).ETag {
		return 0, nil, &apiError{status: 412, msg: "The protected paths changed since you read them. Read them again and retry."}
	}
	raw, _ := json.Marshal(b)
	var in struct {
		List []client.ProtectedPath `json:"protected_paths"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return 0, nil, invalid("protected_paths", "Protected paths must be a list.")
	}
	ids, seen := map[string]bool{}, map[string]bool{}
	for i := range in.List {
		e := &in.List[i]
		if e.ID == "" {
			a.protectSeq++
			e.ID = fmt.Sprintf("pp_%016d", a.protectSeq)
		}
		if ids[e.ID] {
			return 0, nil, invalid("protected_paths", "Id "+e.ID+" is used twice.")
		}
		ids[e.ID] = true
		for _, p := range e.Paths {
			if seen[p] {
				return 0, nil, invalid("protected_paths", p+" is in more than one entry.")
			}
			seen[p] = true
		}
		for _, from := range e.CheckFrom {
			if _, ok := a.apps[from]; !ok || from == appID {
				return 0, nil, invalid("protected_paths", "check_from takes the ids of other apps in this workspace.")
			}
		}
	}
	a.protect[appID] = in.List
	return 200, data(a.protectView(appID)), nil
}
