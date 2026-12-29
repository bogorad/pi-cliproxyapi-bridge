package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestOpenCodeGoUsageURL(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"https://opencode.ai/inference/go/openai/v1", true},
		{"https://opencode.ai/inference/go/v1", true},
		{"https://opencode.ai/zen/go/v1", true},
		{"https://OPENCODE.AI/inference/go", true},
		{"https://opencode.ai/inference/v1", false},
		{"https://opencode.ai/zen/v1", false},
		{"http://opencode.ai/inference/go/openai/v1", false},
		{"https://api.openai.com/v1", false},
		{"", false},
	}
	for _, tc := range cases {
		got, ok := openCodeGoUsageURL(tc.base)
		if ok != tc.want {
			t.Errorf("openCodeGoUsageURL(%q) ok = %v, want %v", tc.base, ok, tc.want)
		}
		if ok && got != "https://opencode.ai/inference/go/v1/usage" {
			t.Errorf("openCodeGoUsageURL(%q) = %q", tc.base, got)
		}
	}
}

func TestParseOpenCodeGoUsage(t *testing.T) {
	body := `{
		"usage": {
			"rolling": {"status": "ok", "percent": 9, "resetsAt": "2026-12-11T14:18:54.000Z"},
			"weekly":  {"status": "ok", "percent": 28, "resetsAt": "2026-12-14T00:00:00.000Z"},
			"monthly": {"status": "ok", "percent": 14, "resetsAt": "2027-01-10T18:09:43.000Z"}
		}
	}`
	groups, err := parseOpenCodeGoUsage(body)
	if err != nil {
		t.Fatalf("parseOpenCodeGoUsage: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("len(groups) = %d, want 3", len(groups))
	}
	want := []struct {
		id    string
		rem   float64
		reset string
	}{
		{"rolling-window", 0.91, "2026-12-11T14:18:54Z"},
		{"seven-day", 0.72, "2026-12-14T00:00:00Z"},
		{"monthly", 0.86, "2027-01-10T18:09:43Z"},
	}
	for i, w := range want {
		g := groups[i]
		if g.ID != w.id || g.RemainingFraction != w.rem || g.ResetTime != w.reset {
			t.Errorf("group[%d] = %+v, want id=%s rem=%v reset=%s", i, g, w.id, w.rem, w.reset)
		}
	}
}

func TestParseOpenCodeGoRateLimitedWindowZeroesRemaining(t *testing.T) {
	body := `{
		"usage": {
			"rolling": {"status": "rate_limited", "percent": 40, "resetsAt": "2026-12-11T14:18:54.000Z"},
			"weekly":  {"status": "ok", "percent": 28, "resetsAt": "2026-12-14T00:00:00.000Z"},
			"monthly": {"status": "ok", "percent": 14, "resetsAt": "2027-01-10T18:09:43.000Z"}
		}
	}`
	groups, err := parseOpenCodeGoUsage(body)
	if err != nil {
		t.Fatalf("parseOpenCodeGoUsage: %v", err)
	}
	if groups[0].ID != "rolling-window" || groups[0].RemainingFraction != 0 {
		t.Fatalf("rolling group = %+v, want remainingFraction 0", groups[0])
	}
	if groups[2].ID != "monthly" || groups[2].RemainingFraction != 0.86 {
		t.Fatalf("monthly group = %+v, want remainingFraction 0.86", groups[2])
	}
}

func TestParseOpenCodeGoUsageRejectsInvalidMonthly(t *testing.T) {
	badBodies := []string{
		`{}`,
		`{"usage":{}}`,
		`{"usage":{"monthly":{"status":"ok"}}}`,
		`{"usage":{"monthly":{"status":"ok","percent":null}}}`,
		`{"usage":{"monthly":{"status":"ok","percent":"14"}}}`,
		`{"usage":{"monthly":{"status":"ok","percent":14.5}}}`,
		`{"usage":{"monthly":{"status":"ok","percent":101}}}`,
		`{"usage":{"monthly":{"status":"ok","percent":-1}}}`,
	}
	for _, body := range badBodies {
		if _, err := parseOpenCodeGoUsage(body); err == nil {
			t.Errorf("expected error for %s", body)
		}
	}
}

func TestBuildUsageOpenCodeGoMultipleKeysAndAmbiguousIdentity(t *testing.T) {
	var mu sync.Mutex
	failSecond := false
	var sawAuthHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/management/auth-files":
			_, _ = w.Write([]byte(`{"files":[]}`))
		case "/v0/management/routing/strategy":
			_, _ = w.Write([]byte(`{"strategy":"round-robin"}`))
		case "/v0/management/openai-compatibility":
			_, _ = w.Write([]byte(`{
				"openai-compatibility": [
					{
						"name": "placeholder",
						"disabled": true,
						"base-url": "https://api.openai.com/v1",
						"api-key-entries": [{"api-key":"secret-ignored"}]
					},
					{
						"name": "opencode-go",
						"prefix": "ocgo",
						"disabled": false,
						"base-url": "https://opencode.ai/inference/go/openai/v1",
						"api-key-entries": [
							{"api-key":"secret-1","auth-index":"ocgo-idx-1","proxy-url":"direct"},
							{"api-key":"secret-2","auth-index":"ocgo-idx-2","proxy-url":"direct"}
						]
					}
				]
			}`))
		case "/v0/management/api-call":
			var req apiCallRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			sawAuthHeaders = append(sawAuthHeaders, req.Header["Authorization"])
			shouldFail := failSecond && req.AuthIndex == "ocgo-idx-2"
			mu.Unlock()

			if req.URL != "https://opencode.ai/inference/go/v1/usage" {
				http.Error(w, "unexpected url", http.StatusBadRequest)
				return
			}
			if shouldFail {
				_ = json.NewEncoder(w).Encode(apiCallResponse{StatusCode: 502, Body: "bad gateway"})
				return
			}
			body := `{"usage":{"rolling":{"status":"ok","percent":10,"resetsAt":"2099-01-01T00:00:00Z"},"weekly":{"status":"ok","percent":20,"resetsAt":"2099-01-02T00:00:00Z"},"monthly":{"status":"ok","percent":30,"resetsAt":"2099-01-10T00:00:00Z"}}}`
			if req.AuthIndex == "ocgo-idx-2" {
				body = `{"usage":{"rolling":{"status":"ok","percent":5,"resetsAt":"2099-01-01T00:00:00Z"},"weekly":{"status":"ok","percent":15,"resetsAt":"2099-01-02T00:00:00Z"},"monthly":{"status":"ok","percent":10,"resetsAt":"2099-01-10T00:00:00Z"}}}`
			}
			_ = json.NewEncoder(w).Encode(apiCallResponse{StatusCode: 200, Body: body})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_MGMT_KEY", "mgmt-secret")
	cfg := defaultConfig()
	cfg.advanced.ManagementURL = srv.URL + "/v0/management"
	cfg.advanced.ManagementKeyEnv = "TEST_MGMT_KEY"

	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildUsage: %v", err)
	}
	if len(doc.Accounts) != 2 {
		t.Fatalf("len(accounts) = %d, want 2", len(doc.Accounts))
	}
	if doc.Accounts[0].Provider != "opencode-go" || doc.Accounts[0].Label != "opencode-go#1" || doc.Accounts[0].AuthIndex != "ocgo-idx-1" {
		t.Fatalf("account[0] = %+v", doc.Accounts[0])
	}
	if doc.Accounts[1].Label != "opencode-go#2" || doc.Accounts[1].Groups[2].RemainingFraction != 0.90 {
		t.Fatalf("account[1] = %+v", doc.Accounts[1])
	}
	for _, h := range sawAuthHeaders {
		if h != "Bearer $TOKEN$" {
			t.Fatalf("Authorization header = %q, want Bearer $TOKEN$", h)
		}
	}
	rawDoc, _ := json.Marshal(doc)
	if strings.Contains(string(rawDoc), "secret-1") || strings.Contains(string(rawDoc), "secret-2") {
		t.Fatalf("secret leaked into usage document")
	}

	// A label and index alone must never transfer quota to a replacement key.
	mu.Lock()
	failSecond = true
	mu.Unlock()
	doc2, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildUsage: %v", err)
	}
	acc2 := doc2.Accounts[1]
	if acc2.Error == "" || len(acc2.Groups) != 0 || acc2.observation.key != (quotaIdentity{}) {
		t.Fatalf("ambiguous account[1] = %+v", acc2)
	}
}

