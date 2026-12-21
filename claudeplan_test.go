package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type claudePlanTestServer struct {
	mu        sync.Mutex
	files     []authFile
	bodies    map[string]string
	statuses  map[string]int
	blocks    map[string]<-chan struct{}
	started   chan struct{}
	startOnce sync.Once
	downloads []string
}

func (s *claudePlanTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/auth-files":
		s.mu.Lock()
		files := append([]authFile(nil), s.files...)
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(authFilesResponse{Files: files})
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/auth-files/download":
		name := r.URL.Query().Get("name")
		s.mu.Lock()
		s.downloads = append(s.downloads, name)
		status := s.statuses[name]
		body, ok := s.bodies[name]
		block := s.blocks[name]
		s.mu.Unlock()
		if s.started != nil {
			s.startOnce.Do(func() { close(s.started) })
		}
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		if ok {
			_, _ = io.WriteString(w, body)
		}
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/routing/strategy":
		_, _ = io.WriteString(w, `{"strategy":"round-robin"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/openai-compatibility":
		_, _ = io.WriteString(w, `{"openai-compatibility":[]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v0/management/api-call":
		var req apiCallRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(apiCallResponse{
			StatusCode: http.StatusOK,
			Body:       `{"five_hour":{"utilization":12}}`,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newClaudePlanTestConfig(t *testing.T, s *claudePlanTestServer) pluginConfig {
	t.Helper()
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	t.Setenv("PI_BRIDGE_CLAUDE_PLAN_KEY", "claude-plan-management-key")
	cfg := defaultConfig()
	cfg.advanced.ManagementURL = server.URL + "/v0/management"
	cfg.advanced.ManagementKeyEnv = "PI_BRIDGE_CLAUDE_PLAN_KEY"
	return cfg
}

func claudePlanDownloads(s *claudePlanTestServer) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.downloads...)
}

func TestClaudePlanMapping(t *testing.T) {
	for _, tc := range []struct {
		name, organization, tier, want string
	}{
		{name: "max 20x", organization: "claude_max", tier: "default_claude_max_20x", want: "max20x"},
		{name: "max 5x", organization: "claude_max", tier: "default_claude_max_5x", want: "max5x"},
		{name: "pro", organization: "claude_pro", tier: "default_claude_ai", want: "pro"},
		{name: "max unknown tier", organization: "claude_max", tier: "default_claude_unknown", want: ""},
		{name: "unknown organization", organization: "claude_team", tier: "default_claude_ai", want: ""},
		{name: "empty fields", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapClaudePlan(tc.organization, tc.tier); got != tc.want {
				t.Fatalf("mapClaudePlan(%q, %q) = %q, want %q", tc.organization, tc.tier, got, tc.want)
			}
		})
	}
}

func TestUsageClaudePlanTypeIsV2Only(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files: []authFile{
			{AuthIndex: "max", Name: "claude-max.json", Provider: "claude", LastRefresh: "one"},
			{AuthIndex: "pro", Name: "claude-pro.json", Provider: "claude", LastRefresh: "one"},
		},
		bodies: map[string]string{
			"claude-max.json": `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x","access_token":"claude-secret-max"}`,
			"claude-pro.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai","access_token":"claude-secret-pro"}`,
		},
	}
	cfg := newClaudePlanTestConfig(t, s)
	installState(t, cfg)

	v1 := serveUsage(t, cfg, nil, contractV1)
	v2 := serveUsage(t, cfg, nil, contractLatest)
	v1Again := serveUsage(t, cfg, nil, contractV1)
	if !bytes.Equal(v1, v1Again) || bytes.Contains(v1, []byte(`"planType"`)) || strings.Contains(string(v1), "claude-secret") {
		t.Fatalf("v1 changed or carries planType: %s", v1)
	}
	var doc usageDocument
	if err := json.Unmarshal(v2, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Accounts) != 2 || doc.Accounts[0].PlanType != "max20x" || doc.Accounts[1].PlanType != "pro" {
		t.Fatalf("Claude plan types = %+v", doc.Accounts)
	}
	if strings.Contains(string(v2), "claude-secret") || len(claudePlanDownloads(s)) != 2 {
		t.Fatalf("v2 leaked auth data or downloaded the wrong number of files: %s, %v", v2, claudePlanDownloads(s))
	}
}

func TestClaudePlanCacheUsesLastRefreshAndAge(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files: []authFile{{AuthIndex: "claude", Name: "claude.json", Provider: "claude", LastRefresh: "one", UpdatedAt: "request-one"}},
		bodies: map[string]string{
			"claude.json": `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}`,
		},
	}
	cfg := newClaudePlanTestConfig(t, s)
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	cfg.claudePlans.now = clock.Now
	for i := 0; i < 2; i++ {
		if _, err := buildUsage(context.Background(), cfg); err != nil {
			t.Fatalf("buildUsage %d: %v", i, err)
		}
	}
	if got := len(claudePlanDownloads(s)); got != 1 {
		t.Fatalf("same last_refresh downloaded %d times, want 1", got)
	}
	s.mu.Lock()
	s.files[0].UpdatedAt = "request-two"
	s.bodies["claude.json"] = `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`
	s.mu.Unlock()
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 1 || doc.usageMetadata.claudePlans[0] != "max20x" {
		t.Fatalf("changed updated_at refreshed plan: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
	}
	s.mu.Lock()
	s.files[0].LastRefresh = "two"
	s.mu.Unlock()
	doc, err = buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 2 || doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("changed last_refresh did not refresh plan: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
	}
	clock.Advance(claudePlanCacheMaxAge + time.Second)
	s.mu.Lock()
	s.bodies["claude.json"] = `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_5x"}`
	s.mu.Unlock()
	doc, err = buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 3 || doc.usageMetadata.claudePlans[0] != "max5x" {
		t.Fatalf("expired last_refresh entry did not refresh plan: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
	}
}

func TestClaudePlanDownloadFailureLeavesUsageUsable(t *testing.T) {
	resetPaceStore(t)
	const secret = "claude-secret-failure"
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{name: "500", status: http.StatusInternalServerError, body: `{"error":"` + secret + `"}`},
		{name: "non-json", status: http.StatusOK, body: `not json ` + secret},
		{name: "oversized", status: http.StatusOK, body: `{"organization_type":"claude_pro","padding":"` + strings.Repeat("x", metaAuthFileLimit) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &claudePlanTestServer{
				files:    []authFile{{AuthIndex: "claude", Name: "failure.json", Provider: "claude", LastRefresh: tc.name}},
				bodies:   map[string]string{"failure.json": tc.body},
				statuses: map[string]int{"failure.json": tc.status},
			}
			cfg := newClaudePlanTestConfig(t, s)
			_, err := cfg.downloadClaudePlan(context.Background(), "failure.json")
			if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "failure.json") {
				t.Fatalf("download error leaked data: %v", err)
			}
			doc, err := buildUsage(context.Background(), cfg)
			if err != nil || len(doc.Accounts) != 1 {
				t.Fatalf("usage failed after plan download error: doc=%+v err=%v", doc, err)
			}
			if len(doc.usageMetadata.claudePlans) != 0 {
				t.Fatalf("failed download produced plan metadata: %v", doc.usageMetadata.claudePlans)
			}
			encoded, _ := json.Marshal(doc)
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("usage document leaked auth data: %s", encoded)
			}
		})
	}
}

