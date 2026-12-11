package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// usageDocument matches the schema the Pi plugin already renders, so the
// bridge can replace the sidecar without a client-side contract change.
//
// Contract v1 is the sidecar's shape exactly. The client and cache sections are
// v2 additions and are omitted for v1 callers.
type usageDocument struct {
	SchemaVersion int             `json:"schemaVersion"`
	GeneratedAt   string          `json:"generatedAt"`
	Client        *clientIdentity `json:"client,omitempty"`
	Cache         *cacheInfo      `json:"cache,omitempty"`
	Accounts      []usageAccount  `json:"accounts"`
	Unsupported   []string        `json:"unsupportedProviders"`
	// Models carries cumulative per-model token counters. Attached at serve
	// time for contract v2 only, so the v1 shape stays byte-compatible.
	Models []modelTokenUsage `json:"models,omitempty"`
	// Session is the account the requesting client session is bound to.
	// Attached per request for contract v2 only, outside the shared cache.
	Session *sessionBinding `json:"session,omitempty"`
	// Routing is the host's routing strategy. Attached at serve time for
	// contract v2 only.
	Routing *documentRouting `json:"routing,omitempty"`

	// routing is the routing inputs read by the same refresh as the
	// accounts. Never serialized: it travels next to the cached bytes.
	routing routingSnapshot
}

type clientIdentity struct {
	KeyHint string `json:"keyHint"`
}

type cacheInfo struct {
	UpdatedAt string `json:"updatedAt"`
	Stale     bool   `json:"stale"`
	TTLMs     int    `json:"ttlMs"`
}

type usageAccount struct {
	Provider      string       `json:"provider"`
	Account       string       `json:"account"`
	AuthIndex     string       `json:"authIndex"`
	Label         string       `json:"label"`
	Status        string       `json:"status"`
	Disabled      bool         `json:"disabled"`
	Unavailable   bool         `json:"unavailable"`
	Success       int          `json:"success"`
	Failed        int          `json:"failed"`
	LastRequestAt string       `json:"lastRequestAt,omitempty"`
	Supported     bool         `json:"supported"`
	Error         string       `json:"error,omitempty"`
	Groups        []quotaGroup `json:"groups"`

	// Stale is set when the last read failed and Groups holds the last good
	// read instead; Error then carries the failure. LastGoodAt is the time of
	// that good read and StaleSince the first failed read after it (RFC 3339).
	// Contract v2 only. All three are omitted while reads succeed.
	Stale      bool   `json:"stale,omitempty"`
	LastGoodAt string `json:"lastGoodAt,omitempty"`
	StaleSince string `json:"staleSince,omitempty"`

	// Priority, Weight and Routing are attached at serve time for contract
	// v2 only; the cached document never carries them, so v1 stays
	// byte-compatible.
	Priority *int            `json:"priority,omitempty"`
	Weight   *int64          `json:"weight,omitempty"`
	Routing  *accountRouting `json:"routing,omitempty"`
}

type quotaGroup struct {
	ID                string       `json:"id"`
	Label             string       `json:"label"`
	RemainingFraction float64      `json:"remainingFraction"`
	ResetTime         string       `json:"resetTime,omitempty"`
	Models            []quotaModel `json:"models,omitempty"`
	// Stale marks numbers that are not current: the group comes from the
	// last good read, or its reset time has passed. Contract v2 only.
	Stale bool `json:"stale,omitempty"`
	// Pace is attached at serve time for contract v2 only; the cached
	// document never carries it, so v1 stays byte-compatible.
	Pace *quotaPace `json:"pace,omitempty"`
}

