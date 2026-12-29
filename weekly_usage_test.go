package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	modelsURL   = "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"
	projectURL  = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota"
	summaryURL  = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	directBody  = `{"models":{"gemini-pro":{"quotaInfo":{"resetTime":"2000-01-01T04:00:00Z"}},"gemini-flash":{"quotaInfo":{"remainingFraction":0.75}}}}`
	projectBody = `{"buckets":[{"modelId":"gemini-flash","remainingFraction":0.4}]}`
)

// Keep the full management request/response path inside synctest's clock.
type quotaTransport func(*http.Request) (any, error)

func (f quotaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	v, err := f(r)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func weeklyHost(t *testing.T, files []authFile, call func(context.Context, apiCallRequest) apiCallResponse, compat ...openAICompatProvider) *pluginState {
	t.Helper()
	resetPaceStore(t)
	cfg := defaultConfig()
	cfg.advanced.ManagementURL = "http://management.test/v0/management"
	t.Setenv(cfg.advanced.ManagementKeyEnv, "test-management")
	saved := httpClient
	t.Cleanup(func() { httpClient = saved })
	httpClient = &http.Client{Timeout: saved.Timeout, Transport: quotaTransport(func(r *http.Request) (any, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/management/api-keys":
			return json.RawMessage(`{"api-keys":["test-client"]}`), nil
		case "GET /v0/management/auth-files":
			return authFilesResponse{Files: files}, nil
		case "GET /v0/management/openai-compatibility":
			return openAICompatResponse{Providers: compat}, nil
		case "GET /v0/management/routing/strategy":
			return json.RawMessage(`{"strategy":"fill-first"}`), nil
		case "POST /v0/management/api-call":
			var req apiCallRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			return call(r.Context(), req), nil
		default:
			t.Errorf("unexpected management request: %s %s", r.Method, r.URL)
			return nil, fmt.Errorf("unexpected request")
		}
	})}
	return installState(t, cfg)
}

func usageRoute(t *testing.T, version string, status int) []byte {
	t.Helper()
	h := http.Header{"Authorization": {"Bearer test-client"}}
	if version != "" {
		h.Set(contractHeader, version)
	}
	request, err := json.Marshal(pluginapi.ManagementRequest{Path: routeUsage, Headers: h})
	if err != nil {
		t.Error(err)
		return nil
	}
	raw, err := handleResourceRequest(request)
	var env envelope
	var resp pluginapi.ManagementResponse
	if err != nil || json.Unmarshal(raw, &env) != nil || json.Unmarshal(env.Result, &resp) != nil || resp.StatusCode != status {
		t.Errorf("usage %q: want HTTP %d, got %s (%v)", version, status, raw, err)
		return nil
	}
	return resp.Body
}

func baseResponse(name string, req apiCallRequest) apiCallResponse {
	switch req.URL {
	case modelsURL:
		if name == "direct" {
			return apiCallResponse{StatusCode: 200, Body: directBody}
		}
	case projectURL:
		if name == "fallback" {
			return apiCallResponse{StatusCode: 200, Body: projectBody}
		}
	}
	return apiCallResponse{StatusCode: 403, Body: ""}
}

// Raw HTTP bodies captured on origin/main aa51d92c838009aef9f2fe6fd021f0ace6748f59.
func TestAntigravityUsageV1Bytes(t *testing.T) {
	for _, name := range []string{"direct", "fallback", "error"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := authFile{Provider: "antigravity", AuthIndex: "ag"}
				if name != "direct" {
					file.ProjectID = " project-1 "
				}
				summaries := 0
				weeklyHost(t, []authFile{file}, func(_ context.Context, req apiCallRequest) apiCallResponse {
					if req.URL == summaryURL {
						summaries++
						return apiCallResponse{StatusCode: 200, Body: weeklyBody}
					}
					return baseResponse(name, req)
				})
				path := "testdata/usage-v1-" + name + ".json"
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range []string{"", "1"} {
					if got := usageRoute(t, v, 200); !bytes.Equal(got, want) {
						t.Errorf("contract %q: got %s, want %s", v, got, want)
					}
				}
				base := usageAccounts(t, want, 1)[0]
				account := usageAccounts(t, usageRoute(t, "2", 200), 1)[0]
				wantWeekly := quotaGroup{ID: "seven-day", Label: "7d Weekly", RemainingFraction: 0.3, ResetTime: "2000-01-07T00:00:00Z", Models: []quotaModel{
					{ID: "gemini-weekly", DisplayName: "gemini-weekly", RemainingFraction: 0.3, ResetTime: "2000-01-07T00:00:00Z"},
					{ID: "3p-weekly", DisplayName: "3p-weekly", RemainingFraction: 0.6},
				}}
				if summaries != 1 || account.Error != base.Error || !reflect.DeepEqual(account.Groups, append(base.Groups, wantWeekly)) {
					t.Errorf("v2 summaries=%d error=%q groups=%+v", summaries, account.Error, account.Groups)
				}
			})
		})
	}
}