func TestBuildUsageOpenCodeGoV8PrefersNativeCredentials(t *testing.T) {
	var pluginActive, alternatePlugin atomic.Bool
	pluginActive.Store(true)
	var nativeReads, nativeFallbacks, compatReads, quotaStatus atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-management-key" {
			t.Error("missing management authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v8/management/credentials":
			files := []authFile{{Provider: "openai-compatible-opencode-go", AuthIndex: "compat"}}
			if pluginActive.Load() {
				pluginID := openCodeGoPluginID
				if alternatePlugin.Load() {
					pluginID = "another-quota-plugin"
				}
				files = append(files, authFile{
					Provider: openCodeGoProvider, ID: "native-id", Label: "Personal",
					AuthIndex: "native+index", SupportsQuota: true, QuotaPluginID: pluginID,
				})
			}
			_ = json.NewEncoder(w).Encode(authFilesResponse{Files: files})
		case "GET /v8/management/config/routing/strategy":
			_, _ = fmt.Fprint(w, `"fill-first"`)
		case "GET /v8/management/config/api-keys/openai-compatibility":
			_, _ = fmt.Fprint(w, `[{"name":"opencode-go","base-url":"https://opencode.ai/zen/go/v1","keys":[
				{"auth_index":"compat","api-key":"provider-secret"},{"auth_index":"compat"}]}]`)
		case "GET /v8/management/config/api-keys/codex",
			"GET /v8/management/config/api-keys/claude":
			_, _ = fmt.Fprint(w, `[]`)
		case "GET /v8/management/plugins/opencode-go-cliproxyapi/quota",
			"GET /v8/management/plugins/another-quota-plugin/quota":
			nativeReads.Add(1)
			if got := r.URL.Query().Get("auth_index"); got != "native+index" {
				t.Errorf("auth_index = %q", got)
			}
			if status := quotaStatus.Load(); status != 0 {
				http.Error(w, "provider-secret", int(status))
				return
			}
			_, _ = fmt.Fprint(w, `{"subscription":{"plan":"Go"},"groups":[{"displayName":"OpenCode Go","buckets":[
				{"window":"monthly","remainingFraction":0.65,"resetTime":"2099-01-10T01:00:00+01:00"},
				{"window":"rolling","remainingFraction":0},{"window":"weekly","remainingFraction":null}]}]}`)
		case "POST /v8/management/requests/api-call":
			var req apiCallRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode compatibility request: %v", err)
			}
			switch req.AuthIndex {
			case "native+index":
				nativeFallbacks.Add(1)
			case "compat":
				compatReads.Add(1)
			default:
				t.Errorf("unexpected fallback auth index %q", req.AuthIndex)
			}
			if req.Header["Authorization"] != "Bearer $TOKEN$" ||
				req.Method != http.MethodGet || req.URL != "https://opencode.ai/inference/go/v1/usage" {
				t.Errorf("incorrect compatibility request: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(apiCallResponse{StatusCode: 200, Body: `{"usage":{"monthly":{"percent":30}}}`})
		default:
			t.Errorf("unexpected management request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_MGMT_KEY", "test-management-key")
	cfg := defaultConfig()
	cfg.advanced.ManagementURL = srv.URL + managementV8
	cfg.advanced.ManagementKeyEnv = "TEST_MGMT_KEY"

	build := func(wantIndex string) usageAccount {
		t.Helper()
		doc, err := buildUsage(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Accounts) != 1 || len(doc.Unsupported) != 0 || doc.Accounts[0].AuthIndex != wantIndex ||
			doc.Accounts[0].Provider != openCodeGoProvider || doc.routing.strategy != routingFillFirst {
			t.Fatalf("unexpected usage: %+v", doc)
		}
		raw, err := json.Marshal(doc)
		if err != nil || strings.Contains(string(raw), "provider-secret") {
			t.Fatal("usage output did not safely encode the account")
		}
		return doc.Accounts[0]
	}

	got := build("native+index")
	if len(got.Groups) != 2 || got.Groups[0].ID != "rolling-window" || got.Groups[0].RemainingFraction != 0 ||
		got.Groups[1].ID != "monthly" || got.Groups[1].RemainingFraction != 0.65 || got.Groups[1].ResetTime != "2099-01-10T00:00:00Z" {
		t.Fatalf("unexpected native quota: %+v", got.Groups)
	}
	if nativeFallbacks.Load() != 0 || compatReads.Load() != 0 {
		t.Fatal("usage passthrough was called after successful native quota")
	}
	quotaStatus.Store(http.StatusBadGateway)
	if got := build("native+index"); got.Error != "" || len(got.Groups) != 1 || got.Groups[0].RemainingFraction != 0.7 {
		t.Fatalf("unexpected fixed-endpoint fallback quota: %+v", got)
	}

	alternatePlugin.Store(true)
	if got := build("native+index"); got.Error != "upstream returned status 502" || len(got.Groups) != 0 {
		t.Fatalf("unexpected fallback for another plugin: %+v", got)
	}
	alternatePlugin.Store(false)
	quotaStatus.Store(http.StatusUnauthorized)
	if got := build("native+index"); got.Error != "upstream returned status 401" || len(got.Groups) != 0 {
		t.Fatalf("unexpected fallback for unauthorized read: %+v", got)
	}
	if nativeReads.Load() != 4 || nativeFallbacks.Load() != 1 || compatReads.Load() != 0 {
		t.Fatalf("unexpected reads with plugin active: native %d, fixed endpoint %d, compatibility %d",
			nativeReads.Load(), nativeFallbacks.Load(), compatReads.Load())
	}

	pluginActive.Store(false)
	if got := build("compat"); len(got.Groups) != 1 || got.Groups[0].RemainingFraction != 0.7 || compatReads.Load() != 1 {
		t.Fatalf("unexpected v8 compatibility quota: %+v", got)
	}
}

func TestManagementRouteFamiliesAndResponseShapes(t *testing.T) {
	tests := []struct {
		name        string
		configured  string
		legacy      bool
		unsupported bool
	}{
		{"v8", managementV8, false, false},
		{"configured v0", managementV0, true, false},
		{"server without v8", managementV8, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.unsupported && strings.HasPrefix(r.URL.Path, "/edge"+managementV8) {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/edge/v1/models" {
					if r.Header.Get("Authorization") != "Bearer test-client-key" {
						t.Error("model read used the wrong authorization")
					}
					_, _ = fmt.Fprint(w, `{"data":[{"id":"test-model"}]}`)
					return
				}
				w.Header().Set("X-CPA-VERSION", "8.1.33")
				if r.Header.Get("Authorization") != "Bearer test-management-key" {
					t.Error("management read used the wrong authorization")
				}
				route := "GET /edge" + managementV8
				keysPath, versionPath, downloadPath := "/config/access/api-keys", "/server/latest-version", "/credentials/download"
				keysBody := `["test-client-key"]`
				if tt.legacy {
					route = "GET /edge" + managementV0
					keysPath, versionPath, downloadPath = "/api-keys", "/latest-version", "/auth-files/download"
					keysBody = `{"api-keys":["test-client-key"]}`
				}
				switch r.Method + " " + r.URL.Path {
				case route + keysPath:
					_, _ = fmt.Fprint(w, keysBody)
				case route + versionPath:
					_, _ = fmt.Fprint(w, `{}`)
				case route + downloadPath:
					if r.URL.Query().Get("name") != "test+name.json" {
						t.Errorf("incorrect encoded filename: %s", r.URL.RawQuery)
					}
					_, _ = fmt.Fprint(w, `{"dca_token":"dca:test-token"}`)
				case "GET /edge" + managementV8 + "/config/routing/strategy":
					// A missing setting on a v8 server is a valid default.
					http.NotFound(w, r)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			t.Setenv("TEST_MGMT_KEY", "test-management-key")
			cfg := defaultConfig()
			cfg.advanced.ManagementURL = srv.URL + "/edge" + tt.configured
			cfg.advanced.ManagementKeyEnv = "TEST_MGMT_KEY"
			ctx := context.Background()

			if got, err := cfg.fetchModels(ctx); err != nil || len(got) != 1 || got[0].ID != "test-model" {
				t.Fatalf("fetchModels: %v, %v", got, err)
			}
			if got, err := cfg.cpaVersion(ctx); err != nil || got != "8.1.33" {
				t.Fatalf("cpaVersion: %q, %v", got, err)
			}
			if _, err := cfg.metaDCAToken(ctx, "test+name.json"); err != nil {
				t.Fatalf("metaDCAToken: %v", err)
			}
			if !tt.legacy && cfg.fetchRoutingStrategy(ctx) != routingRoundRobin {
				t.Fatal("missing v8 routing strategy did not default to round-robin")
			}
		})
	}
}