// quotaModel is a per-model breakdown within a group, which providers like
// Antigravity report instead of a single aggregate number.
type quotaModel struct {
	ID                string  `json:"id"`
	DisplayName       string  `json:"displayName"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
}

// providerSupported reports whether the bridge knows how to read quota for a
// credential provider. Unsupported providers are surfaced explicitly instead
// of being silently dropped.
func providerSupported(provider string) bool {
	switch normalizeProvider(provider) {
	case "claude", "codex", "antigravity", "github-copilot", "xai", "meta", "opencode-go":
		return true
	default:
		return false
	}
}

func normalizeProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "anthropic", "claude", "claude-web":
		return "claude"
	case "openai", "codex", "chatgpt":
		return "codex"
	case "copilot", "github-copilot", "github_copilot":
		return "github-copilot"
	default:
		return p
	}
}

// accountStatus mirrors the sidecar: a disabled credential reports as disabled
// regardless of the status the host recorded for it.
func accountStatus(file authFile) string {
	if file.Disabled {
		return "disabled"
	}
	if status := strings.TrimSpace(file.Status); status != "" {
		return status
	}
	return "active"
}

// buildUsage assembles the quota document for every credential the host knows
// about, reading each provider through the fixed management passthrough.
//
// buildUsage keeps no memory between calls. The usage route calls
// buildUsageWith with the current plugin state's last good store.
func buildUsage(ctx context.Context, cfg pluginConfig) (usageDocument, error) {
	return buildUsageWith(ctx, cfg, newLastGoodStore(), time.Now())
}

// buildUsageWith is buildUsage with an explicit last good store and clock. A
// failed read of an account with a recent good read serves that read, marked
// stale, instead of no groups.
func buildUsageWith(ctx context.Context, cfg pluginConfig, store *lastGoodStore, now time.Time) (usageDocument, error) {
	files, err := cfg.fetchAuthFiles(ctx)
	if err != nil {
		return usageDocument{}, err
	}

	doc := usageDocument{
		SchemaVersion: 1,
		GeneratedAt:   now.UTC().Format(time.RFC3339),
		Accounts:      []usageAccount{},
		Unsupported:   []string{},
	}

	// The strategy read never fails the document: unknown is round-robin.
	routing := routingSnapshot{strategy: cfg.fetchRoutingStrategy(ctx), inputs: map[string]routingInput{}}

	// Registrations scope the active tier to a requested model. Without them,
	// including when the host does not answer in time, the tier is a
	// provider-level estimate; they never hold up the quota document.
	routing.models = authModelsWithin(authModelsWait)

	maxAge := cfg.lastGoodMaxAge()
	present := map[string]bool{}
	unsupported := map[string]bool{}
	for _, file := range files {
		routing.inputs[file.AuthIndex] = routingInputFor(file)
		provider := normalizeProvider(file.Provider)
		if provider == "" {
			provider = normalizeProvider(file.Type)
		}

		account := usageAccount{
			Provider:      provider,
			Account:       maskEmail(firstNonEmpty(file.Email, file.Label, file.Name)),
			AuthIndex:     file.AuthIndex,
			Label:         maskEmail(firstNonEmpty(file.Label, file.Email)),
			Status:        accountStatus(file),
			Disabled:      file.Disabled,
			Unavailable:   file.Unavailable,
			Success:       file.Success,
			Failed:        file.Failed,
			LastRequestAt: file.UpdatedAt,
			Supported:     providerSupported(provider),
			Groups:        []quotaGroup{},
		}

		if !account.Supported {
			if provider != "" {
				unsupported[provider] = true
			}
			doc.Accounts = append(doc.Accounts, account)
			continue
		}

		// A single credential failing must not fail the whole document. The
		// reason is reported per account, mirroring the sidecar, so an expired
		// login is visible rather than silently showing no quota.
		//
		// Status and availability do not matter here: an account in a short
		// cooldown (status "error", unavailable) still has quota and still
		// appears with its groups.
		key := lastGoodKey(provider, file)
		present[key] = true
		groups, errQuota := fetchQuota(ctx, cfg, provider, file)
		if errQuota == nil && len(groups) == 0 {
			errQuota = errNoQuotaGroups
		}
		if errQuota == nil {
			account.Groups = groups
			store.record(key, groups, now)
			// Only real observations feed the pace history; a failed read
			// says nothing about consumption.
			paceStore.recordGroups(file.AuthIndex, groups, now, cfg.paceLookback())
		} else {
			account.Error = errQuota.Error()
			if last, at, since, ok := store.fallback(key, now, maxAge); ok {
				for i := range last {
					last[i].Stale = true
				}
				account.Groups = last
				account.Stale = true
				account.LastGoodAt = at.UTC().Format(time.RFC3339)
				account.StaleSince = since.UTC().Format(time.RFC3339)
			}
			// Without a recent good read Groups stays an empty slice: never
			// null, and never made-up numbers.
		}
		doc.Accounts = append(doc.Accounts, account)
	}
	doc.Accounts = append(doc.Accounts, collectOpenCodeGoAccounts(ctx, cfg, store, now, maxAge, present, &routing)...)
	store.prune(present, now, maxAge)

	for provider := range unsupported {
		doc.Unsupported = append(doc.Unsupported, provider)
	}
	sort.Strings(doc.Unsupported)
	paceStore.prune(now, cfg.paceLookback())
	doc.routing = routing
	return doc, nil
}

func fetchQuota(ctx context.Context, cfg pluginConfig, provider string, file authFile) ([]quotaGroup, error) {
	switch provider {
	case "claude":
		return fetchClaudeQuota(ctx, cfg, file.AuthIndex)
	case "codex":
		return fetchCodexQuota(ctx, cfg, file.AuthIndex)
	case "antigravity":
		return fetchAntigravityQuota(ctx, cfg, file)
	case "github-copilot":
		return fetchCopilotQuota(ctx, cfg, file.AuthIndex)
	case "xai":
		return fetchXAIQuota(ctx, cfg, file.AuthIndex)
	case "meta":
		return fetchMetaQuota(ctx, cfg, file)
	default:
		return nil, nil
	}
}

// simpleGroup builds a group for providers that report a single number per
// window. The sidecar always emits a models entry mirroring the group, and Pi
// renders it, so the shape is preserved here.
func simpleGroup(id, label string, remaining float64, resetTime string) quotaGroup {
	return quotaGroup{
		ID:                id,
		Label:             label,
		RemainingFraction: remaining,
		ResetTime:         resetTime,
		Models: []quotaModel{{
			ID:                id,
			DisplayName:       label,
			RemainingFraction: remaining,
			ResetTime:         resetTime,
		}},
	}
}

// errNoQuotaGroups reports a read that succeeded but carried no quota window.
var errNoQuotaGroups = errors.New("no quota groups reported")

// providerFailure describes an upstream refusal in a form safe to show a
// client: a status code, never the response body.
func providerFailure(status int) error {
	return fmt.Errorf("provider API failed: %d", status)
}

// rulesFor returns the window rules for a provider: the configured ones when
// present, otherwise the built-in defaults.
func (cfg pluginConfig) rulesFor(provider string) []quotaRule {
	if rules, ok := cfg.advanced.QuotaWindows[provider]; ok && len(rules) > 0 {
		return rules
	}
	return defaultQuotaRules()[provider]
}

func fetchClaudeQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       "https://api.anthropic.com/api/oauth/usage",
		Header: map[string]string{
			"Authorization":     "Bearer $TOKEN$",
			"anthropic-version": "2023-06-01",
		},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}
	groups := applyQuotaRules(payload, cfg.rulesFor("claude"))
	if len(groups) == 0 {
		return nil, fmt.Errorf("no Anthropic quota windows found")
	}
	return groups, nil
}

// codexWindow is one Codex rate-limit window. Absent windows carry a null
// used_percent and must be skipped rather than reported as full quota.
type codexWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	ResetAt            *int64   `json:"reset_at"`
	LimitWindowSeconds *int64   `json:"limit_window_seconds"`
}

type codexUsagePayload struct {
	RateLimit *struct {
		Primary   *codexWindow `json:"primary_window"`
		Secondary *codexWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

func fetchCodexQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       "https://chatgpt.com/backend-api/wham/usage",
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"User-Agent":    "codex-cli/1.0.0",
		},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload codexUsagePayload
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}

	// Configured rules take over when a deployment has to describe a payload
	// this build does not know about.
	if rules, ok := cfg.advanced.QuotaWindows["codex"]; ok && len(rules) > 0 {
		var generic map[string]any
		if err := json.Unmarshal([]byte(resp.Body), &generic); err != nil {
			return nil, err
		}
		if groups := applyQuotaRules(generic, rules); len(groups) > 0 {
			return groups, nil
		}
		return nil, fmt.Errorf("no Codex quota windows found")
	}

	if payload.RateLimit == nil {
		return nil, fmt.Errorf("no Codex quota windows found")
	}

	groups := []quotaGroup{}
	for _, w := range []struct {
		id     string
		name   string
		window *codexWindow
	}{
		{"primary-window", "Primary", payload.RateLimit.Primary},
		{"secondary-window", "Secondary", payload.RateLimit.Secondary},
	} {
		// A window the account does not have reports null, which is not the
		// same as a window with full quota remaining.
		if w.window == nil || w.window.UsedPercent == nil {
			continue
		}
		groups = append(groups, simpleGroup(
			w.id,
			codexWindowLabel(w.window.LimitWindowSeconds, w.name),
			remainingFromPercent(*w.window.UsedPercent),
			unixToRFC3339(w.window.ResetAt),
		))
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("no Codex quota windows found")
	}
	return groups, nil
}

// codexWindowLabel names a window by its actual duration when the provider
// reports one, since the same slot means different things per account.
func codexWindowLabel(limitWindowSeconds *int64, fallback string) string {
	if limitWindowSeconds == nil || *limitWindowSeconds <= 0 {
		return fallback + " Window"
	}
	seconds := *limitWindowSeconds
	const daySeconds = int64(24 * 60 * 60)
	if seconds >= daySeconds && seconds%daySeconds == 0 {
		return fmt.Sprintf("%dd Window", seconds/daySeconds)
	}
	minutes := int64(math.Round(float64(seconds) / 60))
	if minutes < 60 {
		return fmt.Sprintf("%dm Window", minutes)
	}
	return fmt.Sprintf("%dh Window", int64(math.Round(float64(minutes)/60)))
}

func unixToRFC3339(ts *int64) string {
	if ts == nil || *ts == 0 {
		return ""
	}
	return time.Unix(*ts, 0).UTC().Format(time.RFC3339)
}

// remainingFromPercent converts a 0-100 utilization percentage into the
// 0-1 remaining fraction the Pi status line renders.
func remainingFromPercent(percent float64) float64 {
	return clampFraction(1 - percent/100)
}

// ---- GitHub Copilot ----

type copilotUsagePayload struct {
	QuotaSnapshots struct {
		Premium struct {
			Unlimited        bool     `json:"unlimited"`
			PercentRemaining *float64 `json:"percent_remaining"`
			Remaining        *float64 `json:"remaining"`
			Entitlement      *float64 `json:"entitlement"`
		} `json:"premium_interactions"`
	} `json:"quota_snapshots"`
	QuotaResetDateUTC string `json:"quota_reset_date_utc"`
	QuotaResetDate    string `json:"quota_reset_date"`
}

func fetchCopilotQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       "https://api.github.com/copilot_internal/user",
		Header: map[string]string{
			"Authorization":        "Bearer $TOKEN$",
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": "2022-11-28",
		},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload copilotUsagePayload
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}

	premium := payload.QuotaSnapshots.Premium
	label := "Premium Requests"
	var fraction float64
	switch {
	case premium.Unlimited:
		fraction = 1
		label = "Premium Requests (Unlimited)"
	case premium.PercentRemaining != nil:
		fraction = clampFraction(*premium.PercentRemaining / 100)
	case premium.Remaining != nil && premium.Entitlement != nil && *premium.Entitlement > 0:
		fraction = clampFraction(*premium.Remaining / *premium.Entitlement)
		label = fmt.Sprintf("Premium Requests (%d/%d)",
			int(*premium.Entitlement-*premium.Remaining), int(*premium.Entitlement))
	}

	return []quotaGroup{simpleGroup(
		"premium-requests",
		label,
		fraction,
		firstNonEmpty(payload.QuotaResetDateUTC, payload.QuotaResetDate),
	)}, nil
}

// ---- xAI (Grok) ----

const (
	xaiBillingURL        = "https://cli-chat-proxy.grok.com/v1/billing?format=credits"
	xaiWeeklyPeriodType  = "USAGE_PERIOD_TYPE_WEEKLY"
	xaiSpendingLimitCode = "personal-team-blocked:spending-limit"
	xaiFreeUsageCode     = "free-usage-exhausted"
)

type xaiBillingPayload struct {
	Config *struct {
		CreditUsagePercent *float64 `json:"creditUsagePercent"`
		CurrentPeriod      *struct {
			Type string `json:"type"`
			End  string `json:"end"`
		} `json:"currentPeriod"`
	} `json:"config"`
}

// weeklyEnd returns the end of the current weekly billing period. Any other
// period type, or a missing or unparsable end, is an error: reporting such a
// payload as a weekly window would misstate when quota returns.
func (p xaiBillingPayload) weeklyEnd() (string, error) {
	if p.Config == nil || p.Config.CurrentPeriod == nil {
		return "", fmt.Errorf("no xAI billing period found")
	}
	period := p.Config.CurrentPeriod
	if period.Type != xaiWeeklyPeriodType {
		return "", fmt.Errorf("xAI billing period is not weekly")
	}
	end := strings.TrimSpace(period.End)
	if end == "" {
		return "", fmt.Errorf("xAI billing period has no end")
	}
	if _, err := time.Parse(time.RFC3339, end); err != nil {
		return "", fmt.Errorf("xAI billing period end is not RFC 3339")
	}
	return end, nil
}

func xaiWeeklyGroup(remaining float64, resetTime string) []quotaGroup {
	return []quotaGroup{simpleGroup("seven-day", "7d Weekly", remaining, resetTime)}
}

// xaiExhausted reports whether a refused billing read itself says the account
// is out of quota. That is a real observation of zero remaining, not a failure
// to read the quota.
func xaiExhausted(resp apiCallResponse) bool {
	switch resp.StatusCode {
	case http.StatusForbidden:
		return strings.Contains(resp.Body, xaiSpendingLimitCode)
	case http.StatusTooManyRequests:
		return strings.Contains(resp.Body, xaiFreeUsageCode)
	default:
		return false
	}
}

// fetchXAIQuota reads the Grok CLI weekly credit usage. The token stays with
// CLIProxyAPI, which substitutes $TOKEN$ and refreshes it when it expires.
func fetchXAIQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodGet,
		URL:       xaiBillingURL,
		Header: map[string]string{
			"Authorization":         "Bearer $TOKEN$",
			"X-XAI-Token-Auth":      "xai-grok-cli",
			"x-grok-client-version": cfg.advanced.XAIClientVersion,
			"Accept":                "application/json",
		},
	})
	if err != nil {
		return nil, err
	}

	if xaiExhausted(resp) {
		// The refusal rarely carries the billing period; use it only when it
		// does, and never guess a reset time.
		var payload xaiBillingPayload
		resetTime := ""
		if json.Unmarshal([]byte(resp.Body), &payload) == nil {
			if end, errEnd := payload.weeklyEnd(); errEnd == nil {
				resetTime = end
			}
		}
		return xaiWeeklyGroup(0, resetTime), nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload xaiBillingPayload
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, fmt.Errorf("invalid xAI billing payload")
	}
	end, err := payload.weeklyEnd()
	if err != nil {
		return nil, err
	}
	// The billing API omits creditUsagePercent while nothing has been used,
	// so with a valid weekly period an absent value means 0% used.
	used := 0.0
	if payload.Config.CreditUsagePercent != nil {
		used = *payload.Config.CreditUsagePercent
	}
	return xaiWeeklyGroup(remainingFromPercent(used), end), nil
}

// ---- Antigravity ----

const (
	// antigravitySummaryUserAgent identifies a modern Antigravity CLI client.
	// Legacy user-agents (such as antigravity/1.11.5) cause
	// retrieveUserQuotaSummary to omit first-party Gemini weekly/5h buckets and
	// return only third-party (3p) buckets.
	antigravitySummaryUserAgent = "antigravity/cli/1.5.29 (aidev_client; os_type=linux; arch=arm64; cl=1010700967; auth_method=consumer)"
)

type antigravityBucket struct {
	ModelID           string  `json:"modelId"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime"`
}

