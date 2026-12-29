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
	"sync"
	"time"
)

const (
	fireworksNexusProvider  = "fireworks-nexus"
	fireworksNexusAPIBase   = "https://api.fireworks.ai"
	fireworksNexusUserAgent = "pi-bridge/" + pluginVersion
)

// The management reply body can contain the raw provider key for a short
// time, but these types do not decode it, so the plugin never keeps it.
type nexusKey struct {
	AuthIndex       string   `json:"auth_index"`
	LegacyAuthIndex string   `json:"auth-index"`
	Priority        *flexInt `json:"priority"`
	Weight          *flexInt `json:"weight"`
	ExcludedModels  []string `json:"excluded-models"`
}

type nexusGroup struct {
	Name           string     `json:"name"`
	BaseURL        string     `json:"base-url"`
	Priority       *flexInt   `json:"priority"`
	Weight         *flexInt   `json:"weight"`
	ExcludedModels []string   `json:"excluded-models"`
	Keys           []nexusKey `json:"keys"`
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

type nexusGroupPayload struct {
	Name           json.RawMessage `json:"name"`
	BaseURL        string          `json:"base-url"`
	Priority       *flexInt        `json:"priority"`
	Weight         *flexInt        `json:"weight"`
	ExcludedModels []string        `json:"excluded-models"`
	Keys           json.RawMessage `json:"keys"`
}

// nexusGroupName reads the optional group name alone. A JSON number becomes its
// text; any other non-string type means no name.
func nexusGroupName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	default:
		return ""
	}
}

func decodeNexusKeys(raw json.RawMessage) []nexusKey {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	var payloads []json.RawMessage
	if err := json.Unmarshal(raw, &payloads); err != nil {
		return nil
	}
	keys := make([]nexusKey, 0, len(payloads))
	for _, payload := range payloads {
		if strings.TrimSpace(string(payload)) == "null" {
			continue
		}
		var key nexusKey
		if err := json.Unmarshal(payload, &key); err != nil {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

// decodeNexusGroups decodes each group and each key on its own, so one bad
// entry cannot drop the other groups or keys.
func decodeNexusGroups(raw json.RawMessage) []nexusGroup {
	var payloads []json.RawMessage
	if err := json.Unmarshal(raw, &payloads); err != nil {
		return nil
	}
	groups := make([]nexusGroup, 0, len(payloads))
	for _, payload := range payloads {
		if strings.TrimSpace(string(payload)) == "null" {
			continue
		}
		var decoded nexusGroupPayload
		if err := json.Unmarshal(payload, &decoded); err != nil {
			continue
		}
		groups = append(groups, nexusGroup{
			Name:           nexusGroupName(decoded.Name),
			BaseURL:        decoded.BaseURL,
			Priority:       decoded.Priority,
			Weight:         decoded.Weight,
			ExcludedModels: decoded.ExcludedModels,
			Keys:           decodeNexusKeys(decoded.Keys),
		})
	}
	return groups
}

func fetchNexusGroups(ctx context.Context, cfg pluginConfig) (codex, claude []nexusGroup) {
	// A 404 means no groups. Other read errors also mean no groups; the plugin
	// has no host log helper, so they are not logged.
	var codexRaw, claudeRaw json.RawMessage
	if err := cfg.getManagementJSON(ctx, "", "/config/api-keys/codex", &codexRaw, nil); err == nil {
		codex = decodeNexusGroups(codexRaw)
	}
	if err := cfg.getManagementJSON(ctx, "", "/config/api-keys/claude", &claudeRaw, nil); err == nil {
		claude = decodeNexusGroups(claudeRaw)
	}
	return codex, claude
}

type nativeQuotaResult struct {
	groups []quotaGroup
	err    error
	at     time.Time
}

// nativeQuotaFetcher reads one native connection quota; tests replace it.
var nativeQuotaFetcher = fetchFireworksNexusQuota

// collectNativeKeyAccounts lists every Codex and Claude native key connection
// as its own account, in configuration order: codex groups first, then claude.
// A connection whose group base URL targets Fireworks Nexus is supported and
// reads its own quota concurrently; any other connection is listed as
// unsupported.
func collectNativeKeyAccounts(ctx context.Context, cfg pluginConfig, routing *routingSnapshot, files []authFile, unsupported map[string]bool) []usageAccount {
	codexGroups, claudeGroups := fetchNexusGroups(ctx, cfg)
	seen := make(map[string]bool)
	for _, file := range files {
		if authIndex := strings.TrimSpace(file.AuthIndex); authIndex != "" {
			seen[authIndex] = true
		}
	}

	var accounts []usageAccount
	accounts = append(accounts, collectNativeKeyGroupAccounts(codexGroups, "codex-api-key", seen, routing, unsupported)...)
	accounts = append(accounts, collectNativeKeyGroupAccounts(claudeGroups, "claude-api-key", seen, routing, unsupported)...)

	type nativeJob struct {
		index     int
		authIndex string
	}
	var jobs []nativeJob
	for i := range accounts {
		if accounts[i].Disabled || !accounts[i].Supported {
			continue
		}
		jobs = append(jobs, nativeJob{index: i, authIndex: accounts[i].AuthIndex})
	}
	if len(jobs) == 0 {
		return accounts
	}

	results := make([]nativeQuotaResult, len(accounts))
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func(job nativeJob) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					results[job.index] = nativeQuotaResult{err: errors.New("Fireworks Nexus quota read failed")}
				}
			}()
			groups, err := nativeQuotaFetcher(ctx, cfg, job.authIndex)
			results[job.index] = nativeQuotaResult{groups: groups, err: err, at: time.Now()}
		}(job)
	}
	wg.Wait()

	for _, job := range jobs {
		result := results[job.index]
		if result.err != nil {
			accounts[job.index].Error = result.err.Error()
			continue
		}
		accounts[job.index].Groups = result.groups
		accounts[job.index].observation.at = result.at
	}
	return accounts
}