const weeklyBody = `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.3,"resetTime":"2000-01-07T00:00:00Z"},{"bucketId":"3p-weekly","remainingFraction":0.6}]}]}`

func usageAccounts(t *testing.T, body []byte, count int) []usageAccount {
	t.Helper()
	var doc usageDocument
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Accounts) != count {
		t.Fatalf("want %d accounts: %s (%v)", count, body, err)
	}
	return doc.Accounts
}

func weeklySampleCounts(t *testing.T, authIndex string) []int {
	t.Helper()
	paceStore.mu.Lock()
	defer paceStore.mu.Unlock()
	var counts []int
	for key, series := range paceStore.series {
		if key.authIndex != authIndex {
			continue
		}
		if key.group == "seven-day" {
			t.Error("aggregate series recorded")
		}
		if key.weeklyBucket != "" {
			counts = append(counts, len(series))
		}
	}
	slices.Sort(counts)
	return counts
}

func TestWeeklyBudgetAfterAllBaseReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := []authFile{{Provider: "antigravity", AuthIndex: "a"}, {Provider: "antigravity", AuthIndex: "b"}, {Provider: "antigravity", AuthIndex: "c"}, {Provider: "claude", AuthIndex: "claude"}}
		var calls []string
		weeklyHost(t, files, func(ctx context.Context, r apiCallRequest) apiCallResponse {
			if r.URL == summaryURL {
				calls = append(calls, "weekly:"+r.AuthIndex)
				if r.AuthIndex == "a" {
					time.Sleep(time.Second)
					return apiCallResponse{StatusCode: 200, Body: weeklyBody}
				}
				<-ctx.Done()
				return apiCallResponse{StatusCode: 200, Body: weeklyBody} // Even a transport returning success after cancellation cannot publish it.
			}
			calls = append(calls, "base:"+r.AuthIndex)
			if r.AuthIndex == "claude" {
				return apiCallResponse{StatusCode: 200, Body: anthropicLimitsSample}
			}
			if r.AuthIndex == "c" {
				time.Sleep(19 * time.Second)
			} else {
				time.Sleep(20 * time.Second)
			}
			return apiCallResponse{StatusCode: 200, Body: directBody}
		})
		start := time.Now()
		first := make(chan []byte, 1)
		go func() { first <- usageRoute(t, "1", 200) }()
		synctest.Wait() // The base fetch is in progress. The waiter must survive beyond 60s.
		second := usageRoute(t, "2", 200)
		bodies := [][]byte{<-first, second}
		if got := time.Since(start); got != 61*time.Second {
			t.Errorf("59s base + 2s total weekly: got %s", got)
		}
		if !slices.Equal(calls, []string{"base:a", "base:b", "base:c", "base:claude", "weekly:a", "weekly:b"}) {
			t.Errorf("request order: %v", calls)
		}
		if counts := weeklySampleCounts(t, "a"); !slices.Equal(counts, []int{1, 1}) || len(weeklySampleCounts(t, "b")) != 0 {
			t.Errorf("only the first summary should be sampled: %v", counts)
		}
		for i, body := range bodies {
			accounts := usageAccounts(t, body, 4)
			for index, a := range accounts[:3] {
				want := 2
				// v2 retains the timely first summary only.
				if i == 1 && index == 0 {
					want = 3
				}
				if a.Error != "" || len(a.Groups) != want || a.Groups[1].ID != "flash-models" {
					t.Fatalf("base lost or late weekly published: %+v", a)
				}
			}
			if a := accounts[3]; a.Error != "" || len(a.Groups) == 0 || a.Groups[0].RemainingFraction != 0.73 {
				t.Fatalf("Claude quota lost: %+v", a)
			}
		}
		time.Sleep(time.Second)
		if got := usageRoute(t, "2", 200); !bytes.Equal(second, got) {
			t.Errorf("late change: %s", got)
		}
	})
}

func TestTruncatedBaseDoesNotPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := []authFile{{Provider: "antigravity", AuthIndex: "a"}, {Provider: "antigravity", AuthIndex: "b"}, {Provider: "claude", AuthIndex: "c"}}
		blocked := true
		summaries := 0
		st := weeklyHost(t, files, func(ctx context.Context, r apiCallRequest) apiCallResponse {
			if r.URL == summaryURL {
				summaries++
				return apiCallResponse{StatusCode: 200, Body: weeklyBody}
			}
			if r.AuthIndex == "c" {
				if blocked {
					<-ctx.Done()
					return apiCallResponse{StatusCode: 503, Body: ""}
				}
				return apiCallResponse{StatusCode: 200, Body: anthropicLimitsSample}
			}
			if blocked {
				time.Sleep(20 * time.Second)
			}
			return apiCallResponse{StatusCode: 200, Body: directBody}
		})
		start := time.Now()
		usageRoute(t, "2", 502)
		if elapsed := time.Since(start); elapsed != 60*time.Second {
			t.Errorf("base budget = %s", elapsed)
		}
		if _, _, ok := st.cache.get("usage"); ok || summaries != 0 || len(paceStore.series) != 0 || len(st.lastGood.entries) != 0 {
			t.Errorf("truncated refresh: cached=%v summaries=%d sampled=%d lastGood=%d", ok, summaries, len(paceStore.series), len(st.lastGood.entries))
		}
		blocked = false
		accounts := usageAccounts(t, usageRoute(t, "1", 200), 3)
		if accounts[2].Error != "" || len(accounts[2].Groups) == 0 || summaries != 2 || len(paceStore.samples("a", "pro-models")) != 1 {
			t.Fatalf("retry: %+v summaries=%d", accounts[2], summaries)
		}
	})
}

func TestWeeklyMixedContractFlightAndReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var bases, summaries int
		gate := make(chan struct{})
		st := weeklyHost(t, []authFile{{Provider: "antigravity", AuthIndex: "ag"}}, func(_ context.Context, r apiCallRequest) apiCallResponse {
			if r.URL == summaryURL {
				summaries++
				<-gate
				if summaries == 1 {
					return apiCallResponse{StatusCode: 200, Body: weeklyBody}
				}
				return apiCallResponse{StatusCode: 403, Body: ""}
			}
			bases++
			return baseResponse("direct", r)
		})
		var pending [3]chan []byte
		for i, version := range []string{"2", "", "1"} {
			pending[i] = make(chan []byte, 1)
			go func(out chan<- []byte, v string) { out <- usageRoute(t, v, 200) }(pending[i], version)
			synctest.Wait()
		}
		close(gate)
		bodies := [][]byte{<-pending[0], <-pending[1], <-pending[2]}
		if bases != 1 || summaries != 1 || len(paceStore.samples("ag", "pro-models")) != 1 {
			t.Fatalf("bases=%d summaries=%d", bases, summaries)
		}
		if counts := weeklySampleCounts(t, "ag"); !slices.Equal(counts, []int{1, 1}) {
			t.Errorf("shared weekly samples: %v", counts)
		}
		if !bytes.Equal(bodies[1], bodies[2]) || len(usageAccounts(t, bodies[1], 1)[0].Groups) != 2 || len(usageAccounts(t, bodies[0], 1)[0].Groups) != 3 {
			t.Error("weekly group must be exclusive to v2")
		}
		time.Sleep(time.Duration(st.cfg.advanced.UsageTTLSeconds+1) * time.Second)
		account := usageAccounts(t, usageRoute(t, "2", 200), 1)[0]
		if bases != 2 || summaries != 2 || len(account.Groups) != 2 || account.Error != "" {
			t.Fatalf("replacement: bases=%d summaries=%d account=%+v", bases, summaries, account)
		}
	})
}