func TestClaudePlanNegativeCacheExpires(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:    []authFile{{AuthIndex: "claude", Name: "negative.json", Provider: "claude", LastRefresh: "one"}},
		bodies:   map[string]string{"negative.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
		statuses: map[string]int{"negative.json": http.StatusInternalServerError},
	}
	cfg := newClaudePlanTestConfig(t, s)
	clock := &fakeClock{now: time.Unix(2_000_000, 0)}
	cfg.claudePlans.now = clock.Now
	if _, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.statuses["negative.json"] = http.StatusOK
	s.mu.Unlock()
	if doc, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	} else if len(doc.usageMetadata.claudePlans) != 0 {
		t.Fatalf("negative cache returned a plan early: %v", doc.usageMetadata.claudePlans)
	}
	if got := len(claudePlanDownloads(s)); got != 1 {
		t.Fatalf("negative cache retried early, downloads = %d", got)
	}
	clock.Advance(claudePlanNegativeCacheAge + time.Second)
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 2 || doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("negative cache did not expire: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
	}
}

func TestClaudePlanFailedRefreshKeepsKnownPlan(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:    []authFile{{AuthIndex: "claude", Name: "stale.json", Provider: "claude", LastRefresh: "one"}},
		bodies:   map[string]string{"stale.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
		statuses: map[string]int{"stale.json": http.StatusOK},
	}
	cfg := newClaudePlanTestConfig(t, s)
	clock := &fakeClock{now: time.Unix(2_500_000, 0)}
	cfg.claudePlans.now = clock.Now
	if doc, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	} else if doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("initial plan = %v", doc.usageMetadata.claudePlans)
	}
	clock.Advance(claudePlanCacheMaxAge + time.Second)
	s.mu.Lock()
	s.statuses["stale.json"] = http.StatusInternalServerError
	s.mu.Unlock()
	if doc, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	} else if doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("failed refresh hid the known plan: %v", doc.usageMetadata.claudePlans)
	}
	if doc, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	} else if doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("negative retry hid the known plan: %v", doc.usageMetadata.claudePlans)
	}
	if got := len(claudePlanDownloads(s)); got != 2 {
		t.Fatalf("negative cache retried too soon, downloads = %d", got)
	}
	clock.Advance(claudePlanNegativeCacheAge + time.Second)
	s.mu.Lock()
	s.statuses["stale.json"] = http.StatusOK
	s.bodies["stale.json"] = `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_5x"}`
	s.mu.Unlock()
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 3 || doc.usageMetadata.claudePlans[0] != "max5x" {
		t.Fatalf("negative retry did not refresh: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
	}
}

