package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

func lastGoodRouteFile() authFile {
	return authFile{Provider: "codex", AuthIndex: "codex-index", ID: "codex-id", Name: "codex.json", Email: "alice@example.test"}
}

func lastGoodRouteQuota(used int, primaryReset, secondaryReset time.Time) apiCallResponse {
	return apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(`{"rate_limit":{
		"primary_window":{"used_percent":%d,"reset_at":%d,"limit_window_seconds":18000},
		"secondary_window":{"used_percent":50,"reset_at":%d,"limit_window_seconds":604800}}}`,
		used, primaryReset.Unix(), secondaryReset.Unix())}
}

type lastGoodRouteAccount struct {
	Error    string           `json:"error"`
	Groups   []map[string]any `json:"groups"`
	LastGood json.RawMessage  `json:"lastGood"`
}

func decodeLastGoodRouteAccount(t *testing.T, body []byte) lastGoodRouteAccount {
	t.Helper()
	var doc struct {
		Accounts []lastGoodRouteAccount `json:"accounts"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Accounts) != 1 {
		t.Fatalf("want one usage account, got %s (%v)", body, err)
	}
	return doc.Accounts[0]
}

func requireLastGoodRouteLive(t *testing.T, body []byte, remaining float64) []map[string]any {
	t.Helper()
	a := decodeLastGoodRouteAccount(t, body)
	if a.Error != "" || a.LastGood != nil || len(a.Groups) != 2 || a.Groups[0]["remainingFraction"] != remaining {
		t.Fatalf("want live groups with %.2f remaining, got %s", remaining, body)
	}
	return a.Groups
}

func requireLastGoodRouteFailure(t *testing.T, body []byte, status int, observed time.Time, groups []map[string]any) {
	t.Helper()
	a := decodeLastGoodRouteAccount(t, body)
	if a.Error != fmt.Sprintf("provider API failed: %d", status) || a.Groups == nil || len(a.Groups) != 0 {
		t.Fatalf("want error for %d and groups: [], got %s", status, body)
	}
	if len(groups) == 0 {
		if a.LastGood != nil {
			t.Fatalf("unexpected lastGood: %s", a.LastGood)
		}
		return
	}
	var history struct {
		Groups     []map[string]any `json:"groups"`
		ObservedAt string           `json:"observedAt"`
	}
	decoder := json.NewDecoder(bytes.NewReader(a.LastGood))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&history); err != nil ||
		history.ObservedAt != observed.UTC().Format(time.RFC3339) || !reflect.DeepEqual(history.Groups, groups) {
		t.Fatalf("lastGood = %s (%v), want groups %v observed at %s", a.LastGood, err, groups, observed)
	}
}

func lastGoodRouteV1Fields(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "generatedAt")
	return doc
}

func TestUsageRouteLastGoodContract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		response := apiCallResponse{StatusCode: http.StatusTooManyRequests}
		var observed time.Time
		st := weeklyHost(t, []authFile{lastGoodRouteFile()}, func(_ context.Context, _ apiCallRequest) apiCallResponse {
			if response.StatusCode == http.StatusOK {
				time.Sleep(time.Second)
				observed = time.Now()
			}
			return response
		})
		st.cfg.advanced.UsageTTLSeconds = 1
		cold := usageRoute(t, "1", http.StatusOK)
		requireLastGoodRouteFailure(t, cold, response.StatusCode, time.Time{}, nil)
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, time.Time{}, nil)

		primaryReset := time.Now().Add(4 * time.Hour)
		secondaryReset := time.Now().Add(6 * 24 * time.Hour)
		for _, used := range []int{10, 20, 25} {
			time.Sleep(8 * time.Minute)
			response = lastGoodRouteQuota(used, primaryReset, secondaryReset)
			usageRoute(t, "2", http.StatusOK)
		}
		// Prime enough samples for live pace so the historical comparison
		// below detects any accidental addition of pace to lastGood.
		live := requireLastGoodRouteLive(t, usageRoute(t, "2", http.StatusOK), 0.75)
		if live[0]["pace"] == nil {
			t.Fatal("expected pace on the live quota before the failure")
		}
		groups := requireLastGoodRouteLive(t, usageRoute(t, "1", http.StatusOK), 0.75)
		for _, status := range []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			time.Sleep(2 * time.Second)
			response = apiCallResponse{StatusCode: status}
			requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), status, observed, groups)
		}

		// Repeat the cold status so the v1 documents differ only in time.
		time.Sleep(2 * time.Second)
		response = apiCallResponse{StatusCode: http.StatusTooManyRequests}
		warm := usageRoute(t, "1", http.StatusOK)
		requireLastGoodRouteFailure(t, warm, response.StatusCode, time.Time{}, nil)
		if !reflect.DeepEqual(lastGoodRouteV1Fields(t, cold), lastGoodRouteV1Fields(t, warm)) {
			t.Fatalf("v1 changed after recording quota:\ncold %s\nwarm %s", cold, warm)
		}
		if implicit := usageRoute(t, "", http.StatusOK); !bytes.Equal(implicit, warm) {
			t.Fatalf("implicit v1 differs from explicit v1:\nimplicit %s\nexplicit %s", implicit, warm)
		}

		time.Sleep(2 * time.Second)
		response = lastGoodRouteQuota(50, primaryReset, secondaryReset)
		requireLastGoodRouteLive(t, usageRoute(t, "2", http.StatusOK), 0.5)
		groups = requireLastGoodRouteLive(t, usageRoute(t, "1", http.StatusOK), 0.5)
		time.Sleep(2 * time.Second)
		response = apiCallResponse{StatusCode: http.StatusBadGateway}
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, observed, groups)
	})
}

func TestUsageRouteLastGoodRequiresTemporaryFailureAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		file        authFile
		replacement string
		status      int
	}{
		{"unauthorized", lastGoodRouteFile(), "", http.StatusUnauthorized},
		{"forbidden", lastGoodRouteFile(), "", http.StatusForbidden},
		{"index only", authFile{Provider: "codex", AuthIndex: "codex-index"}, "", http.StatusTooManyRequests},
		{"replaced email", lastGoodRouteFile(), "bob@example.test", http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				files := []authFile{tc.file}
				now := time.Now()
				response := lastGoodRouteQuota(25, now.Add(4*time.Hour), now.Add(6*24*time.Hour))
				st := weeklyHost(t, files, func(_ context.Context, _ apiCallRequest) apiCallResponse {
					return response
				})
				st.cfg.advanced.UsageTTLSeconds = 1
				requireLastGoodRouteLive(t, usageRoute(t, "2", http.StatusOK), 0.75)

				time.Sleep(2 * time.Second)
				if tc.replacement != "" {
					files[0].Email = tc.replacement
				}
				response = apiCallResponse{StatusCode: tc.status}
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), tc.status, time.Time{}, nil)
			})
		})
	}
}

func TestUsageRouteLastGoodDropsExpiredWindowsOnCacheHit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observed := time.Now()
		response := lastGoodRouteQuota(25, observed.Add(15*time.Second), observed.Add(18*time.Second))
		calls := 0
		st := weeklyHost(t, []authFile{lastGoodRouteFile()}, func(_ context.Context, _ apiCallRequest) apiCallResponse {
			calls++
			return response
		})
		st.cfg.advanced.UsageTTLSeconds = 10
		groups := requireLastGoodRouteLive(t, usageRoute(t, "1", http.StatusOK), 0.75)

		time.Sleep(11 * time.Second)
		response = apiCallResponse{StatusCode: http.StatusTooManyRequests}
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, observed, groups)
		time.Sleep(5 * time.Second)
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, observed, groups[1:])
		time.Sleep(3 * time.Second)
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, time.Time{}, nil)
		if calls != 2 {
			t.Fatalf("got %d upstream quota calls, want 2", calls)
		}
	})
}

func TestUsageRouteLastGoodExpiresAtRetentionLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured int
		maxAge     time.Duration
	}{
		{"default", 0, 24 * time.Hour},
		{"configured", 20, 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				observed := time.Now()
				response := lastGoodRouteQuota(25, observed.Add(48*time.Hour), observed.Add(6*24*time.Hour))
				calls := 0
				st := weeklyHost(t, []authFile{lastGoodRouteFile()}, func(_ context.Context, _ apiCallRequest) apiCallResponse {
					calls++
					return response
				})
				st.cfg.advanced.UsageTTLSeconds = 10
				if tc.configured != 0 {
					st.cfg.advanced.LastGoodMaxAgeSeconds = tc.configured
				}
				groups := requireLastGoodRouteLive(t, usageRoute(t, "1", http.StatusOK), 0.75)

				time.Sleep(tc.maxAge - time.Second)
				response = apiCallResponse{StatusCode: http.StatusTooManyRequests}
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, observed, groups)
				time.Sleep(2 * time.Second)
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), response.StatusCode, time.Time{}, nil)
				if calls != 2 {
					t.Fatalf("got %d upstream quota calls, want 2", calls)
				}
			})
		})
	}
}