type antigravitySummaryBucket struct {
	BucketID          string   `json:"bucketId"`
	DisplayName       string   `json:"displayName"`
	Window            string   `json:"window"`
	ResetTime         string   `json:"resetTime"`
	RemainingFraction *float64 `json:"remainingFraction"`
}

type antigravitySummaryGroup struct {
	DisplayName string                     `json:"displayName"`
	Buckets     []antigravitySummaryBucket `json:"buckets"`
}

type antigravitySummaryPayload struct {
	Groups []antigravitySummaryGroup `json:"groups"`
}

// fetchAntigravityQuota reads per-model 5-hour quota plus the weekly quota
// summary. The model catalogue is the authoritative source for per-model
// windows because it reports every model the account can use; the
// project-scoped endpoint covers only provisioned buckets and is the fallback.
// The weekly summary comes from retrieveUserQuotaSummary and is appended as a
// "seven-day" group so callers tracking weekly capacity (e.g. tmux status
// bridges) do not confuse the 5-hour rolling window with the weekly allowance.
func fetchAntigravityQuota(ctx context.Context, cfg pluginConfig, file authFile) ([]quotaGroup, error) {
	groups, err := fetchAntigravityModelQuota(ctx, cfg, file.AuthIndex)
	if err != nil || len(groups) == 0 {
		if projectID := strings.TrimSpace(file.ProjectID); projectID != "" {
			if fallback, errProject := fetchAntigravityProjectQuota(ctx, cfg, file.AuthIndex, projectID); errProject == nil && len(fallback) > 0 {
				groups, err = fallback, nil
			}
		}
	}

	weekly, summaryErr := fetchAntigravityWeeklySummary(ctx, cfg, file.AuthIndex, strings.TrimSpace(file.ProjectID))
	if summaryErr == nil && weekly != nil {
		groups = append(groups, *weekly)
		if err != nil {
			err = nil
		}
	}
	return groups, err
}

