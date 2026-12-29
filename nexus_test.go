package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	nexusTestToken = "fw-secret-token-9f3a"

	nexusCodexAccountID = "acct-nexus-42"
	nexusCodexEmail     = "dev@example.test"
	nexusCodexUserID    = "user-7"
	nexusCodexUser      = "accounts/" + nexusCodexAccountID + "/users/" + nexusCodexUserID

	nexusClaudeAccountID = "acct-nexus-99"
	nexusClaudeEmail     = "ops@example.test"
	nexusClaudeUserID    = "user-8"
	nexusClaudeUser      = "accounts/" + nexusClaudeAccountID + "/users/" + nexusClaudeUserID
)

func nexusDefaultSecrets() []string {
	return []string{
		nexusTestToken,
		nexusCodexAccountID, nexusCodexEmail, nexusCodexUserID, nexusCodexUser,
		nexusClaudeAccountID, nexusClaudeEmail, nexusClaudeUserID, nexusClaudeUser,
	}
}

type nexusTestKey struct {
	BaseURL         string `json:"base-url,omitempty"`
	AuthIndex       string `json:"auth_index,omitempty"`
	LegacyAuthIndex string `json:"auth-index,omitempty"`
	APIKey          string `json:"api-key,omitempty"`
	Disabled        bool   `json:"disabled,omitempty"`
}

type nexusTestGroup struct {
	Name     string         `json:"name,omitempty"`
	BaseURL  string         `json:"base-url,omitempty"`
	Disabled bool           `json:"disabled"`
	Keys     []nexusTestKey `json:"keys"`
}

func nexusGroupsJSON(t *testing.T, groups ...nexusTestGroup) string {
	t.Helper()
	raw, err := json.Marshal(groups)
	if err != nil {
		t.Fatalf("marshal groups: %v", err)
	}
	return string(raw)
}

func nexusPlanBody(rollingUsed, monthlyUsed float64) string {
	return fmt.Sprintf(`{"rollingWindow":{"usedPercent":%v,"startTime":"2026-12-20T00:00:00Z","endTime":"2026-12-20T05:00:00Z"},`+
		`"monthly":{"usedPercent":%v,"startTime":"2026-12-01T00:00:00Z","endTime":"2027-01-01T00:00:00+01:00"}}`,
		rollingUsed, monthlyUsed)
}

func nexusAccountResponses(accountID, email, userID, planBody string) map[string]apiCallResponse {
	return map[string]apiCallResponse{
		"verify": {
			StatusCode: http.StatusOK,
			Body:       `{"token":"` + nexusTestToken + `"}`,
			Header: http.Header{
				"x-fireworks-account-id":      {"accounts/" + accountID},
				"x-fireworks-developer-email": {email},
				"x-debug-token":               {nexusTestToken},
			},
		},
		"users": {
			StatusCode: http.StatusOK,
			Body:       `{"users":[{"name":"accounts/` + accountID + `/users/` + userID + `"}]}`,
		},
		"plan": {StatusCode: http.StatusOK, Body: planBody},
	}
}

type nexusFixture struct {
	server *httptest.Server

	mu    sync.Mutex
	calls []apiCallRequest

	codexBody    string
	claudeBody   string
	codexStatus  int
	claudeStatus int

	files     string
	providers string

	// responses maps auth index -> step ("verify", "users", "plan") -> reply.
	responses map[string]map[string]apiCallResponse
}

func newNexusFixture(t *testing.T) *nexusFixture {
	t.Helper()
	f := &nexusFixture{
		codexBody: nexusGroupsJSON(t, nexusTestGroup{
			Name:    "responses@example.test",
			BaseURL: "https://api.fireworks.ai",
			Keys:    []nexusTestKey{{AuthIndex: "codex-idx", APIKey: nexusTestToken}},
		}),
		claudeBody: nexusGroupsJSON(t, nexusTestGroup{
			Name:    "messages@example.test",
			BaseURL: "https://api.fireworks.ai/v1",
			Keys:    []nexusTestKey{{AuthIndex: "claude-idx", APIKey: nexusTestToken}},
		}),
		files:     `{"files":[]}`,
		providers: `[]`,
		responses: map[string]map[string]apiCallResponse{
			"codex-idx":  nexusAccountResponses(nexusCodexAccountID, nexusCodexEmail, nexusCodexUserID, nexusPlanBody(10, 20)),
			"claude-idx": nexusAccountResponses(nexusClaudeAccountID, nexusClaudeEmail, nexusClaudeUserID, nexusPlanBody(30, 40)),
		},
	}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f
}

func nexusStatus(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}

func (f *nexusFixture) writeBody(w http.ResponseWriter, body string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(nexusStatus(status))
	_, _ = w.Write([]byte(body))
}

