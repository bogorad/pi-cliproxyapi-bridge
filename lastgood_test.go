package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaHistoryIdentity(t *testing.T) {
	file := authFile{AuthIndex: "index", Account: " simulated-key "}
	key := identityForQuota("codex", file)
	if key.account != digestKey("simulated-key") {
		t.Fatal("account was not stored as a digest")
	}
	file.Account = "another-key"
	if key == identityForQuota("codex", file) {
		t.Fatal("replacement inherited the old key")
	}
	for _, raw := range []string{`"opaque"`, `{"chatgpt_account_id":123}`} {
		var f authFile
		if err := json.Unmarshal([]byte(`{"auth_index":"i","email":"a@example.test","id_token":`+raw+`}`), &f); err != nil {
			t.Fatal(err)
		}
		if identityForQuota("codex", f) != (quotaIdentity{}) {
			t.Fatal("ambiguous workspace qualified for history")
		}
	}
}

func TestLastGoodOnlyRecordsConfirmedQuota(t *testing.T) {
	const copilot = `{"quota_snapshots":{"premium_interactions":{"percent_remaining":60}}}`
	const ag = `{"models":{"flash":{"quotaInfo":{"remainingFraction":0.6}}}}`
	for _, tc := range []struct {
		name, provider, initial, next string
		status                        int
		replace                       bool
	}{
		{"empty Copilot", "github-copilot", copilot, `{}`, 200, false},
		{"empty body", "github-copilot", copilot, "", 200, false},
		{"Copilot explicit zero", "github-copilot", copilot, `{"quota_snapshots":{"premium_interactions":{"percent_remaining":0}}}`, 200, true},
		{"empty Codex", "codex", `{"rate_limit":{"primary_window":{"used_percent":40}}}`, `{}`, 200, false},
		{"empty model", "antigravity", ag, `{"models":{"flash":{"quotaInfo":{}}}}`, 200, false},
		{"empty project bucket", "antigravity", projectBody, `{"buckets":[{"modelId":"flash"}]}`, 200, false},
		{"explicit zero", "antigravity", ag, `{"models":{"flash":{"quotaInfo":{"remainingFraction":0}}}}`, 200, true},
		{"exhausted model", "antigravity", ag, `{"models":{"flash":{"quotaInfo":{"resetTime":"2000-01-01T04:00:00Z"}}}}`, 200, true},
		{"exhausted xAI", "xai", `{}`, xaiFreeUsageCode, 429, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := authFile{Provider: tc.provider, AuthIndex: "i", Email: "test@example.org"}
				if tc.initial == projectBody {
					file.ProjectID = "p"
				}
				reply := apiCallResponse{StatusCode: 200, Body: tc.initial}
				st := weeklyHost(t, []authFile{file}, func(_ context.Context, req apiCallRequest) apiCallResponse {
					if req.URL == summaryURL || (req.URL == modelsURL && file.ProjectID != "") {
						return apiCallResponse{StatusCode: 429}
					}
					return reply
				})
				st.cfg.advanced.UsageTTLSeconds = 1
				observed := time.Now()
				usageRoute(t, "2", http.StatusOK)
				time.Sleep(2 * time.Second)
				reply = apiCallResponse{StatusCode: tc.status, Body: tc.next}
				if a := usageAccounts(t, usageRoute(t, "2", 200), 1)[0]; a.LastGood != nil {
					t.Fatal("unexpected fallback on a successful provider response")
				}
				want := 0.6
				if tc.initial == projectBody {
					want = 0.4
				}
				if tc.replace {
					observed, want = time.Now(), 0
				}
				time.Sleep(2 * time.Second)
				reply = apiCallResponse{StatusCode: 429}
				got := usageAccounts(t, usageRoute(t, "2", 200), 1)[0].LastGood
				if got == nil || !got.ObservedAt.Equal(observed) || len(got.Groups) != 1 || got.Groups[0].RemainingFraction != want {
					t.Fatalf("history = %+v, want %v at %v", got, want, observed)
				}
			})
		})
	}
}

