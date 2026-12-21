package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

var (
	errClaudePlanDownload    = errors.New("claude auth file download failed")
	errClaudePlanInvalidFile = errors.New("claude auth file is invalid")
)

// claudePlanCache keeps only the mapped plan and the auth-file freshness
// marker needed to decide whether that plan is still current.
type claudePlanCache struct {
	mu      sync.Mutex
	entries map[string]claudePlanCacheEntry
}

type claudePlanCacheEntry struct {
	updatedAt string
	plan      string
}

func newClaudePlanCache() *claudePlanCache {
	return &claudePlanCache{entries: map[string]claudePlanCacheEntry{}}
}

// fallbackClaudePlans covers direct callers that construct pluginConfig
// literals instead of going through defaultConfig or parseConfig.
var fallbackClaudePlans = newClaudePlanCache()

func (c pluginConfig) claudePlan(ctx context.Context, name, updatedAt string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	cache := c.claudePlans
	if cache == nil {
		cache = fallbackClaudePlans
	}
	cache.mu.Lock()
	entry, ok := cache.entries[name]
	cache.mu.Unlock()
	if ok && entry.updatedAt == updatedAt {
		return entry.plan
	}

	plan, err := c.downloadClaudePlan(ctx, name)
	if err != nil {
		// Failed downloads are deliberately not cached, so the next build retries.
		return ""
	}
	cache.mu.Lock()
	cache.entries[name] = claudePlanCacheEntry{updatedAt: updatedAt, plan: plan}
	cache.mu.Unlock()
	return plan
}

// downloadClaudePlan reads only the two non-secret plan fields from one
// CLIProxyAPI auth file. The auth file name and response body never enter an
// error returned to the caller.
func (c pluginConfig) downloadClaudePlan(ctx context.Context, name string) (string, error) {
	query := "?name=" + url.QueryEscape(name)
	resp, _, err := c.managementRequest(ctx, http.MethodGet, "/auth-files/download"+query, "/credentials/download"+query, nil)
	if err != nil {
		return "", errClaudePlanDownload
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, metaAuthFileLimit))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: status %d", errClaudePlanDownload, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, metaAuthFileLimit+1))
	if err != nil || len(raw) > metaAuthFileLimit || !isJSONObject(raw) {
		return "", errClaudePlanInvalidFile
	}
	var credential struct {
		OrganizationType string `json:"organization_type"`
		RateLimitTier    string `json:"rate_limit_tier"`
	}
	if err := json.Unmarshal(raw, &credential); err != nil {
		return "", errClaudePlanInvalidFile
	}
	return mapClaudePlan(credential.OrganizationType, credential.RateLimitTier), nil
}

func mapClaudePlan(organizationType, rateLimitTier string) string {
	switch strings.TrimSpace(rateLimitTier) {
	case "default_claude_max_20x":
		return "max20x"
	case "default_claude_max_5x":
		return "max5x"
	}
	switch strings.TrimSpace(organizationType) {
	case "claude_pro":
		return "pro"
	default:
		return ""
	}
}