func (f *nexusFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /v8/management/credentials":
		f.writeBody(w, f.files, 0)
	case "GET /v8/management/config/routing/strategy":
		_, _ = fmt.Fprint(w, `"round-robin"`)
	case "GET /v8/management/config/api-keys/openai-compatibility":
		f.writeBody(w, f.providers, 0)
	case "GET /v8/management/config/api-keys/codex":
		f.writeBody(w, f.codexBody, f.codexStatus)
	case "GET /v8/management/config/api-keys/claude":
		f.writeBody(w, f.claudeBody, f.claudeStatus)
	case "POST /v8/management/requests/api-call":
		f.handleAPICall(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *nexusFixture) handleAPICall(w http.ResponseWriter, r *http.Request) {
	var req apiCallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()

	var resp apiCallResponse
	switch {
	case req.URL == fireworksNexusAPIBase+"/verifyApiKey":
		resp = f.stepResponse(req.AuthIndex, "verify")
	case strings.HasPrefix(req.URL, fireworksNexusAPIBase+"/v1/accounts/") && strings.Contains(req.URL, "/users?"):
		resp = f.stepResponse(req.AuthIndex, "users")
	case strings.HasPrefix(req.URL, fireworksNexusAPIBase+"/v1/accounts/") && strings.HasSuffix(req.URL, "/nexusPlanUsage"):
		resp = f.stepResponse(req.AuthIndex, "plan")
	case req.URL == openCodeGoQuotaURL:
		resp = apiCallResponse{StatusCode: http.StatusOK, Body: `{"usage":{"monthly":{"percent":10}}}`}
	case req.URL == "https://chatgpt.com/backend-api/wham/usage",
		req.URL == "https://api.anthropic.com/api/oauth/usage":
		resp = apiCallResponse{StatusCode: http.StatusUnauthorized}
	default:
		http.Error(w, "unexpected url", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *nexusFixture) stepResponse(authIndex, step string) apiCallResponse {
	if steps, ok := f.responses[authIndex]; ok {
		if resp, ok := steps[step]; ok {
			return resp
		}
	}
	return apiCallResponse{StatusCode: http.StatusNotFound, Body: "missing test response"}
}

func (f *nexusFixture) setStep(authIndex, step string, update func(*apiCallResponse)) {
	steps, ok := f.responses[authIndex]
	if !ok {
		steps = map[string]apiCallResponse{}
		f.responses[authIndex] = steps
	}
	resp := steps[step]
	update(&resp)
	steps[step] = resp
}

func (f *nexusFixture) apiCalls() []apiCallRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiCallRequest(nil), f.calls...)
}

func (f *nexusFixture) config(t *testing.T) pluginConfig {
	t.Helper()
	t.Setenv("TEST_NEXUS_MGMT_KEY", "nexus-test-management-key")
	cfg := defaultConfig()
	cfg.advanced.ManagementURL = f.server.URL + managementV8
	cfg.advanced.ManagementKeyEnv = "TEST_NEXUS_MGMT_KEY"
	return cfg
}

func (f *nexusFixture) buildUsage(t *testing.T) usageDocument {
	t.Helper()
	doc, err := buildUsage(context.Background(), f.config(t))
	if err != nil {
		t.Fatalf("buildUsage: %v", err)
	}
	return doc
}

func assertNoNexusSecrets(t *testing.T, text string) {
	t.Helper()
	for _, secret := range nexusDefaultSecrets() {
		if strings.Contains(text, secret) {
			t.Fatalf("output leaked %q: %s", secret, text)
		}
	}
}

func TestFireworksNexusIsAPIBase(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"https://api.fireworks.ai", true},
		{"https://api.fireworks.ai/", true},
		{"https://api.fireworks.ai/v1", true},
		{"https://API.FIREWORKS.AI/v1", true},
		{"https://api.fireworks.ai:443/v1", true},
		{"https://api.fireworks.ai.example.test", false},
		{"http://api.fireworks.ai", false},
		{"https://user@api.fireworks.ai", false},
		{"https://api.fireworks.ai:8443", false},
		{"https://api.fireworks.ai.evil.test", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := fireworksNexusIsAPIBase(tc.base); got != tc.want {
			t.Errorf("fireworksNexusIsAPIBase(%q) = %v, want %v", tc.base, got, tc.want)
		}
	}
}