func TestLastGoodExcludesUnknownModelsFromMinimum(t *testing.T) {
	models, err := decodeAntigravityModels(json.RawMessage(`{
		"flash-a":{"quotaInfo":{}},
		"flash-b":{"quotaInfo":{"remainingFraction":0.7}},
		"flash-c":{"quotaInfo":{"resetTime":"bad"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	q := lastGoodQuota{ObservedAt: now, Groups: groupAntigravityModels(models)}
	got := q.visible(now, time.Hour)
	if got == nil || len(got.Groups) != 1 || got.Groups[0].RemainingFraction != 0.7 ||
		len(got.Groups[0].Models) != 1 || got.Groups[0].Models[0].ID != "flash-b" {
		t.Fatalf("want only confirmed flash-b quota, got %+v", got)
	}
	if len(q.Groups[0].Models) != 3 || q.Groups[0].RemainingFraction != 0 {
		t.Fatal("filtering changed the v1 response")
	}
}

func TestTemporaryQuotaFailure(t *testing.T) {
	for _, err := range []error{context.DeadlineExceeded, providerFailure(408), providerFailure(429), providerFailure(503), quotaHTTPError{status: 502, management: true}} {
		if !temporaryQuotaFailure(err) {
			t.Errorf("expected temporary failure for %v", err)
		}
	}
	for _, err := range []error{context.Canceled, providerFailure(401), providerFailure(403), errors.New("provider API failed: 429"), errors.New("malformed response")} {
		if temporaryQuotaFailure(err) {
			t.Errorf("unexpected fallback for %v", err)
		}
	}
}

func TestLastGoodVisibility(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	q := lastGoodQuota{ObservedAt: now.Add(-time.Minute), Groups: []quotaGroup{
		{ID: "past", ResetTime: now.Add(-time.Second).Format(time.RFC3339)},
		{ID: "expired", ResetTime: now.Format(time.RFC3339)},
		{ID: "invalid", ResetTime: "unknown"},
		{ID: "usable", ResetTime: now.Add(time.Second).Format(time.RFC3339), Pace: &quotaPace{}},
	}}
	got := q.visible(now, time.Hour)
	if got == nil || len(got.Groups) != 1 || got.Groups[0].ID != "usable" || got.Groups[0].Pace != nil {
		t.Fatalf("unexpected historical groups: %+v", got)
	}
	if len(q.Groups) != 4 || q.Groups[3].Pace == nil {
		t.Fatal("filtering changed the cached snapshot")
	}
	if q.visible(now.Add(time.Second), time.Hour) != nil || q.visible(now, time.Minute) != nil || q.visible(now, 0) != nil {
		t.Fatal("expired or disabled history still visible")
	}
}

func TestLastGoodMembership(t *testing.T) {
	now := time.Now()
	key := identityForQuota("codex", authFile{AuthIndex: "x", Email: "one@example.org"})
	good := usageAccount{AuthIndex: "x", Groups: []quotaGroup{{ID: "primary-window"}}, observation: quotaObservation{key: key, at: now}}
	failed := usageAccount{AuthIndex: "x", observation: quotaObservation{key: key, temporary: true}}
	disabled := failed
	disabled.Disabled = true
	expired := good
	expired.Groups = []quotaGroup{simpleGroup("primary-window", "Primary", 0, now.Add(-time.Hour).Format(time.RFC3339))}
	for name, next := range map[string][]usageAccount{
		"removed": nil, "disabled": {disabled}, "duplicate index": {good, failed},
		"superseded by expired reading": {expired},
	} {
		t.Run(name, func(t *testing.T) {
			st := newPluginState(defaultConfig(), nil)
			st.lastGood.update([]usageAccount{good}, now, time.Hour)
			if got := st.lastGood.update(next, now, time.Hour); len(got) != 0 {
				t.Fatal("ineligible account received history")
			}
			if got := st.lastGood.update([]usageAccount{failed}, now, time.Hour); len(got) != 0 {
				t.Fatal("old history survived membership change")
			}
		})
	}
	old := newPluginState(defaultConfig(), nil)
	old.lastGood.update([]usageAccount{good}, now, time.Hour)
	fresh := newPluginState(old.cfg, nil)
	if len(fresh.lastGood.update([]usageAccount{failed}, now, time.Hour)) != 0 || len(old.lastGood.update([]usageAccount{failed}, now, time.Hour)) != 1 {
		t.Fatal("configuration generations shared or lost history")
	}
}

func TestLastGoodRetention(t *testing.T) {
	cfg := defaultConfig()
	if cfg.lastGoodMaxAge() != 24*time.Hour {
		t.Fatal("unexpected default retention")
	}
	for seconds, want := range map[int]time.Duration{-1: 0, 60: time.Minute, math.MaxInt: 24 * time.Hour} {
		cfg.advanced.LastGoodMaxAgeSeconds = seconds
		if got := cfg.lastGoodMaxAge(); got != want {
			t.Errorf("retention for %d = %v, want %v", seconds, got, want)
		}
	}
}
