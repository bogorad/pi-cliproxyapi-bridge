package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestAntigravityWeeklyWithLastGoodBase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readAt := time.Now().UTC()
		baseReset := readAt.Add(5 * time.Hour).Format(time.RFC3339)
		weeklyReset := readAt.Add(7 * 24 * time.Hour).Format(time.RFC3339)
		base := apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(
			`{"models":{"gemini-pro":{"quotaInfo":{"remainingFraction":0.4,"resetTime":%q}},"gemini-flash":{"quotaInfo":{"remainingFraction":0.75,"resetTime":%q}}}}`, baseReset, baseReset)}
		weeklyReply := func(remaining float64) apiCallResponse {
			return apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(
				`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":%g,"resetTime":%q}]}]}`, remaining, weeklyReset)}
		}
		weekly := weeklyReply(0.6)
		st := weeklyHost(t, []authFile{{Provider: "antigravity", AuthIndex: "ag"}}, func(_ context.Context, req apiCallRequest) apiCallResponse {
			switch req.URL {
			case modelsURL:
				return base
			case summaryURL:
				return weekly
			default:
				t.Errorf("unexpected provider URL: %s", req.URL)
				return apiCallResponse{StatusCode: http.StatusNotFound}
			}
		})
		initial := usageAccounts(t, usageRoute(t, "2", http.StatusOK), 1)[0]
		if initial.Error != "" || initial.Stale || len(initial.Groups) != 3 ||
			initial.Groups[0].ID != "pro-models" || initial.Groups[0].Stale ||
			initial.Groups[1].ID != "flash-models" || initial.Groups[1].Stale ||
			initial.Groups[2].ID != "seven-day" || initial.Groups[2].Stale || initial.Groups[2].RemainingFraction != 0.6 {
			t.Fatalf("initial read: %+v", initial)
		}
		wantBase := initial.Groups[:2]
		for i := range wantBase {
			wantBase[i].Stale = true
		}

		expire := time.Duration(st.cfg.advanced.UsageTTLSeconds+1) * time.Second
		time.Sleep(expire)
		failedAt := time.Now().UTC().Format(time.RFC3339)
		base = apiCallResponse{StatusCode: http.StatusTooManyRequests}
		weekly = weeklyReply(0.3)
		checkFallback := func(account usageAccount) {
			t.Helper()
			if account.Error == "" || !account.Stale || account.LastGoodAt != readAt.Format(time.RFC3339) || account.StaleSince != failedAt {
				t.Fatalf("missing base failure or last-good metadata: %+v", account)
			}
			if len(account.Groups) < len(wantBase) || !reflect.DeepEqual(account.Groups[:len(wantBase)], wantBase) {
				t.Fatalf("base fallback groups = %+v, want %+v", account.Groups, wantBase)
			}
		}
		failed := usageAccounts(t, usageRoute(t, "2", http.StatusOK), 1)[0]
		checkFallback(failed)
		if len(failed.Groups) != 3 {
			t.Fatalf("want two base groups and one weekly group, got %+v", failed.Groups)
		}
		group := failed.Groups[2]
		if group.ID != "seven-day" || group.Stale || group.RemainingFraction != 0.3 || group.ResetTime != weeklyReset {
			t.Fatalf("want fresh weekly group, got %+v", group)
		}

		for _, version := range []string{"", "1"} {
			body := usageRoute(t, version, http.StatusOK)
			account := usageAccounts(t, body, 1)[0]
			if account.Error != failed.Error || account.Groups == nil || len(account.Groups) != 0 ||
				bytes.Contains(body, []byte(`"stale"`)) || bytes.Contains(body, []byte(`"lastGoodAt"`)) || bytes.Contains(body, []byte(`"staleSince"`)) {
				t.Fatalf("contract %q should expose only the read error: %s", version, body)
			}
		}

		time.Sleep(expire)
		weekly = apiCallResponse{StatusCode: http.StatusForbidden}
		failed = usageAccounts(t, usageRoute(t, "2", http.StatusOK), 1)[0]
		checkFallback(failed)
		if len(failed.Groups) != len(wantBase) {
			t.Fatalf("weekly failure left extra groups: %+v", failed.Groups)
		}
		if got := len(paceStore.samples("ag", "flash-models")); got != 1 {
			t.Fatalf("stale quota changed the pace history: %d samples", got)
		}
	})
}

func TestWeeklyResetDuringCacheLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := time.Now().Add(21 * time.Minute).UTC().Format(time.RFC3339)
		calls := 0
		paceHost(t, func() string {
			calls++
			return fmt.Sprintf(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.5,"resetTime":%q}]}]}`, reset)
		})
		for i := 0; i < 2; i++ {
			usageRoute(t, "2", http.StatusOK)
			time.Sleep(10 * time.Minute)
		}
		if g := weeklyResult(t, usageRoute(t, "2", http.StatusOK)); g.Stale || g.Pace == nil {
			t.Fatalf("expected a fresh weekly forecast: %+v", g)
		}
		time.Sleep(61 * time.Second)
		if g := weeklyResult(t, usageRoute(t, "2", http.StatusOK)); !g.Stale || g.Pace != nil || calls != 3 {
			t.Fatalf("cached forecast outlived its reset: %+v, calls=%d", g, calls)
		}
	})
}

func TestOpenCodeGoCompletesBeforeWeeklyAndSharesBaseDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := openAICompatProvider{
			Name: openCodeGoProvider, BaseURL: "https://opencode.ai/inference/go/openai/v1",
			APIKeyEntries: []openAICompatKeyEntry{{AuthIndex: "first"}, {AuthIndex: "second"}},
		}
		var calls []string
		blocked := true
		st := weeklyHost(t, []authFile{{Provider: "antigravity", AuthIndex: "ag"}}, func(ctx context.Context, req apiCallRequest) apiCallResponse {
			switch req.URL {
			case modelsURL:
				calls = append(calls, "models")
				if blocked {
					time.Sleep(20 * time.Second)
				}
				return apiCallResponse{200, directBody}
			case summaryURL:
				calls = append(calls, "weekly")
				return apiCallResponse{200, weeklyBody}
			case "https://opencode.ai/inference/go/v1/usage":
				calls = append(calls, req.AuthIndex)
				if blocked {
					if req.AuthIndex == "first" {
						time.Sleep(20 * time.Second)
					} else {
						<-ctx.Done()
					}
				}
				return apiCallResponse{200, `{"usage":{"monthly":{"status":"ok","percent":30}}}`}
			default:
				t.Fatalf("unexpected URL: %s", req.URL)
				return apiCallResponse{}
			}
		}, provider)
		usageRoute(t, "2", http.StatusBadGateway)
		if !slices.Equal(calls, []string{"models", "first", "second"}) || st.lastGood.len() != 0 || len(paceStore.series) != 0 {
			t.Fatalf("partial refresh committed: %v, stored=%d, sampled=%d", calls, st.lastGood.len(), len(paceStore.series))
		}
		calls = nil
		blocked = false
		accounts := usageAccounts(t, usageRoute(t, "2", http.StatusOK), 3)
		if !slices.Equal(calls, []string{"models", "first", "second", "weekly"}) || st.lastGood.len() != 3 {
			t.Fatalf("wrong read order or stored count: %v, stored=%d", calls, st.lastGood.len())
		}
		for _, a := range accounts[1:] {
			if a.Provider != openCodeGoProvider || len(a.Groups) != 1 || a.Groups[0].ID != "monthly" || a.Groups[0].RemainingFraction != 0.7 {
				t.Fatalf("missing OpenCode Go quota: %+v", a)
			}
		}
	})
}
