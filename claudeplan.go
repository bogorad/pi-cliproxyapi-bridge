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
	"time"
)

var (
	errClaudePlanDownload    = errors.New("claude auth file download failed")
	errClaudePlanInvalidFile = errors.New("claude auth file is invalid")
)

const (
	claudePlanCacheMaxAge      = 6 * time.Hour
	claudePlanNegativeCacheAge = 10 * time.Minute
	claudePlanDownloadTimeout  = 3 * time.Second
)

// claudePlanCache keeps only the mapped plan and the auth-file freshness
// marker needed to decide whether that plan is still current.
type claudePlanCache struct {
	mu      sync.Mutex
	entries map[string]claudePlanCacheEntry
	now     func() time.Time
}

type claudePlanCacheEntry struct {
	lastRefresh string
	fetchedAt   time.Time
	plan        string
	negative    bool
}

func newClaudePlanCache() *claudePlanCache {
	return &claudePlanCache{entries: map[string]claudePlanCacheEntry{}}
}

func (c *claudePlanCache) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c pluginConfig) claudePlan(ctx context.Context, name, lastRefresh string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	cache := c.claudePlans
	if cache == nil {
		plan, _ := c.downloadClaudePlan(ctx, name)
		return plan
	}
	now := cache.clock()
	cache.mu.Lock()
	entry, ok := cache.entries[name]
	cache.mu.Unlock()
	if ok && entry.lastRefresh == lastRefresh {
		maxAge := claudePlanCacheMaxAge
		if entry.negative {
			maxAge = claudePlanNegativeCacheAge
		}
		if now.Sub(entry.fetchedAt) < maxAge {
			return entry.plan
		}
	}

	plan, err := c.downloadClaudePlan(ctx, name)
	if err != nil && ctx.Err() != nil {
		return ""
	}
	fetchedAt := cache.clock()
	if err != nil {
		if !ok || entry.lastRefresh != lastRefresh || entry.plan == "" {
			plan = ""
		} else {
			plan = entry.plan
		}
	}
	entry = claudePlanCacheEntry{
		lastRefresh: lastRefresh,
		fetchedAt:   fetchedAt,
		plan:        plan,
		negative:    err != nil,
	}
	cache.mu.Lock()
	if cache.entries == nil {
		cache.entries = make(map[string]claudePlanCacheEntry)
	}
	cache.entries[name] = entry
	cache.mu.Unlock()
	return plan
}

func (c pluginConfig) pruneClaudePlans(files []authFile) {
	cache := c.claudePlans
	if cache == nil {
		return
	}
	current := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file.Name != "" {
			current[file.Name] = struct{}{}
		}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for name := range cache.entries {
		if _, ok := current[name]; !ok {
			delete(cache.entries, name)
		}
	}
}

// downloadClaudePlan reads only the two non-secret plan fields from one
// CLIProxyAPI auth file. The auth file name and response body never enter an
// error returned to the caller.
func (c pluginConfig) downloadClaudePlan(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, claudePlanDownloadTimeout)
	defer cancel()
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