func TestClaudePlanDownloadTimeoutKeepsUsageUsable(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:  []authFile{{AuthIndex: "claude", Name: "blocked.json", Provider: "claude", LastRefresh: "one"}},
		bodies: map[string]string{"blocked.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
		blocks: map[string]<-chan struct{}{"blocked.json": make(chan struct{})},
	}
	cfg := newClaudePlanTestConfig(t, s)
	started := time.Now()
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildUsage: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= claudePlanDownloadTimeout+time.Second {
		t.Fatalf("blocked plan download exceeded its budget: %v", elapsed)
	}
	if len(doc.usageMetadata.claudePlans) != 0 || len(doc.Accounts) != 1 {
		t.Fatalf("timeout produced a plan or dropped the account: metadata=%v accounts=%+v", doc.usageMetadata.claudePlans, doc.Accounts)
	}
}

func TestClaudePlanCancelledBuildSkipsCacheWrite(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:   []authFile{{AuthIndex: "claude", Name: "cancelled.json", Provider: "claude", LastRefresh: "one"}},
		bodies:  map[string]string{"cancelled.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
		blocks:  map[string]<-chan struct{}{"cancelled.json": make(chan struct{})},
		started: make(chan struct{}),
	}
	cfg := newClaudePlanTestConfig(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_, _ = buildUsage(ctx, cfg)
		close(done)
	}()
	select {
	case <-s.started:
		cancel()
	case <-time.After(time.Second):
		cancel()
		t.Fatal("Claude plan download did not start")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled build did not finish")
	}
	cfg.claudePlans.mu.Lock()
	defer cfg.claudePlans.mu.Unlock()
	if len(cfg.claudePlans.entries) != 0 {
		t.Fatalf("cancelled build wrote a cache entry: %v", cfg.claudePlans.entries)
	}
}

