package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	openCodeGoProvider = "opencode-go"
	openCodeGoPluginID = "opencode-go-cliproxyapi"
	openCodeGoQuotaURL = "https://opencode.ai/inference/go/v1/usage"
)

type openCodeGoQuotaBucket struct {
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
}

var quotaPluginIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func openCodeGoPluginCredential(file authFile) bool {
	provider := normalizeProvider(firstNonEmpty(file.Provider, file.Type))
	return provider == openCodeGoProvider && file.SupportsQuota &&
		quotaPluginIDPattern.MatchString(file.QuotaPluginID) && strings.TrimSpace(file.AuthIndex) != ""
}

func fetchOpenCodeGoPluginQuota(ctx context.Context, cfg pluginConfig, file authFile) ([]quotaGroup, error) {
	var payload struct {
		Groups []struct {
			Buckets []openCodeGoQuotaBucket `json:"buckets"`
		} `json:"groups"`
	}
	target := "/plugins/" + file.QuotaPluginID + "/quota?auth_index=" + url.QueryEscape(file.AuthIndex)
	if err := cfg.getManagementJSON(ctx, "", target, &payload, nil); err != nil {
		var status quotaHTTPError
		if errors.As(err, &status) {
			// OpenCode Go 0.2.5 appends /usage to its inference base.
			// The host returns 502 when that plugin cannot fetch quota.
			if status.status == http.StatusBadGateway && file.QuotaPluginID == openCodeGoPluginID && openCodeGoPluginCredential(file) {
				return fetchOpenCodeGoQuota(ctx, cfg, file.AuthIndex)
			}
			return nil, status
		}
		// Network and decoder errors can contain the credential index or
		// names from the upstream payload.
		return nil, errors.New("OpenCode Go plugin quota request failed")
	}
	buckets := make(map[string]openCodeGoQuotaBucket)
	for _, group := range payload.Groups {
		for _, bucket := range group.Buckets {
			switch bucket.Window {
			case "rolling", "weekly", "monthly":
				if _, exists := buckets[bucket.Window]; exists {
					return nil, errors.New("OpenCode Go plugin returned duplicate quota windows")
				}
				buckets[bucket.Window] = bucket
			}
		}
	}

	var groups []quotaGroup
	for _, window := range []struct{ name, id, label string }{
		{"rolling", "rolling-window", "Rolling Window"},
		{"weekly", "seven-day", "7d Weekly"},
		{"monthly", "monthly", "Monthly"},
	} {
		bucket := buckets[window.name]
		if bucket.RemainingFraction == nil || *bucket.RemainingFraction < 0 || *bucket.RemainingFraction > 1 {
			continue
		}
		reset := normalizeOpenCodeGoReset(bucket.ResetTime)
		if bucket.ResetTime != "" && reset == "" {
			continue
		}
		groups = append(groups, simpleGroup(window.id, window.label, *bucket.RemainingFraction, reset))
	}
	if len(groups) == 0 {
		return nil, noQuotaReading("OpenCode Go plugin returned no usable quota")
	}
	return groups, nil
}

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
	return openCodeGoQuotaURL, true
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
func fetchOpenCodeGoQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       openCodeGoQuotaURL,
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

func openCodeGoCompatProviders(ctx context.Context, cfg pluginConfig) ([]openAICompatProvider, map[string]bool) {
	providers, err := cfg.fetchOpenAICompatibility(ctx)
	if err != nil {
		return nil, nil
	}
	var selected []openAICompatProvider
	indices := make(map[string]bool)
	for _, provider := range providers {
		if _, ok := openCodeGoUsageURL(provider.BaseURL); !ok {
			continue
		}
		provider.APIKeyEntries = append(provider.APIKeyEntries, provider.Keys...)
		for _, entry := range provider.APIKeyEntries {
			index := strings.TrimSpace(firstNonEmpty(entry.AuthIndex, entry.LegacyAuthIndex))
			if index != "" {
				indices[index] = true
			}
		}
		selected = append(selected, provider)
	}
	return selected, indices
}

func collectOpenCodeGoAccounts(ctx context.Context, cfg pluginConfig, routing *routingSnapshot, providers []openAICompatProvider) []usageAccount {
	var reads []usageAccount
	seen := make(map[string]bool)
	for _, provider := range providers {
		baseName := firstNonEmpty(strings.TrimSpace(provider.Name), strings.TrimSpace(provider.Prefix), openCodeGoProvider)
		if provider.Disabled {
			reads = append(reads, usageAccount{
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
			if ctx.Err() != nil {
				return nil
			}
			authIndex := strings.TrimSpace(firstNonEmpty(entry.AuthIndex, entry.LegacyAuthIndex))
			if authIndex == "" || seen[authIndex] {
				continue
			}
			seen[authIndex] = true
			label := baseName
			if totalKeys > 1 {
				label = fmt.Sprintf("%s#%d", baseName, i+1)
			}

			if _, found := routing.inputs[authIndex]; !found {
				routing.inputs[authIndex] = routingInput{id: authIndex, weight: 1}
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

			// A slot label and index cannot distinguish a replaced API key.
			// Publish only live readings for these compatibility entries.
			groups, err := fetchOpenCodeGoQuota(ctx, cfg, authIndex)
			if err != nil {
				account.Error = err.Error()
			} else {
				account.Groups = groups
				account.observation.at = time.Now()
			}
			reads = append(reads, account)
		}
	}
	return reads
}