func fetchAntigravityWeeklySummary(ctx context.Context, cfg pluginConfig, authIndex, projectID string) (*quotaGroup, error) {
	data := "{}"
	if projectID != "" {
		body, err := json.Marshal(map[string]string{"project": projectID})
		if err != nil {
			return nil, err
		}
		data = string(body)
	}
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodPost,
		URL:       "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Content-Type":  "application/json",
			"User-Agent":    antigravitySummaryUserAgent,
		},
		Data: data,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload antigravitySummaryPayload
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}
	group, ok := antigravityWeeklyGroup(payload)
	if !ok {
		return nil, fmt.Errorf("no Antigravity weekly quota reported")
	}
	return &group, nil
}

// antigravityWeeklyGroup folds all weekly buckets from retrieveUserQuotaSummary
// (such as gemini-weekly and 3p-weekly) into one "seven-day" group whose
// remainingFraction is the lowest weekly bucket remaining. Individual weekly
// buckets are preserved in Models.
func antigravityWeeklyGroup(payload antigravitySummaryPayload) (quotaGroup, bool) {
	var models []quotaModel
	lowest := 1.0
	resetTime := ""

	for _, grp := range payload.Groups {
		for _, bucket := range grp.Buckets {
			window := strings.ToLower(strings.TrimSpace(bucket.Window))
			bucketID := strings.TrimSpace(bucket.BucketID)
			if window != "weekly" && !(window == "" && strings.HasSuffix(strings.ToLower(bucketID), "-weekly")) {
				continue
			}

			reset := strings.TrimSpace(bucket.ResetTime)
			var remaining float64
			if bucket.RemainingFraction != nil {
				remaining = clampFraction(*bucket.RemainingFraction)
			} else if reset != "" {
				// Proto3 JSON omits zero-valued remainingFraction when a bucket is exhausted.
				remaining = 0
			} else {
				continue
			}

			id := firstNonEmpty(bucketID, strings.ToLower(strings.ReplaceAll(strings.TrimSpace(grp.DisplayName), " ", "-")))
			display := firstNonEmpty(strings.TrimSpace(grp.DisplayName), strings.TrimSpace(bucket.DisplayName), id)
			models = append(models, quotaModel{
				ID:                id,
				DisplayName:       display,
				RemainingFraction: remaining,
				ResetTime:         reset,
			})
			if len(models) == 1 || remaining < lowest {
				lowest = remaining
				resetTime = reset
			} else if remaining == lowest && reset != "" && (resetTime == "" || reset < resetTime) {
				resetTime = reset
			}
		}
	}

	if len(models) == 0 {
		return quotaGroup{}, false
	}
	return quotaGroup{
		ID:                "seven-day",
		Label:             "7d Weekly",
		RemainingFraction: lowest,
		ResetTime:         resetTime,
		Models:            models,
	}, true
}

