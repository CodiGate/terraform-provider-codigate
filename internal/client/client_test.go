package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDoSendsTokenAndDecodesErrors(t *testing.T) {
	var gotAuth, gotUA, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA, gotPath = r.Header.Get("Authorization"), r.Header.Get("User-Agent"), r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": "The hostname is taken.",
			"errors":  map[string][]string{"hostname": {"The hostname is taken."}, "agent": {"Unknown agent."}},
		})
	}))
	defer srv.Close()

	c := New(srv.URL+"/api/v1/", "cgt_x", "terraform-provider-codigate/test")
	_, err := c.App(context.Background(), "app 1/2")
	if gotAuth != "Bearer cgt_x" || gotUA != "terraform-provider-codigate/test" {
		t.Fatalf("headers: %q %q", gotAuth, gotUA)
	}
	if gotPath != "/api/v1/apps/app%201%2F2" {
		t.Fatalf("path not escaped: %s", gotPath)
	}
	var e *Error
	if !errors.As(err, &e) || e.Status != 422 || !IsValidation(err) || IsNotFound(err) {
		t.Fatalf("err = %v", err)
	}
	want := "codigate API: The hostname is taken. (HTTP 422)\n  agent: Unknown agent.\n  hostname: The hostname is taken."
	if err.Error() != want {
		t.Fatalf("message:\n%s\nwant:\n%s", err.Error(), want)
	}
}

func TestErrorWithoutBodyUsesStatusText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "t", "").Agent(context.Background(), "agt_1")
	if !IsNotFound(err) || !strings.Contains(err.Error(), "Not Found (HTTP 404)") {
		t.Fatalf("err = %v", err)
	}
}

func TestAppByHostname(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"app_1","hostname":"wiki.example.com"}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "t", "")
	a, err := c.AppByHostname(context.Background(), " Wiki.Example.com. ")
	if err != nil || a.ID != "app_1" {
		t.Fatalf("got %v, %v", a, err)
	}
	if _, err := c.AppByHostname(context.Background(), "other.example.com"); !IsNotFound(err) {
		t.Fatalf("missing app: %v", err)
	}
}

func TestPolicyIdpRules(t *testing.T) {
	var p Policy
	in := `{"everyone":false,"emails":[],"email_domains":[],"groups":[],"idp_rules":{"idp_a":{"everyone":true,"emails":[],"email_domains":[],"groups":[],"subjects":[]},"idp_m":{"everyone":false,"emails":[],"email_domains":[],"groups":["admin"],"subjects":["user:12"]}}}`
	if err := json.Unmarshal([]byte(in), &p); err != nil {
		t.Fatal(err)
	}
	if !p.IdpRules["idp_a"].Everyone || p.IdpRules["idp_m"].Subjects[0] != "user:12" {
		t.Fatalf("got %+v", p.IdpRules)
	}
	if err := json.Unmarshal([]byte(`{"idp_rules":[]}`), &p); err != nil || p.IdpRules != nil {
		t.Fatalf("empty array: %+v, %v", p.IdpRules, err)
	}
	out, _ := json.Marshal(Policy{IdpRules: IdpRules{"idp_m": {Groups: []string{"owner"}}}})
	if !strings.Contains(string(out), `"idp_rules":{"idp_m":{"groups":["owner"]}}`) {
		t.Fatalf("sent %s", out)
	}
}

func TestUnexpectedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html>`))
	}))
	defer srv.Close()
	_, err := New(srv.URL, "t", "").Workspace(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected response from GET /workspace") {
		t.Fatalf("err = %v", err)
	}
}

func TestSetCustomRulesSendsIfMatchAndReports412(t *testing.T) {
	var gotIfMatch string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIfMatch = r.Header.Get("If-Match")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPreconditionFailed)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "The custom rules changed since you read them."})
	}))
	defer srv.Close()

	c := New(srv.URL+"/api/v1", "cgt_x", "test")
	_, err := c.SetCustomRules(context.Background(), "app_1", nil, `"v1"`)
	if gotIfMatch != `"v1"` {
		t.Fatalf("If-Match = %q", gotIfMatch)
	}
	if rules, ok := gotBody["rules"].([]any); !ok || len(rules) != 0 {
		t.Fatalf("body = %v, want rules: []", gotBody)
	}
	if !IsPreconditionFailed(err) || IsValidation(err) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.SetCustomRules(context.Background(), "app_1", nil, ""); gotIfMatch != "" || err == nil {
		t.Fatalf("If-Match without etag = %q", gotIfMatch)
	}
}
