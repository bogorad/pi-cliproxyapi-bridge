package main

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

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
	for name, next := range map[string][]usageAccount{
		"removed": nil, "disabled": {disabled}, "duplicate index": {good, failed},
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