func fetchAntigravityProjectQuota(ctx context.Context, cfg pluginConfig, authIndex, projectID string) ([]quotaGroup, error) {
	body, err := json.Marshal(map[string]string{"project": projectID})
	if err != nil {
		return nil, err
	}
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodPost,
		URL:       "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota",
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Content-Type":  "application/json",
		},
		Data: string(body),
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload struct {
		Buckets []antigravityBucket `json:"buckets"`
	}
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}

	models := make([]quotaModel, 0, len(payload.Buckets))
	for _, bucket := range payload.Buckets {
		if strings.TrimSpace(bucket.ModelID) == "" {
			continue
		}
		models = append(models, quotaModel{
			ID:                bucket.ModelID,
			DisplayName:       bucket.ModelID,
			RemainingFraction: clampFraction(bucket.RemainingFraction),
			ResetTime:         bucket.ResetTime,
		})
	}
	return groupAntigravityModels(models), nil
}

type antigravityModelEntry struct {
	DisplayName string `json:"displayName"`
	QuotaInfo   *struct {
		RemainingFraction *float64 `json:"remainingFraction"`
		ResetTime         string   `json:"resetTime"`
	} `json:"quotaInfo"`
}

func fetchAntigravityModelQuota(ctx context.Context, cfg pluginConfig, authIndex string) ([]quotaGroup, error) {
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodPost,
		URL:       "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels",
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Content-Type":  "application/json",
			"User-Agent":    "antigravity/1.11.5 windows/amd64",
		},
		Data: "{}",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, providerFailure(resp.StatusCode)
	}

	var payload struct {
		Models json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal([]byte(resp.Body), &payload); err != nil {
		return nil, err
	}

	models, err := decodeAntigravityModels(payload.Models)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no Antigravity quota reported")
	}
	return groupAntigravityModels(models), nil
}