func TestBuildUsageNativeKeyConnectionsListsEveryConnection(t *testing.T) {
	f := newNexusFixture(t)
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want two native key accounts", doc.Accounts)
	}
	if len(doc.Unsupported) != 0 {
		t.Fatalf("unsupported = %v, want none", doc.Unsupported)
	}

	codex, claude := doc.Accounts[0], doc.Accounts[1]
	wantCodexLabel := maskEmail("responses@example.test")
	wantClaudeLabel := maskEmail("messages@example.test")
	if codex.Provider != fireworksNexusProvider || codex.Account != wantCodexLabel || codex.Label != wantCodexLabel ||
		codex.AuthIndex != "codex-idx" || codex.Status != "active" || codex.Disabled || !codex.Supported || codex.Error != "" {
		t.Fatalf("codex account = %+v", codex)
	}
	if claude.Provider != fireworksNexusProvider || claude.Account != wantClaudeLabel || claude.Label != wantClaudeLabel ||
		claude.AuthIndex != "claude-idx" || claude.Status != "active" || claude.Disabled || !claude.Supported || claude.Error != "" {
		t.Fatalf("claude account = %+v", claude)
	}

	requireNexusGroups(t, codex.Groups, 0.9, 0.8)
	requireNexusGroups(t, claude.Groups, 0.7, 0.6)

	calls := f.apiCalls()
	if len(calls) != 6 {
		t.Fatalf("api calls = %d, want 6", len(calls))
	}
	wantURLs := []string{
		fireworksNexusAPIBase + "/verifyApiKey",
		fireworksNexusAPIBase + "/v1/accounts/" + nexusCodexAccountID + "/users?filter=email%3D%22dev%40example.test%22&pageSize=2",
		fireworksNexusAPIBase + "/v1/" + nexusCodexUser + "/nexusPlanUsage",
		fireworksNexusAPIBase + "/verifyApiKey",
		fireworksNexusAPIBase + "/v1/accounts/" + nexusClaudeAccountID + "/users?filter=email%3D%22ops%40example.test%22&pageSize=2",
		fireworksNexusAPIBase + "/v1/" + nexusClaudeUser + "/nexusPlanUsage",
	}
	wantIndexes := []string{"codex-idx", "codex-idx", "codex-idx", "claude-idx", "claude-idx", "claude-idx"}
	for i, call := range calls {
		if call.AuthIndex != wantIndexes[i] || call.Method != http.MethodGet || call.URL != wantURLs[i] {
			t.Fatalf("call[%d] = %+v, want auth %s URL %s", i, call, wantIndexes[i], wantURLs[i])
		}
		if call.Header["Authorization"] != "Bearer $TOKEN$" || call.Header["Accept"] != "application/json" ||
			call.Header["User-Agent"] != "pi-bridge/"+pluginVersion {
			t.Fatalf("call[%d] headers = %+v", i, call.Header)
		}
	}

	for _, index := range []string{"codex-idx", "claude-idx"} {
		if input, ok := doc.routing.inputs[index]; !ok || input.weight != 1 {
			t.Fatalf("routing input for %s = %+v, %v", index, input, ok)
		}
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	assertNoNexusSecrets(t, string(raw))
}

func requireNexusGroups(t *testing.T, groups []quotaGroup, rolling, monthly float64) {
	t.Helper()
	if len(groups) != 2 {
		t.Fatalf("groups = %+v, want two windows", groups)
	}
	if groups[0].ID != "rolling-window" || groups[0].Label != "5h Window" ||
		math.Abs(groups[0].RemainingFraction-rolling) > 1e-9 || groups[0].ResetTime != "2026-12-20T05:00:00Z" {
		t.Fatalf("rolling group = %+v", groups[0])
	}
	if groups[1].ID != "monthly" || groups[1].Label != "Monthly" ||
		math.Abs(groups[1].RemainingFraction-monthly) > 1e-9 || groups[1].ResetTime != "2026-12-31T23:00:00Z" {
		t.Fatalf("monthly group = %+v", groups[1])
	}
	for _, group := range groups {
		if len(group.Models) != 1 || group.Models[0].ID != group.ID ||
			group.Models[0].RemainingFraction != group.RemainingFraction || group.Models[0].ResetTime != group.ResetTime {
			t.Fatalf("group %s models do not mirror the window: %+v", group.ID, group.Models)
		}
	}
}

func TestBuildUsageNativeKeyConnectionFailureIsolated(t *testing.T) {
	f := newNexusFixture(t)
	f.setStep("claude-idx", "verify", func(resp *apiCallResponse) { resp.StatusCode = http.StatusUnauthorized })
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want two accounts", doc.Accounts)
	}
	if doc.Accounts[0].Error != "" || len(doc.Accounts[0].Groups) != 2 {
		t.Fatalf("codex account lost its quota: %+v", doc.Accounts[0])
	}
	if doc.Accounts[1].Error != "provider API failed: 401" || len(doc.Accounts[1].Groups) != 0 {
		t.Fatalf("claude account = %+v", doc.Accounts[1])
	}
	calls := f.apiCalls()
	if len(calls) != 4 {
		t.Fatalf("api calls = %d, want 4", len(calls))
	}
	if calls[3].AuthIndex != "claude-idx" {
		t.Fatalf("last call = %+v, want claude-idx", calls[3])
	}
	assertNoNexusSecrets(t, doc.Accounts[1].Error)
}

