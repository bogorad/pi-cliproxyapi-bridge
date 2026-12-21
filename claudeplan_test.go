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
)

type claudePlanTestServer struct {
	mu        sync.Mutex
	files     []authFile
	bodies    map[string]string
	statuses  map[string]int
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
		s.mu.Unlock()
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
			{AuthIndex: "max", Name: "claude-max.json", Provider: "claude", UpdatedAt: "one"},
			{AuthIndex: "pro", Name: "claude-pro.json", Provider: "claude", UpdatedAt: "one"},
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
	if !bytes.Equal(v1, v1Again) || bytes.Contains(v1, []byte(`"planType"`)) {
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

func TestClaudePlanCacheUsesUpdatedAt(t *testing.T) {
	resetPaceStore(t)
	s := &claudePlanTestServer{
		files: []authFile{{AuthIndex: "claude", Name: "claude.json", Provider: "claude", UpdatedAt: "one"}},
		bodies: map[string]string{
			"claude.json": `{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}`,
		},
	}
	cfg := newClaudePlanTestConfig(t, s)
	for i := 0; i < 2; i++ {
		if _, err := buildUsage(context.Background(), cfg); err != nil {
			t.Fatalf("buildUsage %d: %v", i, err)
		}
	}
	if got := len(claudePlanDownloads(s)); got != 1 {
		t.Fatalf("same updated_at downloaded %d times, want 1", got)
	}
	s.mu.Lock()
	s.files[0].UpdatedAt = "two"
	s.bodies["claude.json"] = `{"organization_type":"claude_pro","rate_limit_tier":"default_claude_ai"}`
	s.mu.Unlock()
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(claudePlanDownloads(s)); got != 2 || doc.usageMetadata.claudePlans[0] != "pro" {
		t.Fatalf("changed updated_at did not refresh plan: downloads=%d metadata=%v", got, doc.usageMetadata.claudePlans)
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
				files:    []authFile{{AuthIndex: "claude", Name: "failure.json", Provider: "claude", UpdatedAt: tc.name}},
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
			if doc.Accounts[0].PlanType != "" {
				t.Fatalf("failed download produced planType %q", doc.Accounts[0].PlanType)
			}
			encoded, _ := json.Marshal(doc)
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("usage document leaked auth data: %s", encoded)
			}
			if _, err := buildUsage(context.Background(), cfg); err != nil {
				t.Fatalf("retry build failed: %v", err)
			}
			if got := len(claudePlanDownloads(s)); got != 3 {
				t.Fatalf("failed plan was cached, downloads = %d, want 3 including direct check", got)
			}
		})
	}
}
