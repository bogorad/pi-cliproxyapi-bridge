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
	fireworksNexusProvider  = "fireworks-nexus"
	fireworksNexusAPIBase   = "https://api.fireworks.ai"
	fireworksNexusUserAgent = "pi-bridge/" + pluginVersion
)

// Native key groups carry no api-key field here either, so a raw provider key
// never enters plugin memory. Only the routing index and base URL are read.
type nexusKey struct {
	BaseURL         string `json:"base-url"`
	AuthIndex       string `json:"auth_index"`
	LegacyAuthIndex string `json:"auth-index"`
	Disabled        bool   `json:"disabled"`
}

type nexusGroup struct {
	Name     string     `json:"name"`
	BaseURL  string     `json:"base-url"`
	Disabled bool       `json:"disabled"`
	Keys     []nexusKey `json:"keys"`
}

var nexusUserNamePattern = regexp.MustCompile(`^accounts/[^/\s?#%]+/users/[^/\s?#%]+$`)

// fireworksNexusIsAPIBase reports whether baseURL targets the Fireworks Nexus
// API: https, the exact api.fireworks.ai host, no user info and no port other
// than 443.
func fireworksNexusIsAPIBase(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.User != nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "api.fireworks.ai") {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	return true
}

func fetchNexusGroups(ctx context.Context, cfg pluginConfig) (codex, claude []nexusGroup) {
	if err := cfg.getManagementJSON(ctx, "", "/config/api-keys/codex", &codex, nil); err != nil {
		codex = nil
	}
	if err := cfg.getManagementJSON(ctx, "", "/config/api-keys/claude", &claude, nil); err != nil {
		claude = nil
	}
	return codex, claude
}

// collectNativeKeyAccounts lists every Codex and Claude native key connection
// as its own account, in configuration order: codex groups first, then claude.
// A connection whose base URL targets Fireworks Nexus is supported and reads
// its own quota; any other connection is listed as unsupported.
func collectNativeKeyAccounts(ctx context.Context, cfg pluginConfig, routing *routingSnapshot, files []authFile, unsupported map[string]bool) []usageAccount {
	codexGroups, claudeGroups := fetchNexusGroups(ctx, cfg)
	seen := make(map[string]bool)
	for _, file := range files {
		if authIndex := strings.TrimSpace(file.AuthIndex); authIndex != "" {
			seen[authIndex] = true
		}
	}

	var accounts []usageAccount
	accounts = append(accounts, collectNativeKeyGroups(ctx, cfg, routing, seen, unsupported, codexGroups, "codex-api-key")...)
	accounts = append(accounts, collectNativeKeyGroups(ctx, cfg, routing, seen, unsupported, claudeGroups, "claude-api-key")...)
	return accounts
}

func collectNativeKeyGroups(ctx context.Context, cfg pluginConfig, routing *routingSnapshot, seen map[string]bool, unsupported map[string]bool, groups []nexusGroup, fallbackProvider string) []usageAccount {
	var accounts []usageAccount
	for _, group := range groups {
		totalKeys := len(group.Keys)
		for i, key := range group.Keys {
			authIndex := strings.TrimSpace(firstNonEmpty(key.AuthIndex, key.LegacyAuthIndex))
			if authIndex == "" || seen[authIndex] {
				continue
			}
			seen[authIndex] = true

			base := group.BaseURL
			if strings.TrimSpace(key.BaseURL) != "" {
				base = key.BaseURL
			}
			provider := fallbackProvider
			supported := false
			if fireworksNexusIsAPIBase(base) {
				provider = fireworksNexusProvider
				supported = true
			} else {
				unsupported[provider] = true
			}

			label := provider
			if name := strings.TrimSpace(group.Name); name != "" {
				label = maskEmail(name)
			}
			if totalKeys > 1 {
				label = fmt.Sprintf("%s#%d", label, i+1)
			}

			if _, found := routing.inputs[authIndex]; !found {
				routing.inputs[authIndex] = routingInput{id: authIndex, weight: 1}
			}

			account := usageAccount{
				Provider:  provider,
				Account:   label,
				Label:     label,
				AuthIndex: authIndex,
				Status:    "active",
				Supported: supported,
				Groups:    []quotaGroup{},
			}
			if group.Disabled || key.Disabled {
				account.Status = "disabled"
				account.Disabled = true
				accounts = append(accounts, account)
				continue
			}
			if !supported {
				accounts = append(accounts, account)
				continue
			}

			// Native connections publish live readings only, without a
			// history key.
			quotaGroups, err := fetchFireworksNexusQuota(ctx, cfg, authIndex)
			if err != nil {
				account.Error = err.Error()
			} else {
				account.Groups = quotaGroups
				account.observation.at = time.Now()
			}
			accounts = append(accounts, account)
		}
	}
	return accounts
}