func TestClaudeRuntimeOnlyFileSkipsPlanDownload(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:  []authFile{{AuthIndex: "runtime", Name: "runtime.json", Provider: "claude", RuntimeOnly: true, LastRefresh: "one"}},
		bodies: map[string]string{"runtime.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
	}
	cfg := newClaudePlanTestConfig(t, s)
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Accounts) != 1 || len(doc.usageMetadata.claudePlans) != 0 || len(claudePlanDownloads(s)) != 0 {
		t.Fatalf("runtime-only Claude file was downloaded or received a plan: doc=%+v downloads=%v", doc, claudePlanDownloads(s))
	}
}

func TestClaudePlanMixedRowsKeepTheirIndexes(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files: []authFile{
			{AuthIndex: "codex", Provider: "codex", IDToken: &codexIdentity{PlanType: "pro"}},
			{AuthIndex: "max", Name: "max.json", Provider: "claude", LastRefresh: "max"},
			{AuthIndex: "other", Provider: "unknown"},
			{AuthIndex: "pro", Name: "pro.json", Provider: "claude", LastRefresh: "pro"},
		},
		bodies: map[string]string{
			"max.json": `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}`,
			"pro.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`,
		},
	}
	cfg := newClaudePlanTestConfig(t, s)
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if doc.codexPlans[0] != "pro" || doc.claudePlans[1] != "max20x" || doc.claudePlans[3] != "pro" {
		t.Fatalf("plan indexes = codex=%v Claude=%v", doc.codexPlans, doc.claudePlans)
	}
	if len(doc.Accounts) != 4 || doc.Accounts[2].Supported {
		t.Fatalf("mixed account rows = %+v", doc.Accounts)
	}
}

func TestClaudePlan404LeavesUsageUsable(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:    []authFile{{AuthIndex: "removed", Name: "removed.json", Provider: "claude", LastRefresh: "one"}},
		statuses: map[string]int{"removed.json": http.StatusNotFound},
	}
	cfg := newClaudePlanTestConfig(t, s)
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil || len(doc.Accounts) != 1 || len(doc.usageMetadata.claudePlans) != 0 {
		t.Fatalf("removed file failed usage or received a plan: doc=%+v err=%v", doc, err)
	}
}

func TestClaudePlanCachePrunesRemovedFiles(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:  []authFile{{AuthIndex: "claude", Name: "old.json", Provider: "claude", LastRefresh: "one"}},
		bodies: map[string]string{"old.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
	}
	cfg := newClaudePlanTestConfig(t, s)
	if _, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.claudePlans.mu.Lock()
	if len(cfg.claudePlans.entries) != 1 {
		cfg.claudePlans.mu.Unlock()
		t.Fatalf("cache was not populated: %v", cfg.claudePlans.entries)
	}
	cfg.claudePlans.mu.Unlock()
	s.mu.Lock()
	s.files = nil
	s.mu.Unlock()
	if _, err := buildUsage(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.claudePlans.mu.Lock()
	defer cfg.claudePlans.mu.Unlock()
	if len(cfg.claudePlans.entries) != 0 {
		t.Fatalf("removed file stayed in cache: %v", cfg.claudePlans.entries)
	}
}

func TestClaudePlanWithoutCacheDoesNotReuse(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files:  []authFile{{AuthIndex: "claude", Name: "uncached.json", Provider: "claude", LastRefresh: "one"}},
		bodies: map[string]string{"uncached.json": `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`},
	}
	cfg := newClaudePlanTestConfig(t, s)
	cfg.claudePlans = nil
	for i := 0; i < 2; i++ {
		if _, err := buildUsage(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(claudePlanDownloads(s)); got != 2 {
		t.Fatalf("nil cache reused a plan, downloads = %d", got)
	}
}
