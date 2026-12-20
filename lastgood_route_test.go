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

func lastGoodAntigravityRouteFile() authFile {
	return authFile{Provider: "antigravity", AuthIndex: "ag", Email: "alice@example.test"}
}

func lastGoodAntigravityRouteQuota(now time.Time) apiCallResponse {
	return apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(
		`{"models":{"gemini-pro":{"quotaInfo":{"remainingFraction":0.5,"resetTime":%q}}}}`,
		now.Add(4*time.Hour).UTC().Format(time.RFC3339))}
}

func TestUsageRouteLastGoodRequiresSameProviderScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     authFile
		setScope func(*authFile, string)
		quota    func(time.Time) apiCallResponse
	}{
		{
			name: "Antigravity project",
			file: lastGoodAntigravityRouteFile(),
			setScope: func(file *authFile, scope string) {
				file.ProjectID = scope
			},
			quota: lastGoodAntigravityRouteQuota,
		},
		{
			name: "Codex workspace",
			file: lastGoodRouteFile(),
			setScope: func(file *authFile, scope string) {
				file.IDToken = &codexIdentity{AccountID: scope}
			},
			quota: func(now time.Time) apiCallResponse {
				return lastGoodRouteQuota(25, now.Add(4*time.Hour), now.Add(6*24*time.Hour))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				files := []authFile{tc.file}
				tc.setScope(&files[0], "private-scope-before")
				observed := time.Now()
				response := tc.quota(observed)
				retry := apiCallResponse{StatusCode: http.StatusTooManyRequests}
				st := weeklyHost(t, files, func(_ context.Context, req apiCallRequest) apiCallResponse {
					if req.URL == summaryURL || req.URL == projectURL {
						return retry
					}
					return response
				})
				st.cfg.advanced.UsageTTLSeconds = 1

				live := usageRoute(t, "2", http.StatusOK)
				groups := decodeLastGoodRouteAccount(t, live).Groups
				if len(groups) == 0 || bytes.Contains(live, []byte("private-scope-")) {
					t.Fatalf("want live groups with private scope omitted, got %s", live)
				}
				time.Sleep(2 * time.Second)
				response = retry
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), retry.StatusCode, observed, groups)

				time.Sleep(2 * time.Second)
				tc.setScope(&files[0], "private-scope-after")
				for _, version := range []string{"1", "2"} {
					body := usageRoute(t, version, http.StatusOK)
					requireLastGoodRouteFailure(t, body, retry.StatusCode, time.Time{}, nil)
					if bytes.Contains(body, []byte("private-scope-")) {
						t.Fatalf("contract %q exposed private scope: %s", version, body)
					}
				}
			})
		})
	}
}

func TestUsageRouteLastGoodClearsDisabledAccounts(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		disabled     bool
	}{
		{"status only", "disabled", false},
		{"flag only", "active", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				files := []authFile{lastGoodRouteFile()}
				now := time.Now()
				good := lastGoodRouteQuota(25, now.Add(4*time.Hour), now.Add(6*24*time.Hour))
				retry := apiCallResponse{StatusCode: http.StatusTooManyRequests}
				response := good
				st := weeklyHost(t, files, func(_ context.Context, _ apiCallRequest) apiCallResponse {
					return response
				})
				st.cfg.advanced.UsageTTLSeconds = 1
				requireLastGoodRouteLive(t, usageRoute(t, "2", http.StatusOK), 0.75)

				time.Sleep(2 * time.Second)
				files[0].Status, files[0].Disabled = tc.status, tc.disabled
				response = retry
				body := usageRoute(t, "1", http.StatusOK)
				account := usageAccounts(t, body, 1)[0]
				if account.Status != "disabled" || account.Disabled != tc.disabled {
					t.Fatalf("unexpected v1 status while disabled: %s", body)
				}
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), retry.StatusCode, time.Time{}, nil)

				time.Sleep(2 * time.Second)
				response = good
				usageRoute(t, "2", http.StatusOK)

				time.Sleep(2 * time.Second)
				files[0].Status, files[0].Disabled = "active", false
				response = retry
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), retry.StatusCode, time.Time{}, nil)
			})
		})
	}
}

