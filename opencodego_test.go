package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestBuildUsageIncludesOpenCodeGoMultipleKeysAndFallback(t *testing.T) {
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

	store := newLastGoodStore()
	t0 := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	doc, err := buildUsageWith(context.Background(), cfg, store, t0)
	if err != nil {
		t.Fatalf("buildUsageWith: %v", err)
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

	// Second poll fails for key 2 and falls back to stale last good groups.
	mu.Lock()
	failSecond = true
	mu.Unlock()
	doc2, err := buildUsageWith(context.Background(), cfg, store, t0.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("buildUsageWith (fallback): %v", err)
	}
	acc2 := doc2.Accounts[1]
	if !acc2.Stale || acc2.Error == "" || len(acc2.Groups) != 3 || !acc2.Groups[2].Stale || acc2.Groups[2].RemainingFraction != 0.90 {
		t.Fatalf("fallback account[1] = %+v", acc2)
	}
}