func TestBuildUsageNativeKeyConnectionsDisabled(t *testing.T) {
	t.Run("disabled group", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "responses@example.test", BaseURL: "https://api.fireworks.ai", Disabled: true,
			Keys: []nexusTestKey{{AuthIndex: "codex-idx"}},
		})
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 2 {
			t.Fatalf("accounts = %+v, want two accounts", doc.Accounts)
		}
		codex := doc.Accounts[0]
		if codex.Status != "disabled" || !codex.Disabled || !codex.Supported || codex.AuthIndex != "codex-idx" ||
			codex.Error != "" || codex.Groups == nil || len(codex.Groups) != 0 {
			t.Fatalf("disabled codex account = %+v", codex)
		}
		if doc.Accounts[1].Error != "" || len(doc.Accounts[1].Groups) != 2 {
			t.Fatalf("claude account = %+v", doc.Accounts[1])
		}
		calls := f.apiCalls()
		if len(calls) != 3 {
			t.Fatalf("api calls = %d, want 3", len(calls))
		}
		for _, call := range calls {
			if call.AuthIndex != "claude-idx" {
				t.Fatalf("call = %+v, want claude-idx", call)
			}
		}
	})

	t.Run("disabled key", func(t *testing.T) {
		f := newNexusFixture(t)
		f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "messages@example.test", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "claude-idx", Disabled: true}},
		})
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 2 {
			t.Fatalf("accounts = %+v, want two accounts", doc.Accounts)
		}
		claude := doc.Accounts[1]
		if claude.Status != "disabled" || !claude.Disabled || claude.Error != "" || len(claude.Groups) != 0 {
			t.Fatalf("disabled claude account = %+v", claude)
		}
		calls := f.apiCalls()
		if len(calls) != 3 {
			t.Fatalf("api calls = %d, want 3", len(calls))
		}
		for _, call := range calls {
			if call.AuthIndex != "codex-idx" {
				t.Fatalf("call = %+v, want codex-idx", call)
			}
		}
	})

	t.Run("all disabled", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "responses@example.test", BaseURL: "https://api.fireworks.ai", Disabled: true,
			Keys: []nexusTestKey{{AuthIndex: "codex-idx"}},
		})
		f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "messages@example.test", BaseURL: "https://api.fireworks.ai", Disabled: true,
			Keys: []nexusTestKey{{AuthIndex: "claude-idx"}},
		})
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 2 {
			t.Fatalf("accounts = %+v, want two disabled accounts", doc.Accounts)
		}
		for _, account := range doc.Accounts {
			if account.Status != "disabled" || !account.Disabled || len(account.Groups) != 0 {
				t.Fatalf("account = %+v, want disabled", account)
			}
		}
		if got := len(f.apiCalls()); got != 0 {
			t.Fatalf("api calls = %d, want 0", got)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"groups":null`) {
			t.Fatalf("disabled accounts have null groups: %s", raw)
		}
	})
}

func TestBuildUsageNativeKeyGroupMultipleKeys(t *testing.T) {
	f := newNexusFixture(t)
	f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
		Name: "shared@example.test", BaseURL: "https://api.fireworks.ai",
		Keys: []nexusTestKey{{AuthIndex: "k1"}, {AuthIndex: "k2"}},
	})
	f.claudeBody = `[]`
	f.responses["k1"] = nexusAccountResponses("acct-k1", "k1@example.test", "u1", nexusPlanBody(10, 20))
	f.responses["k2"] = nexusAccountResponses("acct-k2", "k2@example.test", "u2", nexusPlanBody(30, 40))

	doc := f.buildUsage(t)
	if len(doc.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want two accounts", doc.Accounts)
	}
	wantLabel := maskEmail("shared@example.test")
	if doc.Accounts[0].Label != wantLabel+"#1" || doc.Accounts[0].AuthIndex != "k1" {
		t.Fatalf("account[0] = %+v", doc.Accounts[0])
	}
	if doc.Accounts[1].Label != wantLabel+"#2" || doc.Accounts[1].AuthIndex != "k2" {
		t.Fatalf("account[1] = %+v", doc.Accounts[1])
	}
	requireNexusGroups(t, doc.Accounts[0].Groups, 0.9, 0.8)
	requireNexusGroups(t, doc.Accounts[1].Groups, 0.7, 0.6)
	if got := len(f.apiCalls()); got != 6 {
		t.Fatalf("api calls = %d, want 6", got)
	}
}

func TestBuildUsageNativeKeyUnnamedGroupUsesProviderName(t *testing.T) {
	f := newNexusFixture(t)
	f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
		BaseURL: "https://api.fireworks.ai",
		Keys:    []nexusTestKey{{AuthIndex: "codex-idx"}},
	})
	f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
		BaseURL: "https://api.anthropic.com",
		Keys:    []nexusTestKey{{AuthIndex: "other-claude"}},
	})
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want two accounts", doc.Accounts)
	}
	if doc.Accounts[0].Provider != fireworksNexusProvider || doc.Accounts[0].Label != fireworksNexusProvider {
		t.Fatalf("unnamed Nexus account = %+v", doc.Accounts[0])
	}
	if doc.Accounts[1].Provider != "claude-api-key" || doc.Accounts[1].Label != "claude-api-key" {
		t.Fatalf("unnamed unsupported account = %+v", doc.Accounts[1])
	}
}

func TestBuildUsageNativeKeyNonNexusUnsupported(t *testing.T) {
	f := newNexusFixture(t)
	f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
		Name: "responses-other@example.test", BaseURL: "https://api.openai.com/v1",
		Keys: []nexusTestKey{{AuthIndex: "other-codex"}},
	})
	f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
		Name: "messages-other@example.test", BaseURL: "https://api.anthropic.com",
		Keys: []nexusTestKey{{AuthIndex: "other-claude"}},
	})

	doc := f.buildUsage(t)
	if len(doc.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want two unsupported accounts", doc.Accounts)
	}
	codex, claude := doc.Accounts[0], doc.Accounts[1]
	if codex.Provider != "codex-api-key" || codex.Provider == "codex" || codex.Supported ||
		codex.Status != "active" || codex.Disabled || codex.Error != "" || len(codex.Groups) != 0 ||
		codex.AuthIndex != "other-codex" || codex.Label != maskEmail("responses-other@example.test") {
		t.Fatalf("unsupported codex account = %+v", codex)
	}
	if claude.Provider != "claude-api-key" || claude.Provider == "claude" || claude.Supported ||
		claude.Status != "active" || claude.Disabled || claude.Error != "" || len(claude.Groups) != 0 ||
		claude.AuthIndex != "other-claude" || claude.Label != maskEmail("messages-other@example.test") {
		t.Fatalf("unsupported claude account = %+v", claude)
	}
	if got := len(f.apiCalls()); got != 0 {
		t.Fatalf("api calls = %d, want 0", got)
	}
	if len(doc.Unsupported) != 2 || doc.Unsupported[0] != "claude-api-key" || doc.Unsupported[1] != "codex-api-key" {
		t.Fatalf("unsupportedProviders = %v, want [claude-api-key codex-api-key]", doc.Unsupported)
	}
}

func TestBuildUsageNativeKeyBaseURLRules(t *testing.T) {
	f := newNexusFixture(t)
	f.codexBody = nexusGroupsJSON(t,
		nexusTestGroup{Name: "example", BaseURL: "https://api.fireworks.ai.example.test",
			Keys: []nexusTestKey{{AuthIndex: "a"}}},
		nexusTestGroup{Name: "http", BaseURL: "http://api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "b"}}},
		nexusTestGroup{Name: "userinfo", BaseURL: "https://user@api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "c"}}},
		nexusTestGroup{Name: "port", BaseURL: "https://api.fireworks.ai:8443",
			Keys: []nexusTestKey{{AuthIndex: "d"}}},
		nexusTestGroup{Name: "override-in", BaseURL: "https://api.openai.com/v1",
			Keys: []nexusTestKey{{BaseURL: "https://api.fireworks.ai", AuthIndex: "override-in"}}},
		nexusTestGroup{Name: "override-out", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{BaseURL: "https://api.openai.com/v1", AuthIndex: "override-out"}}},
	)
	f.claudeBody = `[]`
	f.responses["override-in"] = nexusAccountResponses("acct-override", "override@example.test", "u-override", nexusPlanBody(10, 20))

	doc := f.buildUsage(t)
	if len(doc.Accounts) != 6 {
		t.Fatalf("accounts = %+v, want six accounts", doc.Accounts)
	}
	for _, i := range []int{0, 1, 2, 3, 5} {
		if doc.Accounts[i].Supported || doc.Accounts[i].Provider != "codex-api-key" {
			t.Fatalf("account[%d] = %+v, want unsupported codex-api-key", i, doc.Accounts[i])
		}
	}
	if doc.Accounts[4].Provider != fireworksNexusProvider || !doc.Accounts[4].Supported {
		t.Fatalf("override-in account = %+v, want Nexus", doc.Accounts[4])
	}
	if got := len(f.apiCalls()); got != 3 {
		t.Fatalf("api calls = %d, want 3", got)
	}
}

func TestBuildUsageNativeKeysDoNotChangeOtherAccounts(t *testing.T) {
	files := `{"files":[` +
		`{"auth_index":"login-codex","provider":"codex","label":"Login Codex","email":"login-codex@example.test"},` +
		`{"auth_index":"login-claude","provider":"claude","label":"Login Claude","email":"login-claude@example.test"},` +
		`{"auth_index":"mystery-idx","provider":"mystery","label":"Mystery"}` +
		`]}`

	baseline := newNexusFixture(t)
	baseline.files = files
	baseline.codexBody = `[]`
	baseline.claudeBody = `[]`
	baselineDoc := baseline.buildUsage(t)

	full := newNexusFixture(t)
	full.files = files
	fullDoc := full.buildUsage(t)

	if len(baselineDoc.Accounts) != 3 {
		t.Fatalf("baseline accounts = %+v, want three", baselineDoc.Accounts)
	}
	if len(fullDoc.Accounts) != 5 {
		t.Fatalf("full accounts = %+v, want five", fullDoc.Accounts)
	}
	if fullDoc.Accounts[0].Provider != "codex" || fullDoc.Accounts[1].Provider != "claude" || fullDoc.Accounts[2].Provider != "mystery" {
		t.Fatalf("credential accounts changed: %+v", fullDoc.Accounts[:3])
	}
	if fullDoc.Accounts[3].Provider != fireworksNexusProvider || fullDoc.Accounts[4].Provider != fireworksNexusProvider {
		t.Fatalf("native accounts missing at end: %+v", fullDoc.Accounts)
	}

	baselineJSON, err := json.Marshal(baselineDoc.Accounts)
	if err != nil {
		t.Fatal(err)
	}
	fullPrefixJSON, err := json.Marshal(fullDoc.Accounts[:len(baselineDoc.Accounts)])
	if err != nil {
		t.Fatal(err)
	}
	if string(baselineJSON) != string(fullPrefixJSON) {
		t.Fatalf("other accounts changed:\n baseline: %s\n     full: %s", baselineJSON, fullPrefixJSON)
	}
}

func TestBuildUsageNativeKeyDuplicateAuthIndex(t *testing.T) {
	t.Run("across codex and claude", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "responses@example.test", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "dup-idx"}},
		})
		f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "messages@example.test", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "dup-idx"}},
		})
		f.responses["dup-idx"] = nexusAccountResponses("acct-dup", "dup@example.test", "u-dup", nexusPlanBody(10, 20))
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "dup-idx" {
			t.Fatalf("accounts = %+v, want one deduplicated account", doc.Accounts)
		}
		if got := len(f.apiCalls()); got != 3 {
			t.Fatalf("api calls = %d, want 3", got)
		}
	})

	t.Run("credential file already lists the auth index", func(t *testing.T) {
		f := newNexusFixture(t)
		f.files = `{"files":[{"auth_index":"dup-idx","provider":"mystery","label":"Mystery"}]}`
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "responses@example.test", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{AuthIndex: "dup-idx"}},
		})
		f.claudeBody = `[]`
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].Provider != "mystery" || doc.Accounts[0].AuthIndex != "dup-idx" {
			t.Fatalf("accounts = %+v, want only the credential account", doc.Accounts)
		}
		if got := len(f.apiCalls()); got != 0 {
			t.Fatalf("api calls = %d, want 0", got)
		}
	})
}

func TestBuildUsageNativeKeyListFailures(t *testing.T) {
	t.Run("codex list 404 keeps claude", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexStatus = http.StatusNotFound
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "claude-idx" {
			t.Fatalf("accounts = %+v, want claude connection", doc.Accounts)
		}
	})
	t.Run("both lists 404", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexStatus = http.StatusNotFound
		f.claudeStatus = http.StatusNotFound
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 0 {
			t.Fatalf("accounts = %+v, want none", doc.Accounts)
		}
		if got := len(f.apiCalls()); got != 0 {
			t.Fatalf("api calls = %d, want 0", got)
		}
	})
}

func TestBuildUsageNativeKeysAfterOpenCodeGo(t *testing.T) {
	f := newNexusFixture(t)
	f.files = `{"files":[{"auth_index":"mystery-idx","provider":"mystery","label":"Mystery"}]}`
	f.providers = `[{"name":"opencode-go","base-url":"https://opencode.ai/zen/go/v1","keys":[{"auth_index":"ocgo-idx"}]}]`
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 4 {
		t.Fatalf("accounts = %+v, want mystery, opencode-go and two native accounts", doc.Accounts)
	}
	if doc.Accounts[0].Provider != "mystery" || doc.Accounts[1].Provider != openCodeGoProvider ||
		doc.Accounts[2].AuthIndex != "codex-idx" || doc.Accounts[3].AuthIndex != "claude-idx" {
		t.Fatalf("account order = %+v", doc.Accounts)
	}
}

func TestFireworksNexusWindowDecoding(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantIDs    []string
		wantRem    []float64
		wantResets []string
		wantNoRead bool
		wantErr    bool
	}{
		{
			name:       "both windows with fractions and times",
			body:       nexusPlanBody(28.5, 12.25),
			wantIDs:    []string{"rolling-window", "monthly"},
			wantRem:    []float64{0.715, 0.8775},
			wantResets: []string{"2026-12-20T05:00:00Z", "2026-12-31T23:00:00Z"},
		},
		{
			name:       "rolling null",
			body:       `{"rollingWindow":null,"monthly":{"usedPercent":10,"endTime":"2027-01-01T00:00:00Z"}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.9},
			wantResets: []string{"2027-01-01T00:00:00Z"},
		},
		{
			name:       "rolling absent",
			body:       `{"monthly":{"usedPercent":10}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.9},
			wantResets: []string{""},
		},
		{
			name:       "rolling malformed",
			body:       `{"rollingWindow":"bad","monthly":{"usedPercent":10}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.9},
			wantResets: []string{""},
		},
		{
			name:       "rolling string percent",
			body:       `{"rollingWindow":{"usedPercent":"10"},"monthly":{"usedPercent":10}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.9},
			wantResets: []string{""},
		},
		{
			name:       "rolling invalid end time",
			body:       `{"rollingWindow":{"usedPercent":10,"endTime":"not-time"},"monthly":{"usedPercent":10}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.9},
			wantResets: []string{""},
		},
		{
			name:       "monthly null percent",
			body:       `{"rollingWindow":{"usedPercent":20},"monthly":{"usedPercent":null}}`,
			wantIDs:    []string{"rolling-window"},
			wantRem:    []float64{0.8},
			wantResets: []string{""},
		},
		{
			name:       "monthly missing percent",
			body:       `{"rollingWindow":{"usedPercent":20},"monthly":{}}`,
			wantIDs:    []string{"rolling-window"},
			wantRem:    []float64{0.8},
			wantResets: []string{""},
		},
		{
			name:       "negative percent",
			body:       `{"rollingWindow":{"usedPercent":-1},"monthly":{"usedPercent":5}}`,
			wantIDs:    []string{"monthly"},
			wantRem:    []float64{0.95},
			wantResets: []string{""},
		},
		{
			name:       "used zero",
			body:       `{"rollingWindow":{"usedPercent":0},"monthly":{"usedPercent":0}}`,
			wantIDs:    []string{"rolling-window", "monthly"},
			wantRem:    []float64{1, 1},
			wantResets: []string{"", ""},
		},
		{
			name:       "used one hundred",
			body:       `{"rollingWindow":{"usedPercent":100},"monthly":{"usedPercent":100}}`,
			wantIDs:    []string{"rolling-window", "monthly"},
			wantRem:    []float64{0, 0},
			wantResets: []string{"", ""},
		},
		{
			name:       "used over one hundred",
			body:       `{"rollingWindow":{"usedPercent":130},"monthly":{"usedPercent":100.5}}`,
			wantIDs:    []string{"rolling-window", "monthly"},
			wantRem:    []float64{0, 0},
			wantResets: []string{"", ""},
		},
		{
			name:       "no windows",
			body:       `{}`,
			wantNoRead: true,
		},
		{
			name:       "both windows invalid",
			body:       `{"rollingWindow":{"usedPercent":"x"},"monthly":{"usedPercent":null}}`,
			wantNoRead: true,
		},
		{
			name:    "bad top-level JSON",
			body:    `{"rollingWindow":`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNexusFixture(t)
			f.setStep("codex-idx", "plan", func(resp *apiCallResponse) { resp.Body = tc.body })
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
			if tc.wantErr || tc.wantNoRead {
				if err == nil {
					t.Fatalf("expected error, got groups %+v", groups)
				}
				if tc.wantNoRead {
					var noRead noQuotaReading
					if !errors.As(err, &noRead) {
						t.Fatalf("error = %v, want noQuotaReading", err)
					}
				} else if err.Error() != "invalid Fireworks Nexus plan usage response" {
					t.Fatalf("error = %q", err)
				}
				assertNoNexusSecrets(t, err.Error())
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(groups) != len(tc.wantIDs) {
				t.Fatalf("groups = %+v, want ids %v", groups, tc.wantIDs)
			}
			for i, group := range groups {
				if group.ID != tc.wantIDs[i] || math.Abs(group.RemainingFraction-tc.wantRem[i]) > 1e-9 ||
					group.ResetTime != tc.wantResets[i] {
					t.Fatalf("group[%d] = %+v, want id=%s rem=%v reset=%q",
						i, group, tc.wantIDs[i], tc.wantRem[i], tc.wantResets[i])
				}
			}
		})
	}
}