func TestUsageRouteLastGoodClearsOnAntigravityProjectDenial(t *testing.T) {
	for _, denied := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(denied), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := lastGoodAntigravityRouteFile()
				file.ProjectID = "test-project"
				observed := time.Now()
				base := lastGoodAntigravityRouteQuota(observed)
				projectStatus := http.StatusTooManyRequests
				st := weeklyHost(t, []authFile{file}, func(_ context.Context, req apiCallRequest) apiCallResponse {
					switch req.URL {
					case modelsURL:
						return base
					case projectURL:
						return apiCallResponse{StatusCode: projectStatus}
					default:
						return apiCallResponse{StatusCode: http.StatusTooManyRequests}
					}
				})
				st.cfg.advanced.UsageTTLSeconds = 1
				groups := decodeLastGoodRouteAccount(t, usageRoute(t, "1", http.StatusOK)).Groups
				if len(groups) != 1 {
					t.Fatalf("want one live base group, got %v", groups)
				}

				time.Sleep(2 * time.Second)
				base = apiCallResponse{StatusCode: http.StatusTooManyRequests}
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), base.StatusCode, observed, groups)

				time.Sleep(2 * time.Second)
				projectStatus = denied
				for _, version := range []string{"", "1", "2"} {
					requireLastGoodRouteFailure(t, usageRoute(t, version, http.StatusOK), base.StatusCode, time.Time{}, nil)
				}

				time.Sleep(2 * time.Second)
				projectStatus = http.StatusTooManyRequests
				requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), base.StatusCode, time.Time{}, nil)
			})
		})
	}
}

func TestUsageRouteLastGoodRecomputesAntigravityGroupOnCacheHit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observed := time.Now()
		base := apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(`{"models":{
			"gemini-pro-first":{"quotaInfo":{"remainingFraction":0.2,"resetTime":%q}},
			"gemini-pro-second":{"quotaInfo":{"remainingFraction":0.8,"resetTime":%q}},
			"gemini-pro-third":{"quotaInfo":{"remainingFraction":0.4,"resetTime":%q}}
		}}`,
			observed.Add(15*time.Second).In(time.FixedZone("east", 2*60*60)).Format(time.RFC3339),
			observed.Add(18*time.Second).UTC().Format(time.RFC3339),
			observed.Add(20*time.Second).In(time.FixedZone("west", -5*60*60)).Format(time.RFC3339),
		)}
		calls := 0
		st := weeklyHost(t, []authFile{lastGoodAntigravityRouteFile()}, func(_ context.Context, req apiCallRequest) apiCallResponse {
			if req.URL == modelsURL {
				calls++
				return base
			}
			return apiCallResponse{StatusCode: http.StatusTooManyRequests}
		})
		st.cfg.advanced.UsageTTLSeconds = 10
		if live := usageAccounts(t, usageRoute(t, "1", http.StatusOK), 1)[0]; len(live.Groups) != 1 || len(live.Groups[0].Models) != 3 {
			t.Fatalf("want three live models in one group, got %+v", live)
		}

		checkHistory := func(remaining float64, resetAfter time.Duration, modelIDs ...string) {
			t.Helper()
			body := usageRoute(t, "2", http.StatusOK)
			account := usageAccounts(t, body, 1)[0]
			if account.Error != "provider API failed: 429" || account.Groups == nil || len(account.Groups) != 0 ||
				account.LastGood == nil || !account.LastGood.ObservedAt.Equal(observed) || len(account.LastGood.Groups) != 1 {
				t.Fatalf("want one historical group, got %s", body)
			}
			group := account.LastGood.Groups[0]
			reset, err := time.Parse(time.RFC3339, group.ResetTime)
			var gotIDs []string
			for _, model := range group.Models {
				gotIDs = append(gotIDs, model.ID)
			}
			if err != nil || !reset.Equal(observed.Add(resetAfter)) || group.RemainingFraction != remaining || !reflect.DeepEqual(gotIDs, modelIDs) {
				t.Fatalf("want models %v with %.2f remaining and reset at %s, got %s", modelIDs, remaining, observed.Add(resetAfter), body)
			}
		}

		time.Sleep(11 * time.Second)
		base = apiCallResponse{StatusCode: http.StatusTooManyRequests}
		checkHistory(0.2, 15*time.Second, "gemini-pro-first", "gemini-pro-second", "gemini-pro-third")
		time.Sleep(4 * time.Second)
		checkHistory(0.4, 18*time.Second, "gemini-pro-second", "gemini-pro-third")
		time.Sleep(3 * time.Second)
		checkHistory(0.4, 20*time.Second, "gemini-pro-third")
		time.Sleep(2 * time.Second)
		requireLastGoodRouteFailure(t, usageRoute(t, "2", http.StatusOK), base.StatusCode, time.Time{}, nil)
		if calls != 2 {
			t.Fatalf("got %d upstream base calls, want 2", calls)
		}
	})
}