func nexusHeaderValue(header http.Header, name string) string {
	for key, values := range header {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func nexusAPICall(ctx context.Context, cfg pluginConfig, authIndex, target string) (apiCallResponse, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       target,
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Accept":        "application/json",
			"User-Agent":    fireworksNexusUserAgent,
		},
	})
	if err != nil {
		return apiCallResponse{}, errors.New("Fireworks Nexus quota request failed")
	}
	if resp.StatusCode != http.StatusOK {
		return apiCallResponse{}, providerFailure(resp.StatusCode)
	}
	return resp, nil
}

// fetchFireworksNexusQuota reads the plan usage for one Nexus subscription
// through three management /api-call GETs. The token stays with CLIProxyAPI;
// the account id, email and user name never enter an error, a log or the
// document.
func fetchFireworksNexusQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	verify, err := nexusAPICall(ctx, cfg, authIndex, fireworksNexusAPIBase+"/verifyApiKey")
	if err != nil {
		return nil, err
	}
	accountID := strings.TrimSpace(nexusHeaderValue(verify.Header, "x-fireworks-account-id"))
	accountID = strings.TrimPrefix(accountID, "accounts/")
	email := strings.TrimSpace(nexusHeaderValue(verify.Header, "x-fireworks-developer-email"))
	if accountID == "" || email == "" || strings.ContainsAny(email, `"\`) {
		return nil, errors.New("invalid Fireworks Nexus account metadata")
	}

	query := url.Values{}
	query.Set("filter", `email="`+email+`"`)
	query.Set("pageSize", "2")
	usersURL := fireworksNexusAPIBase + "/v1/accounts/" + url.PathEscape(accountID) + "/users?" + query.Encode()
	usersResp, err := nexusAPICall(ctx, cfg, authIndex, usersURL)
	if err != nil {
		return nil, err
	}

	var users struct {
		Users []struct {
			Name string `json:"name"`
		} `json:"users"`
	}
	if err := json.Unmarshal([]byte(usersResp.Body), &users); err != nil {
		return nil, errors.New("invalid Fireworks Nexus users response")
	}
	if len(users.Users) != 1 {
		return nil, errors.New("Fireworks Nexus user lookup failed")
	}
	userName := users.Users[0].Name
	if !nexusUserNamePattern.MatchString(userName) || nexusNameHasDotSegment(userName) {
		return nil, errors.New("invalid Fireworks Nexus user name")
	}

	planResp, err := nexusAPICall(ctx, cfg, authIndex, fireworksNexusAPIBase+"/v1/"+userName+"/nexusPlanUsage")
	if err != nil {
		return nil, err
	}

	var payload struct {
		RollingWindow json.RawMessage `json:"rollingWindow"`
		Monthly       json.RawMessage `json:"monthly"`
	}
	if err := json.Unmarshal([]byte(planResp.Body), &payload); err != nil {
		return nil, errors.New("invalid Fireworks Nexus plan usage response")
	}

	var groups []quotaGroup
	if group, ok := nexusWindowGroup("rolling-window", "5h Window", payload.RollingWindow); ok {
		groups = append(groups, group)
	}
	if group, ok := nexusWindowGroup("monthly", "Monthly", payload.Monthly); ok {
		groups = append(groups, group)
	}
	if len(groups) == 0 {
		return nil, noQuotaReading("no Fireworks Nexus quota windows found")
	}
	return groups, nil
}

func nexusNameHasDotSegment(name string) bool {
	for _, segment := range strings.Split(name, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

// nexusWindowGroup decodes one window on its own so a malformed or missing
// window never removes the other one.
func nexusWindowGroup(id, label string, raw json.RawMessage) (quotaGroup, bool) {
	if len(raw) == 0 {
		return quotaGroup{}, false
	}
	var window struct {
		UsedPercent json.RawMessage `json:"usedPercent"`
		EndTime     string          `json:"endTime"`
	}
	if err := json.Unmarshal(raw, &window); err != nil {
		return quotaGroup{}, false
	}
	used, ok := parseNexusUsedPercent(window.UsedPercent)
	if !ok {
		return quotaGroup{}, false
	}
	resetTime := ""
	if window.EndTime != "" {
		parsed, err := time.Parse(time.RFC3339, window.EndTime)
		if err != nil {
			return quotaGroup{}, false
		}
		resetTime = parsed.UTC().Format(time.RFC3339)
	}
	return simpleGroup(id, label, remainingFromPercent(used), resetTime), true
}

func parseNexusUsedPercent(raw json.RawMessage) (float64, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" || strings.HasPrefix(text, `"`) {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	return value, true
}
