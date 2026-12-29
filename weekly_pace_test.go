package main

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

const fixedReset = "2000-01-07T00:00:00Z"

func weeklyRows(thirdParty string) string {
	return fmt.Sprintf(`{"groups":[{"displayName":"Gemini Weekly","buckets":[
		{"bucketId":"gemini-weekly","remainingFraction":0.3,"resetTime":%q},
		{"bucketId":"3p-weekly","remainingFraction":%s,"resetTime":%q}]}]}`, fixedReset, thirdParty, fixedReset)
}

func paceHost(t *testing.T, summary func() string) *pluginState {
	t.Helper()
	return weeklyHost(t, []authFile{{Provider: "antigravity", AuthIndex: "ag"}}, func(_ context.Context, r apiCallRequest) apiCallResponse {
		if r.URL == summaryURL {
			return apiCallResponse{StatusCode: 200, Body: summary()}
		}
		return baseResponse("direct", r)
	})
}

func weeklyResult(t *testing.T, body []byte) quotaGroup {
	t.Helper()
	groups := usageAccounts(t, body, 1)[0].Groups
	if len(groups) != 3 || groups[2].ID != "seven-day" || groups[2].Label != "7d Weekly" {
		t.Fatalf("weekly group missing: %+v", groups)
	}
	return groups[2]
}

func TestWeeklyPaceLimiterSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var remaining string
		st := paceHost(t, func() string { return weeklyRows(remaining) })
		var group quotaGroup
		for i, r := range []string{"0.90", "0.60", "0.20"} {
			if i > 0 {
				time.Sleep(10 * time.Minute)
			}
			remaining = r
			usageRoute(t, "1", 200)
			group = weeklyResult(t, usageRoute(t, "2", 200))
			if counts := weeklySampleCounts(t, "ag"); !slices.Equal(counts, []int{i + 1, i + 1}) {
				t.Errorf("after refresh %d: samples %v", i+1, counts)
			}
		}
		if group.RemainingFraction != 0.2 || group.ResetTime != fixedReset || group.Pace == nil || group.Pace.BurnPerHour != 2.10 || group.Pace.SampleMinutes != 20 || group.Pace.ExhaustAt != "2000-01-01T00:25:43Z" {
			t.Fatalf("limiter=%+v pace=%+v", group, group.Pace)
		}

		// Another cache generation can refresh while the old entry is still fresh.
		time.Sleep(time.Minute)
		remaining = "0.01"
		state.Store(newPluginState(st.cfg, nil))
		newer := weeklyResult(t, usageRoute(t, "2", 200))
		if newer.Pace == nil || newer.Pace.BurnPerHour == 2.10 {
			t.Fatalf("no new forecast: %+v", newer.Pace)
		}
		state.Store(st)
		cached := weeklyResult(t, usageRoute(t, "2", 200))
		if cached.RemainingFraction != 0.2 || cached.Pace == nil || *cached.Pace != *group.Pace {
			t.Fatalf("old entry borrowed new pace: %+v", cached.Pace)
		}
	})
}

func TestWeeklyPaceNeedsOwnHistory(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		counts      []int
	}{
		{"new", `{"bucketId":"new-weekly","remainingFraction":0.2,"resetTime":"2000-01-07T00:00:00Z"}`, []int{1, 4}},
		{"missing", `{"window":"weekly","remainingFraction":0.2,"resetTime":"2000-01-07T00:00:00Z"}`, []int{4}},
		{"duplicate", `{"bucketId":" gemini-weekly ","remainingFraction":0.2,"resetTime":"2000-01-07T00:00:00Z"}`, []int{3}},
		{"invalid reset", `{"bucketId":"gemini-weekly","remainingFraction":0.2,"resetTime":"bad"}`, []int{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const gemini = `{"bucketId":"gemini-weekly","remainingFraction":0.3,"resetTime":"2000-01-07T00:00:00Z"}`
				rows := gemini
				paceHost(t, func() string { return `{"groups":[{"displayName":"Gemini Weekly","buckets":[` + rows + `]}]}` })
				for i := 0; i < 3; i++ {
					g := weeklyResult(t, usageRoute(t, "2", 200))
					if i == 2 && (g.Pace == nil || g.Pace.BurnPerHour != 0) {
						t.Error("previous limiter must have a flat forecast")
					}
					time.Sleep(10 * time.Minute)
				}
				rows = tc.extra
				if tc.name != "invalid reset" {
					rows = gemini + "," + rows
				}
				g := weeklyResult(t, usageRoute(t, "2", 200))
				if g.RemainingFraction != 0.2 || g.Pace != nil {
					t.Errorf("unjustified pace: %+v", g.Pace)
				}
				if counts := weeklySampleCounts(t, "ag"); !slices.Equal(counts, tc.counts) {
					t.Errorf("samples %v, want %v", counts, tc.counts)
				}
			})
		})
	}
}

func TestWeeklyPaceOlderRefreshFinishesLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		gate := make(chan struct{})
		st := paceHost(t, func() string {
			calls++
			if calls == 3 {
				<-gate
				return weeklyRows("0.23")
			}
			return weeklyRows([]string{"0.9", "0.6", "", "0.2"}[calls-1])
		})
		for i := 0; i < 2; i++ {
			usageRoute(t, "2", 200)
			time.Sleep(10 * time.Minute)
		}
		older := make(chan []byte, 1)
		go func() { older <- usageRoute(t, "2", 200) }()
		synctest.Wait()
		time.Sleep(time.Second)
		state.Store(newPluginState(st.cfg, nil))
		fresh := weeklyResult(t, usageRoute(t, "2", 200))
		close(gate)
		late := weeklyResult(t, <-older)
		if fresh.Pace == nil || late.RemainingFraction != 0.23 || late.Pace != nil || !slices.Equal(weeklySampleCounts(t, "ag"), []int{3, 3}) {
			t.Fatalf("fresh=%+v late=%+v samples=%v", fresh.Pace, late.Pace, weeklySampleCounts(t, "ag"))
		}
	})
}