func TestFireworksNexusProviderFailures(t *testing.T) {
	cases := []struct {
		name      string
		step      string
		wantCalls int
	}{
		{"verify", "verify", 1},
		{"users", "users", 2},
		{"plan usage", "plan", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNexusFixture(t)
			f.setStep("codex-idx", tc.step, func(resp *apiCallResponse) { resp.StatusCode = http.StatusUnauthorized })
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuotaForTest(t, cfg, "codex-idx")
			if err == nil || err.Error() != "provider API failed: 401" {
				t.Fatalf("error = %v, want provider API failed: 401", err)
			}
			if len(groups) != 0 {
				t.Fatalf("groups = %+v, want none", groups)
			}
			if got := len(f.apiCalls()); got != tc.wantCalls {
				t.Fatalf("api calls = %d, want %d", got, tc.wantCalls)
			}
			assertNoNexusSecrets(t, err.Error())
		})
	}
}

func TestFireworksNexusLookupErrors(t *testing.T) {
	cases := []struct {
		name      string
		step      string
		body      string
		wantErr   string
		wantCalls int
	}{
		{
			name:      "zero users",
			step:      "users",
			body:      `{"users":[]}`,
			wantErr:   "Fireworks Nexus user lookup failed",
			wantCalls: 2,
		},
		{
			name:      "two users",
			step:      "users",
			body:      `{"users":[{"name":"accounts/a/users/one"},{"name":"accounts/a/users/two"}]}`,
			wantErr:   "Fireworks Nexus user lookup failed",
			wantCalls: 2,
		},
		{
			name:      "bad JSON users",
			step:      "users",
			body:      `{"users":[`,
			wantErr:   "invalid Fireworks Nexus users response",
			wantCalls: 2,
		},
		{
			name:      "bad JSON plan",
			step:      "plan",
			body:      `{"rollingWindow":`,
			wantErr:   "invalid Fireworks Nexus plan usage response",
			wantCalls: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNexusFixture(t)
			f.setStep("codex-idx", tc.step, func(resp *apiCallResponse) { resp.Body = tc.body })
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if len(groups) != 0 {
				t.Fatalf("groups = %+v, want none", groups)
			}
			if got := len(f.apiCalls()); got != tc.wantCalls {
				t.Fatalf("api calls = %d, want %d", got, tc.wantCalls)
			}
			assertNoNexusSecrets(t, err.Error())
		})
	}
}