// decodeAntigravityModels walks the models object as a token stream. Decoding
// into a map would work too, but streaming keeps model entries in payload order
// within each group.
func decodeAntigravityModels(raw json.RawMessage) ([]quotaModel, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))

	if token, err := decoder.Token(); err != nil {
		return nil, err
	} else if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("invalid Antigravity quota payload")
	}

	var models []quotaModel
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		id, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("invalid Antigravity quota payload")
		}

		var entry antigravityModelEntry
		if err := decoder.Decode(&entry); err != nil {
			return nil, err
		}
		if entry.QuotaInfo == nil || entry.QuotaInfo.RemainingFraction == nil {
			continue
		}
		models = append(models, quotaModel{
			ID:                id,
			DisplayName:       firstNonEmpty(entry.DisplayName, id),
			RemainingFraction: clampFraction(*entry.QuotaInfo.RemainingFraction),
			ResetTime:         entry.QuotaInfo.ResetTime,
		})
	}
	return models, nil
}

// antigravityGroupOrder fixes the order groups are reported in. The provider
// returns its model catalogue in a different order on every call, so preserving
// the payload order would reshuffle the Pi UI between refreshes.
var antigravityGroupOrder = []string{"Pro Models", "Flash Models", "Thinking Models", "Other Models"}

// groupAntigravityModels folds per-model quota into model families. A group
// reports the smallest remaining fraction among its models, since that is the
// limit a user actually hits first.
func groupAntigravityModels(models []quotaModel) []quotaGroup {
	grouped := map[string]*quotaGroup{}

	for _, model := range models {
		name := categorizeAntigravityModel(model.ID)
		group, seen := grouped[name]
		if !seen {
			group = &quotaGroup{
				ID:                strings.ToLower(strings.ReplaceAll(name, " ", "-")),
				Label:             name,
				RemainingFraction: 1,
			}
			grouped[name] = group
		}
		group.Models = append(group.Models, model)
		if model.RemainingFraction < group.RemainingFraction {
			group.RemainingFraction = model.RemainingFraction
		}
		if model.ResetTime != "" && (group.ResetTime == "" || model.ResetTime < group.ResetTime) {
			group.ResetTime = model.ResetTime
		}
	}

	groups := make([]quotaGroup, 0, len(grouped))
	for _, name := range antigravityGroupOrder {
		if group, ok := grouped[name]; ok {
			sort.Slice(group.Models, func(i, j int) bool { return group.Models[i].ID < group.Models[j].ID })
			groups = append(groups, *group)
		}
	}
	return groups
}

func categorizeAntigravityModel(modelID string) string {
	lowered := strings.ToLower(modelID)
	switch {
	case strings.Contains(lowered, "pro"):
		return "Pro Models"
	case strings.Contains(lowered, "flash"):
		return "Flash Models"
	case strings.Contains(lowered, "thinking"):
		return "Thinking Models"
	default:
		return "Other Models"
	}
}

func clampFraction(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return math.Min(1, math.Max(0, v))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