func TestWeeklyPassthrough(t *testing.T) {
	for _, base := range []string{"direct", "fallback"} {
		for _, tc := range []struct {
			name     string
			response apiCallResponse
			advanced string
			wantUA   string
		}{
			{"denied", apiCallResponse{StatusCode: 403, Body: weeklyBody}, `{}`, "antigravity/cli/1.5.29"},
			{"throttled", apiCallResponse{StatusCode: 429, Body: weeklyBody}, `{"antigravity_user_agent":"   "}`, "antigravity/cli/1.5.29"},
			{"malformed", apiCallResponse{StatusCode: 200, Body: `{"groups":`}, `{"antigravity_user_agent":" antigravity/cli/2.0.0 "}`, "antigravity/cli/2.0.0"},
			{"empty", apiCallResponse{StatusCode: 200, Body: `{"groups":[{"buckets":[{"window":"5h","remainingFraction":0.7}]}]}`}, `{}`, "antigravity/cli/1.5.29"},
		} {
			t.Run(base+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					file := authFile{Provider: "antigravity", AuthIndex: "ag"}
					wantBody := "{}"
					if base == "fallback" {
						file.ProjectID = " project-1 "
						wantBody = `{"project":"project-1"}`
					}
					var calls []apiCallRequest
					st := weeklyHost(t, []authFile{file}, func(_ context.Context, r apiCallRequest) apiCallResponse {
						calls = append(calls, r)
						if r.URL == summaryURL {
							return tc.response
						}
						return baseResponse(base, r)
					})
					raw, err := json.Marshal(map[string]string{"advanced": tc.advanced})
					if err != nil {
						t.Fatal(err)
					}
					cfg, err := parseConfig(raw)
					if err != nil {
						t.Fatal(err)
					}
					st.cfg.advanced.AntigravityUserAgent = cfg.advanced.AntigravityUserAgent
					want, err := os.ReadFile("testdata/usage-v1-" + base + ".json")
					if err != nil {
						t.Fatal(err)
					}
					v2 := usageAccounts(t, usageRoute(t, "2", 200), 1)[0]
					checkWeeklyRequests(t, calls, wantBody, tc.wantUA)
					if v2.Error != "" || !reflect.DeepEqual(v2.Groups, usageAccounts(t, want, 1)[0].Groups) {
						t.Errorf("v2 lost base: %+v", v2)
					}
					if got := usageRoute(t, "1", 200); !bytes.Equal(got, want) {
						t.Errorf("v1 changed: %s", got)
					}
				})
			})
		}
	}
}

func checkWeeklyRequests(t *testing.T, calls []apiCallRequest, body, ua string) {
	t.Helper()
	want := 2
	if body != "{}" {
		want = 3
	}
	if len(calls) != want {
		t.Fatalf("got %d calls, want %d: %+v", len(calls), want, calls)
	}
	if calls[0].URL != modelsURL || calls[0].Header["User-Agent"] != "antigravity/1.11.5 windows/amd64" {
		t.Errorf("model request: %+v", calls[0])
	}
	if want == 3 && (calls[1].URL != projectURL || calls[1].Header["User-Agent"] != "") {
		t.Errorf("project request: %+v", calls[1])
	}
	r := calls[want-1]
	headers := map[string]string{"Authorization": "Bearer $TOKEN$", "Content-Type": "application/json", "User-Agent": ua}
	if r.URL != summaryURL || r.AuthIndex != "ag" || r.Method != "POST" || r.Data != body || !reflect.DeepEqual(r.Header, headers) {
		t.Errorf("summary request: %+v, want body %s headers %v", r, body, headers)
	}
}