func TestFireworksNexusBadUserName(t *testing.T) {
	names := []string{
		"accounts/../users/" + nexusCodexUserID,
		"accounts/./users/" + nexusCodexUserID,
		"accounts/" + nexusCodexAccountID + "/users/..",
		"accounts/" + nexusCodexAccountID + "/other/" + nexusCodexUserID,
		"accounts/" + nexusCodexAccountID + "/users/" + nexusCodexUserID + " extra",
		"accounts/" + nexusCodexAccountID + "/users/" + nexusCodexUserID + "?x",
		"accounts/" + nexusCodexAccountID + "/users/" + nexusCodexUserID + "%2F",
		"accounts/" + nexusCodexAccountID + "/users/" + nexusCodexUserID + "/extra",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			f := newNexusFixture(t)
			raw, err := json.Marshal(map[string]any{
				"users": []map[string]string{{"name": name}},
			})
			if err != nil {
				t.Fatal(err)
			}
			f.setStep("codex-idx", "users", func(resp *apiCallResponse) { resp.Body = string(raw) })
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
			if err == nil || err.Error() != "invalid Fireworks Nexus user name" {
				t.Fatalf("error = %v, want invalid Fireworks Nexus user name", err)
			}
			if len(groups) != 0 {
				t.Fatalf("groups = %+v, want none", groups)
			}
			if got := len(f.apiCalls()); got != 2 {
				t.Fatalf("api calls = %d, want 2", got)
			}
			if strings.Contains(err.Error(), name) {
				t.Fatalf("error leaked the user name: %q", err)
			}
		})
	}
}

