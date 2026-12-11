package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	openCodeGoProvider  = "opencode-go"
	openCodeGoUsagePath = "/inference/go/v1/usage"
)

type openCodeGoUsageResponse struct {
	Usage *openCodeGoUsage `json:"usage"`
}

type openCodeGoUsage struct {
	Rolling *openCodeGoWindow `json:"rolling"`
	Weekly  *openCodeGoWindow `json:"weekly"`
	Monthly *openCodeGoWindow `json:"monthly"`
}

type openCodeGoWindow struct {
	Status   string           `json:"status"`
	Percent  *json.RawMessage `json:"percent"`
	ResetsAt string           `json:"resetsAt"`
}

// openCodeGoUsageURL returns the OpenCode Go usage endpoint when baseURL
// targets an OpenCode Go OpenAI-compatible inference base, and false otherwise.
func openCodeGoUsageURL(baseURL string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "opencode.ai") {
		return "", false
	}
	p := strings.TrimRight(parsed.Path, "/")
	if p != "/inference/go" && !strings.HasPrefix(p, "/inference/go/") &&
		p != "/zen/go" && !strings.HasPrefix(p, "/zen/go/") {
		return "", false
	}
	return "https://opencode.ai" + openCodeGoUsagePath, true
}

func isOpenCodeGoRateLimited(status string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(status)), "_", "-")
	return normalized == "rate-limited"
}

// parseOpenCodeGoPercent validates a whole-number percentage 0..100 from raw
// JSON. Missing, null, strings, fractions, and out-of-range values are
// rejected so a missing field never decodes as full quota.
func parseOpenCodeGoPercent(raw *json.RawMessage) (int, error) {
	if raw == nil {
		return 0, errors.New("percent missing")
	}
	text := strings.TrimSpace(string(*raw))
	if text == "" || text == "null" {
		return 0, errors.New("percent missing")
	}
	if strings.HasPrefix(text, `"`) {
		return 0, errors.New("percent is not a number")
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, errors.New("percent is not a number")
	}
	if value != math.Trunc(value) {
		return 0, fmt.Errorf("percent %s is not a whole number", text)
	}
	used := int(value)
	if used < 0 || used > 100 {
		return 0, fmt.Errorf("percent %d out of range", used)
	}
	return used, nil
}

func normalizeOpenCodeGoReset(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339)
}

func parseOpenCodeGoWindow(id, label string, w *openCodeGoWindow, required bool) (quotaGroup, bool, error) {
	if w == nil {
		if required {
			return quotaGroup{}, false, fmt.Errorf("%s usage missing", id)
		}
		return quotaGroup{}, false, nil
	}
	resetTime := normalizeOpenCodeGoReset(w.ResetsAt)
	rateLimited := isOpenCodeGoRateLimited(w.Status)

	used, err := parseOpenCodeGoPercent(w.Percent)
	if err != nil {
		if rateLimited {
			return simpleGroup(id, label, 0, resetTime), true, nil
		}
		if required {
			return quotaGroup{}, false, fmt.Errorf("%s %w", id, err)
		}
		return quotaGroup{}, false, nil
	}

	remaining := remainingFromPercent(float64(used))
	if rateLimited {
		remaining = 0
	}
	return simpleGroup(id, label, remaining, resetTime), true, nil
}

func parseOpenCodeGoUsage(body string) ([]quotaGroup, error) {
	var payload openCodeGoUsageResponse
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return nil, fmt.Errorf("decode opencode-go usage: %w", err)
	}
	if payload.Usage == nil {
		return nil, errors.New("opencode-go usage missing")
	}

	groups := make([]quotaGroup, 0, 3)
	if g, ok, _ := parseOpenCodeGoWindow("rolling-window", "Rolling Window", payload.Usage.Rolling, false); ok {
		groups = append(groups, g)
	}
	if g, ok, _ := parseOpenCodeGoWindow("seven-day", "7d Weekly", payload.Usage.Weekly, false); ok {
		groups = append(groups, g)
	}
	monthly, ok, err := parseOpenCodeGoWindow("monthly", "Monthly", payload.Usage.Monthly, true)
	if err != nil {
		return nil, err
	}
	if ok {
		groups = append(groups, monthly)
	}
	return groups, nil
}

// fetchOpenCodeGoQuota reads OpenCode Go usage through management /api-call
// with $TOKEN$, so raw API keys never enter the plugin and CLIProxyAPI applies
// the entry's configured proxy-url.
func fetchOpenCodeGoQuota(ctx context.Context, cfg pluginConfig, authIndex, usageURL string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       usageURL,
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Accept":        "application/json",
			"User-Agent":    "pi-bridge/" + pluginVersion,
		},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, providerFailure(resp.StatusCode)
	}
	return parseOpenCodeGoUsage(resp.Body)
}

func collectOpenCodeGoAccounts(
	ctx context.Context,
	cfg pluginConfig,
	store *lastGoodStore,
	now time.Time,
	maxAge time.Duration,
	present map[string]bool,
	routing *routingSnapshot,
) []usageAccount {
	providers, err := cfg.fetchOpenAICompatibility(ctx)
	if err != nil || len(providers) == 0 {
		return nil
	}

	var accounts []usageAccount
	for _, provider := range providers {
		usageURL, ok := openCodeGoUsageURL(provider.BaseURL)
		if !ok {
			continue
		}
		baseName := firstNonEmpty(strings.TrimSpace(provider.Name), strings.TrimSpace(provider.Prefix), openCodeGoProvider)
		if provider.Disabled {
			accounts = append(accounts, usageAccount{
				Provider:  openCodeGoProvider,
				Account:   baseName,
				Label:     baseName,
				Status:    "disabled",
				Disabled:  true,
				Supported: true,
				Groups:    []quotaGroup{},
			})
			continue
		}

		totalKeys := len(provider.APIKeyEntries)
		for i, entry := range provider.APIKeyEntries {
			authIndex := strings.TrimSpace(entry.AuthIndex)
			if authIndex == "" {
				continue
			}
			label := baseName
			if totalKeys > 1 {
				label = fmt.Sprintf("%s#%d", baseName, i+1)
			}

			routing.inputs[authIndex] = routingInput{
				id:       authIndex,
				priority: 0,
				weight:   1,
			}

			account := usageAccount{
				Provider:  openCodeGoProvider,
				Account:   label,
				AuthIndex: authIndex,
				Label:     label,
				Status:    "active",
				Supported: true,
				Groups:    []quotaGroup{},
			}

			key := lastGoodKey(openCodeGoProvider, authFile{
				AuthIndex: authIndex,
				Name:      baseName,
				Account:   label,
			})
			present[key] = true

			groups, errQuota := fetchOpenCodeGoQuota(ctx, cfg, authIndex, usageURL)
			if errQuota == nil && len(groups) == 0 {
				errQuota = errNoQuotaGroups
			}
			if errQuota == nil {
				account.Groups = groups
				store.record(key, groups, now)
				paceStore.recordGroups(authIndex, groups, now, cfg.paceLookback())
			} else {
				account.Error = errQuota.Error()
				if last, at, since, ok := store.fallback(key, now, maxAge); ok {
					for j := range last {
						last[j].Stale = true
					}
					account.Groups = last
					account.Stale = true
					account.LastGoodAt = at.UTC().Format(time.RFC3339)
					account.StaleSince = since.UTC().Format(time.RFC3339)
				}
			}
			accounts = append(accounts, account)
		}
	}
	return accounts
}
