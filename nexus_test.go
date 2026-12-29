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
	nexusTestToken     = "fw-secret-token-9f3a"
	nexusTestAccountID = "acct-nexus-42"
	nexusTestEmail     = "dev@example.test"
	nexusTestUserID    = "user-7"
	nexusTestUser      = "accounts/" + nexusTestAccountID + "/users/" + nexusTestUserID
)

const (
	nexusTestUsersBody = `{"users":[{"name":"` + nexusTestUser + `"}]}`
	nexusTestPlanBody  = `{"rollingWindow":{"usedPercent":28.5,"startTime":"2026-12-20T00:00:00Z","endTime":"2026-12-20T05:00:00Z"},` +
		`"monthly":{"usedPercent":12.25,"startTime":"2026-12-01T00:00:00Z","endTime":"2027-01-01T00:00:00+01:00"}}`
)

type nexusTestKey struct {
	BaseURL         string `json:"base-url,omitempty"`
	AuthIndex       string `json:"auth_index,omitempty"`
	LegacyAuthIndex string `json:"auth-index,omitempty"`
	APIKey          string `json:"api-key,omitempty"`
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

type nexusFixture struct {
	server *httptest.Server

	mu    sync.Mutex
	calls []apiCallRequest

	codexBody    string
	claudeBody   string
	codexStatus  int
	claudeStatus int

	verifyStatus int
	verifyHeader http.Header
	verifyBody   string

	usersStatus int
	usersBody   string

	planStatus int
	planBody   string

	files     string
	providers string
}

func newNexusFixture(t *testing.T) *nexusFixture {
	t.Helper()
	f := &nexusFixture{
		codexBody: nexusGroupsJSON(t,
			nexusTestGroup{
				Name:    "other",
				BaseURL: "https://api.openai.com/v1",
				Keys:    []nexusTestKey{{AuthIndex: "other-idx", APIKey: nexusTestToken}},
			},
			nexusTestGroup{
				Name:    "codex-nexus",
				BaseURL: "https://api.fireworks.ai",
				Keys:    []nexusTestKey{{AuthIndex: "codex-idx", APIKey: nexusTestToken}},
			},
		),
		claudeBody: nexusGroupsJSON(t, nexusTestGroup{
			Name:    "claude-nexus",
			BaseURL: "https://api.fireworks.ai/v1",
			Keys:    []nexusTestKey{{AuthIndex: "claude-idx", APIKey: nexusTestToken}},
		}),
		files:      `{"files":[]}`,
		providers:  `[]`,
		verifyBody: `{"token":"` + nexusTestToken + `"}`,
		verifyHeader: http.Header{
			"x-fireworks-account-id":      {"accounts/" + nexusTestAccountID},
			"x-fireworks-developer-email": {nexusTestEmail},
			"x-debug-token":               {nexusTestToken},
		},
		usersBody: nexusTestUsersBody,
		planBody:  nexusTestPlanBody,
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
		resp = apiCallResponse{StatusCode: nexusStatus(f.verifyStatus), Body: f.verifyBody, Header: f.verifyHeader}
	case strings.HasPrefix(req.URL, fireworksNexusAPIBase+"/v1/accounts/") && strings.Contains(req.URL, "/users?"):
		resp = apiCallResponse{StatusCode: nexusStatus(f.usersStatus), Body: f.usersBody}
	case strings.HasPrefix(req.URL, fireworksNexusAPIBase+"/v1/accounts/") && strings.HasSuffix(req.URL, "/nexusPlanUsage"):
		resp = apiCallResponse{StatusCode: nexusStatus(f.planStatus), Body: f.planBody}
	case req.URL == openCodeGoQuotaURL:
		resp = apiCallResponse{StatusCode: http.StatusOK, Body: `{"usage":{"monthly":{"percent":10}}}`}
	default:
		http.Error(w, "unexpected url", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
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
	for _, secret := range []string{nexusTestToken, nexusTestAccountID, nexusTestEmail, nexusTestUser, nexusTestUserID} {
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

func TestBuildUsageFireworksNexusReportsSubscriptionOnce(t *testing.T) {
	f := newNexusFixture(t)
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 1 {
		t.Fatalf("accounts = %+v, want one Fireworks Nexus account", doc.Accounts)
	}
	account := doc.Accounts[0]
	if account.Provider != fireworksNexusProvider || account.Account != fireworksNexusProvider ||
		account.Label != fireworksNexusProvider || account.AuthIndex != "codex-idx" ||
		account.Status != "active" || account.Disabled || !account.Supported || account.Error != "" {
		t.Fatalf("unexpected account: %+v", account)
	}
	if len(account.Groups) != 2 {
		t.Fatalf("groups = %+v, want two windows", account.Groups)
	}
	rolling, monthly := account.Groups[0], account.Groups[1]
	if rolling.ID != "rolling-window" || rolling.Label != "5h Window" ||
		math.Abs(rolling.RemainingFraction-0.715) > 1e-9 || rolling.ResetTime != "2026-12-20T05:00:00Z" {
		t.Fatalf("rolling group = %+v", rolling)
	}
	if monthly.ID != "monthly" || monthly.Label != "Monthly" ||
		math.Abs(monthly.RemainingFraction-0.8775) > 1e-9 || monthly.ResetTime != "2026-12-31T23:00:00Z" {
		t.Fatalf("monthly group = %+v", monthly)
	}
	for _, group := range account.Groups {
		if len(group.Models) != 1 || group.Models[0].ID != group.ID ||
			group.Models[0].RemainingFraction != group.RemainingFraction || group.Models[0].ResetTime != group.ResetTime {
			t.Fatalf("group %s models do not mirror the window: %+v", group.ID, group.Models)
		}
	}
	if input, ok := doc.routing.inputs["codex-idx"]; !ok || input.weight != 1 {
		t.Fatalf("routing input for codex-idx = %+v, %v", input, ok)
	}

	calls := f.apiCalls()
	if len(calls) != 3 {
		t.Fatalf("api calls = %d, want 3", len(calls))
	}
	wantURLs := []string{
		fireworksNexusAPIBase + "/verifyApiKey",
		fireworksNexusAPIBase + "/v1/accounts/" + nexusTestAccountID + "/users?filter=email%3D%22dev%40example.test%22&pageSize=2",
		fireworksNexusAPIBase + "/v1/" + nexusTestUser + "/nexusPlanUsage",
	}
	for i, call := range calls {
		if call.AuthIndex != "codex-idx" || call.Method != http.MethodGet || call.URL != wantURLs[i] {
			t.Fatalf("call[%d] = %+v, want URL %s", i, call, wantURLs[i])
		}
		if call.Header["Authorization"] != "Bearer $TOKEN$" || call.Header["Accept"] != "application/json" ||
			call.Header["User-Agent"] != "pi-bridge/"+pluginVersion {
			t.Fatalf("call[%d] headers = %+v", i, call.Header)
		}
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	assertNoNexusSecrets(t, string(raw))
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
			body:       nexusTestPlanBody,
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
			f.planBody = tc.body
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
		configure func(*nexusFixture)
		wantCalls int
	}{
		{"verify", func(f *nexusFixture) { f.verifyStatus = http.StatusUnauthorized }, 1},
		{"users", func(f *nexusFixture) { f.usersStatus = http.StatusUnauthorized }, 2},
		{"plan usage", func(f *nexusFixture) { f.planStatus = http.StatusUnauthorized }, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNexusFixture(t)
			tc.configure(f)
			cfg := f.config(t)
			groups, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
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
		configure func(*nexusFixture)
		wantErr   string
		wantCalls int
	}{
		{
			name:      "zero users",
			configure: func(f *nexusFixture) { f.usersBody = `{"users":[]}` },
			wantErr:   "Fireworks Nexus user lookup failed",
			wantCalls: 2,
		},
		{
			name: "two users",
			configure: func(f *nexusFixture) {
				f.usersBody = `{"users":[{"name":"accounts/a/users/one"},{"name":"accounts/a/users/two"}]}`
			},
			wantErr:   "Fireworks Nexus user lookup failed",
			wantCalls: 2,
		},
		{
			name:      "bad JSON users",
			configure: func(f *nexusFixture) { f.usersBody = `{"users":[` },
			wantErr:   "invalid Fireworks Nexus users response",
			wantCalls: 2,
		},
		{
			name:      "bad JSON plan",
			configure: func(f *nexusFixture) { f.planBody = `{"rollingWindow":` },
			wantErr:   "invalid Fireworks Nexus plan usage response",
			wantCalls: 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNexusFixture(t)
			tc.configure(f)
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
		"accounts/../users/" + nexusTestUserID,
		"accounts/./users/" + nexusTestUserID,
		"accounts/" + nexusTestAccountID + "/users/..",
		"accounts/" + nexusTestAccountID + "/other/" + nexusTestUserID,
		"accounts/" + nexusTestAccountID + "/users/" + nexusTestUserID + " extra",
		"accounts/" + nexusTestAccountID + "/users/" + nexusTestUserID + "?x",
		"accounts/" + nexusTestAccountID + "/users/" + nexusTestUserID + "%2F",
		"accounts/" + nexusTestAccountID + "/users/" + nexusTestUserID + "/extra",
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
			f.usersBody = string(raw)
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
			f.verifyHeader = http.Header{
				"x-fireworks-account-id":      {"accounts/" + nexusTestAccountID},
				"x-fireworks-developer-email": {email},
			}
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

func TestBuildUsageFireworksNexusDisabledAndMissing(t *testing.T) {
	t.Run("first disabled uses the second connection", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name:     "codex-nexus",
			BaseURL:  "https://api.fireworks.ai",
			Disabled: true,
			Keys:     []nexusTestKey{{AuthIndex: "codex-idx"}},
		})
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "claude-idx" || doc.Accounts[0].Status != "active" {
			t.Fatalf("accounts = %+v, want the enabled claude connection", doc.Accounts)
		}
		calls := f.apiCalls()
		if len(calls) != 3 {
			t.Fatalf("api calls = %d, want 3", len(calls))
		}
		for _, call := range calls {
			if call.AuthIndex != "claude-idx" {
				t.Fatalf("call used auth index %q, want claude-idx", call.AuthIndex)
			}
		}
	})

	t.Run("all disabled", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "codex-nexus", BaseURL: "https://api.fireworks.ai", Disabled: true,
			Keys: []nexusTestKey{{AuthIndex: "codex-idx"}},
		})
		f.claudeBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "claude-nexus", BaseURL: "https://api.fireworks.ai", Disabled: true,
			Keys: []nexusTestKey{{AuthIndex: "claude-idx"}},
		})
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 {
			t.Fatalf("accounts = %+v, want one disabled account", doc.Accounts)
		}
		account := doc.Accounts[0]
		if account.Provider != fireworksNexusProvider || account.Status != "disabled" || !account.Disabled ||
			!account.Supported || account.AuthIndex != "" || account.Error != "" || account.Groups == nil || len(account.Groups) != 0 {
			t.Fatalf("unexpected disabled account: %+v", account)
		}
		if got := len(f.apiCalls()); got != 0 {
			t.Fatalf("api calls = %d, want 0", got)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"groups":null`) {
			t.Fatalf("disabled account has null groups: %s", raw)
		}
	})

	t.Run("no Nexus group", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "other", BaseURL: "https://api.openai.com/v1",
			Keys: []nexusTestKey{{AuthIndex: "other-idx"}},
		})
		f.claudeBody = `[]`
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 0 {
			t.Fatalf("accounts = %+v, want none", doc.Accounts)
		}
		if got := len(f.apiCalls()); got != 0 {
			t.Fatalf("api calls = %d, want 0", got)
		}
	})

	t.Run("codex list 404 falls back to claude", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexStatus = http.StatusNotFound
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "claude-idx" {
			t.Fatalf("accounts = %+v, want claude connection", doc.Accounts)
		}
	})

	t.Run("claude list 404 falls back to codex", func(t *testing.T) {
		f := newNexusFixture(t)
		f.claudeStatus = http.StatusNotFound
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "codex-idx" {
			t.Fatalf("accounts = %+v, want codex connection", doc.Accounts)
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
	})

	t.Run("non-Nexus base URLs", func(t *testing.T) {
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
		)
		f.claudeBody = `[]`
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 0 {
			t.Fatalf("accounts = %+v, want none", doc.Accounts)
		}
	})

	t.Run("key base URL overrides the group", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t,
			nexusTestGroup{Name: "override-in", BaseURL: "https://api.openai.com/v1",
				Keys: []nexusTestKey{{BaseURL: "https://api.fireworks.ai", AuthIndex: "override-in"}}},
			nexusTestGroup{Name: "override-out", BaseURL: "https://api.fireworks.ai",
				Keys: []nexusTestKey{{BaseURL: "https://api.openai.com/v1", AuthIndex: "override-out"}}},
		)
		f.claudeBody = `[]`
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "override-in" {
			t.Fatalf("accounts = %+v, want override-in", doc.Accounts)
		}
	})

	t.Run("legacy auth-index spelling", func(t *testing.T) {
		f := newNexusFixture(t)
		f.codexBody = nexusGroupsJSON(t, nexusTestGroup{
			Name: "codex-nexus", BaseURL: "https://api.fireworks.ai",
			Keys: []nexusTestKey{{LegacyAuthIndex: "legacy-idx"}},
		})
		f.claudeBody = `[]`
		doc := f.buildUsage(t)
		if len(doc.Accounts) != 1 || doc.Accounts[0].AuthIndex != "legacy-idx" {
			t.Fatalf("accounts = %+v, want legacy-idx", doc.Accounts)
		}
	})
}

func TestBuildUsageFireworksNexusAfterOpenCodeGoAndOtherAccounts(t *testing.T) {
	f := newNexusFixture(t)
	f.files = `{"files":[{"auth_index":"other-idx","provider":"mystery","label":"Mystery"}]}`
	f.providers = `[{"name":"opencode-go","base-url":"https://opencode.ai/zen/go/v1","keys":[{"auth_index":"ocgo-idx"}]}]`
	doc := f.buildUsage(t)
	if len(doc.Accounts) != 3 {
		t.Fatalf("accounts = %+v, want mystery, opencode-go and fireworks-nexus", doc.Accounts)
	}
	if doc.Accounts[0].Provider != "mystery" || doc.Accounts[0].Supported {
		t.Fatalf("other account changed: %+v", doc.Accounts[0])
	}
	if doc.Accounts[1].Provider != openCodeGoProvider || doc.Accounts[2].Provider != fireworksNexusProvider {
		t.Fatalf("account order = %s, %s, %s",
			doc.Accounts[0].Provider, doc.Accounts[1].Provider, doc.Accounts[2].Provider)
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
		if len(shaped.Accounts) != 1 || shaped.Accounts[0].Provider != fireworksNexusProvider ||
			len(shaped.Accounts[0].Groups) != 2 {
			t.Fatalf("%s accounts = %+v", name, shaped.Accounts)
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
	f.verifyStatus = http.StatusUnauthorized
	f.verifyBody = `{"token":"` + nexusTestToken + `","email":"` + nexusTestEmail + `"}`
	cfg := f.config(t)
	_, err := fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
	if err == nil {
		t.Fatal("expected an error")
	}
	assertNoNexusSecrets(t, err.Error())

	f = newNexusFixture(t)
	f.usersBody = `{"users":[]}`
	cfg = f.config(t)
	_, err = fetchFireworksNexusQuota(context.Background(), cfg, "codex-idx")
	if err == nil {
		t.Fatal("expected an error")
	}
	assertNoNexusSecrets(t, err.Error())
}