func collectNativeKeyGroupAccounts(groups []nexusGroup, fallbackProvider string, seen map[string]bool, routing *routingSnapshot, unsupported map[string]bool) []usageAccount {
	var accounts []usageAccount
	for _, group := range groups {
		totalKeys := len(group.Keys)
		for i, key := range group.Keys {
			authIndex := strings.TrimSpace(firstNonEmpty(key.AuthIndex, key.LegacyAuthIndex))
			if authIndex == "" || seen[authIndex] {
				continue
			}
			seen[authIndex] = true

			provider := fallbackProvider
			supported := false
			if fireworksNexusIsAPIBase(group.BaseURL) {
				provider = fireworksNexusProvider
				supported = true
			} else {
				unsupported[provider] = true
			}

			label := provider
			if name := strings.TrimSpace(group.Name); name != "" {
				if strings.Contains(name, "@") {
					label = maskEmail(name)
				} else {
					label = name
				}
			}
			if totalKeys > 1 {
				label = fmt.Sprintf("%s#%d", label, i+1)
			}

			priority := group.Priority.intOr(0)
			priority = key.Priority.intOr(priority)
			weight := group.Weight.intOr(1)
			weight = key.Weight.intOr(weight)
			if weight < 0 {
				weight = 0
			}
			if _, found := routing.inputs[authIndex]; !found {
				routing.inputs[authIndex] = routingInput{
					id:       authIndex,
					provider: fallbackProvider,
					priority: priority,
					weight:   weight,
				}
			}

			excluded := group.ExcludedModels
			if key.ExcludedModels != nil {
				excluded = key.ExcludedModels
			}
			disabled := false
			for _, model := range excluded {
				if strings.TrimSpace(model) == "*" {
					disabled = true
					break
				}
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
			if disabled {
				account.Status = "disabled"
				account.Disabled = true
				accounts = append(accounts, account)
				continue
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