func TestUsageRouteLastGoodBaseFailureWithLiveWeekly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retry := apiCallResponse{StatusCode: http.StatusTooManyRequests}
		base := retry
		weeklyRemaining := 0.6
		reset := time.Now().Add(6 * 24 * time.Hour).UTC().Format(time.RFC3339)
		st := weeklyHost(t, []authFile{lastGoodAntigravityRouteFile()}, func(_ context.Context, req apiCallRequest) apiCallResponse {
			switch req.URL {
			case modelsURL:
				return base
			case summaryURL:
				return apiCallResponse{StatusCode: http.StatusOK, Body: fmt.Sprintf(
					`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":%g,"resetTime":%q}]}]}`, weeklyRemaining, reset)}
			default:
				t.Errorf("unexpected provider URL: %s", req.URL)
				return apiCallResponse{StatusCode: http.StatusNotFound}
			}
		})
		st.cfg.advanced.UsageTTLSeconds = 1
		cold := usageRoute(t, "1", http.StatusOK)
		requireLastGoodRouteFailure(t, cold, retry.StatusCode, time.Time{}, nil)

		time.Sleep(2 * time.Second)
		observed := time.Now()
		base = lastGoodAntigravityRouteQuota(observed)
		groups := usageAccounts(t, usageRoute(t, "1", http.StatusOK), 1)[0].Groups
		if len(groups) != 1 || groups[0].ID != "pro-models" {
			t.Fatalf("want only base groups in v1, got %+v", groups)
		}

		time.Sleep(2 * time.Second)
		base, weeklyRemaining = retry, 0.3
		body := usageRoute(t, "2", http.StatusOK)
		account := usageAccounts(t, body, 1)[0]
		if account.Error != "provider API failed: 429" || len(account.Groups) != 1 ||
			account.LastGood == nil || !account.LastGood.ObservedAt.Equal(observed) || !reflect.DeepEqual(account.LastGood.Groups, groups) {
			t.Fatalf("want base-only history with one live group, got %s", body)
		}
		weekly := account.Groups[0]
		if weekly.ID != "seven-day" || weekly.RemainingFraction != weeklyRemaining || weekly.ResetTime != reset ||
			bytes.Contains(body, []byte(`"stale":true`)) {
			t.Fatalf("want fresh weekly group, got %s", body)
		}
		warm := usageRoute(t, "1", http.StatusOK)
		if !reflect.DeepEqual(lastGoodRouteV1Fields(t, cold), lastGoodRouteV1Fields(t, warm)) {
			t.Fatalf("v1 changed after recording quota:\ncold %s\nwarm %s", cold, warm)
		}
		if implicit := usageRoute(t, "", http.StatusOK); !bytes.Equal(implicit, warm) {
			t.Fatalf("implicit v1 differs from explicit v1:\nimplicit %s\nexplicit %s", implicit, warm)
		}
	})
}