func TestFireworksNexusBadEmail(t *testing.T) {
	emails := []string{
		`bad"email@example.test`,
		`bad\email@example.test`,
	}
	for _, email := range emails {
		t.Run(email, func(t *testing.T) {
			f := newNexusFixture(t)
			f.setStep("codex-idx", "verify", func(resp *apiCallResponse) {
				resp.Header = http.Header{
					"x-fireworks-account-id":      {"accounts/" + nexusCodexAccountID},
					"x-fireworks-developer-email": {email},
				}
			})
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
			if err == nil || err.Error() != "invalid Fireworks Nexus account metadata" {
				t.Fatalf("error = %v, want invalid Fireworks Nexus account metadata", err)
			}
			if len(groups) != 0 {
				t.Fatalf("groups = %+v, want none", groups)
			}
			if got := len(f.apiCalls()); got != 1 {
				t.Fatalf("api calls = %d, want 1", got)
			}
			if strings.Contains(err.Error(), email) {
				t.Fatalf("error leaked the email: %q", err)
			}
		})
	}
}

func TestFireworksNexusContractV1AndV2(t *testing.T) {
	f := newNexusFixture(t)
	doc := f.buildUsage(t)
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}

	v1 := shapeForContract(encoded, contractV1, authenticatedClient{KeyHint: "sk-test"}, time.Now(), time.Minute, usageExtras{})
	if string(v1) != string(encoded) {
		t.Fatalf("v1 output changed:\n got %s\nwant %s", v1, encoded)
	}
	v2 := shapeForContract(encoded, contractLatest, authenticatedClient{KeyHint: "sk-test"}, time.Now(), time.Minute, usageExtras{})

	for name, raw := range map[string][]byte{"v1": v1, "v2": v2} {
		var shaped usageDocument
		if err := json.Unmarshal(raw, &shaped); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
		if len(shaped.Accounts) != 2 {
			t.Fatalf("%s accounts = %+v", name, shaped.Accounts)
		}
		for _, account := range shaped.Accounts {
			if account.Provider != fireworksNexusProvider || len(account.Groups) != 2 {
				t.Fatalf("%s account = %+v", name, account)
			}
		}
		assertNoNexusSecrets(t, string(raw))
	}

	var v2Doc usageDocument
	if err := json.Unmarshal(v2, &v2Doc); err != nil {
		t.Fatalf("v2 decode: %v", err)
	}
	if v2Doc.Client == nil || v2Doc.Cache == nil {
		t.Fatalf("v2 missing client or cache sections: %+v", v2Doc)
	}
}

func TestFireworksNexusDoesNotLeakIdentifiersOnErrors(t *testing.T) {
	f := newNexusFixture(t)
	f.setStep("codex-idx", "verify", func(resp *apiCallResponse) {
		resp.StatusCode = http.StatusUnauthorized
		resp.Body = `{"token":"` + nexusTestToken + `","email":"` + nexusCodexEmail + `"}`
	})
	cfg := f.config(t)
	_, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
	if err == nil {
		t.Fatal("expected an error")
	}
	assertNoNexusSecrets(t, err.Error())

	f = newNexusFixture(t)
	f.setStep("codex-idx", "users", func(resp *apiCallResponse) { resp.Body = `{"users":[]}` })
	cfg = f.config(t)
	_, err = fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
	if err == nil {
		t.Fatal("expected an error")
	}
	assertNoNexusSecrets(t, err.Error())
}

func fetchFireworksNexusQuotaForTest(t *testing.T, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	t.Helper()
	return fetchFireworksNexusQuota(context.Background(), cfg, authIndex)
}
