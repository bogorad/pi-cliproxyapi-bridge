package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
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

	usageMetadata `json:"-"`
}

// usageMetadata travels with the base bytes, never in the v1 document.
type usageMetadata struct {
	// Key by row in this exact document. Auth indices can be absent or
	// repeated, and one account must never inherit another account's plan.
	codexPlans  map[int]authPlan
	claudePlans map[int]string

	routing  routingSnapshot
	weekly   map[string]quotaGroup
	lastGood map[int]lastGoodQuota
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
	// Historical readings are attached at serve time for contract v2 only.
	LastGood    *lastGoodQuota `json:"lastGood,omitempty"`
	observation quotaObservation
	// Priority, Weight and Routing are attached at serve time for contract
	// v2 only; the cached document never carries them, so v1 stays
	// byte-compatible.
	Priority *int            `json:"priority,omitempty"`
	Weight   *int64          `json:"weight,omitempty"`
	Routing  *accountRouting `json:"routing,omitempty"`
	// Tokens is cumulative total tokens per model since plugin load, attached
	// at serve time for contract v2 only, like Priority, Weight and Routing.
	Tokens map[string]int64 `json:"tokens,omitempty"`
	// PlanType is optional provider subscription metadata for contract v2.
	PlanType string `json:"planType,omitempty"`
}

type quotaGroup struct {
	ID                string       `json:"id"`
	Label             string       `json:"label"`
	RemainingFraction float64      `json:"remainingFraction"`
	ResetTime         string       `json:"resetTime,omitempty"`
	Models            []quotaModel `json:"models,omitempty"`
	Stale             bool         `json:"stale,omitempty"`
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
	// Some v1 adapters render a missing value as zero. Keep the wire
	// format, but never treat that placeholder as a historical reading.
	unconfirmed bool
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

const (
	baseQuotaBudget = 60 * time.Second
	weeklyBudget    = 2 * time.Second
)

// nativeBudget bounds the native Codex and Claude key list reads and all of
// their quota reads. It is separate from the base deadline so a slow native
// connection cannot delay or fail the other quotas.
var nativeBudget = 10 * time.Second

func resetPassed(value string, now time.Time) bool {
	reset := parseResetTime(value)
	return !reset.IsZero() && !reset.After(now)
}

func buildUsage(parent context.Context, cfg pluginConfig) (usageDocument, error) {
	ctx, cancel := context.WithTimeout(parent, baseQuotaBudget)
	defer cancel()
	files, err := cfg.fetchAuthFiles(ctx)
	if err != nil {
		return usageDocument{}, err
	}
	defer cfg.pruneClaudePlans(files)

	doc := usageDocument{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Accounts:      []usageAccount{},
		Unsupported:   []string{},
	}

	// The strategy read never fails the document: unknown is round-robin.
	routing := routingSnapshot{strategy: cfg.fetchRoutingStrategy(ctx), inputs: map[string]routingInput{}}

	// Registrations scope the active tier to a requested model. Without them,
	// including when the host does not answer in time, the tier is a
	// provider-level estimate; they never hold up the quota document.
	routing.models = authModelsWithin(authModelsWait)

	compat, compatIndices := openCodeGoCompatProviders(ctx, cfg)
	for _, file := range files {
		if openCodeGoPluginCredential(file) && !strings.EqualFold(accountStatus(file), "disabled") {
			// Credential identifiers differ between the native plugin and
			// the compatibility config even when they use the same key.
			compat = nil
			break
		}
	}

	var weeklyFiles []authFile
	unsupported := map[string]bool{}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return usageDocument{}, err
		}
		routing.inputs[file.AuthIndex] = routingInputFor(file)
		if compatIndices[file.AuthIndex] && !openCodeGoPluginCredential(file) {
			continue
		}
		provider := normalizeProvider(file.Provider)
		if provider == "" {
			provider = normalizeProvider(file.Type)
		}
		if provider == "codex" && file.IDToken != nil && file.IDToken.PlanType != "" {
			if doc.codexPlans == nil {
				doc.codexPlans = make(map[int]authPlan)
			}
			doc.codexPlans[len(doc.Accounts)] = file.IDToken.PlanType
		}
		if provider == "claude" && !file.RuntimeOnly {
			if plan := cfg.claudePlan(ctx, file.Name, file.LastRefresh); plan != "" {
				if doc.claudePlans == nil {
					doc.claudePlans = make(map[int]string)
				}
				doc.claudePlans[len(doc.Accounts)] = plan
			}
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
		if provider == "antigravity" {
			weeklyFiles = append(weeklyFiles, file)
		}
		account.observation.key = identityForQuota(provider, file)
		groups, errQuota := fetchQuota(ctx, cfg, provider, file)
		if errQuota != nil {
			account.Error = errQuota.Error()
			account.observation.temporary = temporaryQuotaFailure(errQuota)
			_, account.observation.missing = errQuota.(noQuotaReading)
		} else if len(groups) > 0 {
			// Groups stays an empty slice otherwise, never null.
			account.Groups = groups
			account.observation.at = time.Now()
		}
		doc.Accounts = append(doc.Accounts, account)
	}

	doc.Accounts = append(doc.Accounts, collectOpenCodeGoAccounts(ctx, cfg, &routing, compat)...)

	// Do not publish even the early observations of a truncated refresh.
	if err := ctx.Err(); err != nil {
		return usageDocument{}, err
	}
	cancel()

	// Native key reads run after the base deadline with their own budget, so
	// a slow Fireworks connection cannot delay or fail the other quotas.
	nativeCtx, nativeCancel := context.WithTimeout(parent, nativeBudget)
	doc.Accounts = append(doc.Accounts, collectNativeKeyAccounts(nativeCtx, cfg, &routing, files, unsupported)...)
	nativeCancel()
	for _, account := range doc.Accounts {
		if len(account.Groups) > 0 {
			paceStore.recordGroups(account.AuthIndex, account.Groups, account.observation.at, cfg.paceLookback())
		}
	}
	for provider := range unsupported {
		doc.Unsupported = append(doc.Unsupported, provider)
	}
	sort.Strings(doc.Unsupported)
	paceStore.prune(time.Now(), cfg.paceLookback())
	doc.routing = routing
	doc.weekly = fetchWeeklyQuotas(parent, cfg, weeklyFiles)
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
	case openCodeGoProvider:
		if openCodeGoPluginCredential(file) && !strings.EqualFold(accountStatus(file), "disabled") {
			return fetchOpenCodeGoPluginQuota(ctx, cfg, file)
		}
		return nil, nil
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

// A successful reply without a usable window leaves prior history alone.
type noQuotaReading string

func (e noQuotaReading) Error() string { return string(e) }

// Keep the original decoder error in v1, including on an empty HTTP 200.
func (r apiCallResponse) decodeQuota(out any) error {
	err := json.Unmarshal([]byte(r.Body), out)
	if err != nil && strings.TrimSpace(r.Body) == "" {
		return noQuotaReading(err.Error())
	}
	return err
}

// providerFailure describes an upstream refusal in a form safe to show a
// client: a status code, never the response body.
func providerFailure(status int) error {
	return quotaHTTPError{status: status}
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
	if err := resp.decodeQuota(&payload); err != nil {
		return nil, err
	}
	groups := applyQuotaRules(payload, cfg.rulesFor("claude"))
	if len(groups) == 0 {
		return nil, noQuotaReading("no Anthropic quota windows found")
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
	if err := resp.decodeQuota(&payload); err != nil {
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
		return nil, noQuotaReading("no Codex quota windows found")
	}

	if payload.RateLimit == nil {
		return nil, noQuotaReading("no Codex quota windows found")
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
		return nil, noQuotaReading("no Codex quota windows found")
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
	if err := resp.decodeQuota(&payload); err != nil {
		return nil, err
	}

	premium := payload.QuotaSnapshots.Premium
	label := "Premium Requests"
	var fraction float64
	confirmed := true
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
	default:
		confirmed = false
	}

	group := simpleGroup(
		"premium-requests",
		label,
		fraction,
		firstNonEmpty(payload.QuotaResetDateUTC, payload.QuotaResetDate),
	)
	group.Models[0].unconfirmed = !confirmed
	return []quotaGroup{group}, nil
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
		return "", noQuotaReading("no xAI billing period found")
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
	if err := resp.decodeQuota(&payload); err != nil {
		if _, empty := err.(noQuotaReading); empty {
			return nil, noQuotaReading("invalid xAI billing payload")
		}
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

const defaultAntigravityUserAgent = "antigravity/cli/1.5.29"

type antigravityBucket struct {
	ModelID           string   `json:"modelId"`
	RemainingFraction *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"resetTime"`
}

func (b antigravityBucket) model(id, name string) quotaModel {
	model := quotaModel{ID: id, DisplayName: name, ResetTime: b.ResetTime}
	if b.RemainingFraction != nil {
		model.RemainingFraction = clampFraction(*b.RemainingFraction)
	} else {
		// Proto3 can omit an exhausted zero. Require a valid reset as
		// evidence, just as for the independent weekly summary.
		model.unconfirmed = !quotaResetSyntax.MatchString(b.ResetTime) || parseResetTime(b.ResetTime).IsZero()
	}
	return model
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

// Preserve the model error text for v1 without classifying the combined
// read as temporary when access to the project has been revoked.
type projectAccessDenied struct{ error }

// The model catalogue is authoritative; project quota is only a fallback.
func fetchAntigravityQuota(ctx context.Context, cfg pluginConfig, file authFile) ([]quotaGroup, error) {
	groups, err := fetchAntigravityModelQuota(ctx, cfg, file.AuthIndex)
	if err == nil && len(groups) > 0 {
		return groups, nil
	}
	if projectID := strings.TrimSpace(file.ProjectID); projectID != "" {
		fallback, errProject := fetchAntigravityProjectQuota(ctx, cfg, file.AuthIndex, projectID)
		if errProject == nil && len(fallback) > 0 {
			return fallback, nil
		}
		var response quotaHTTPError
		if err != nil && errors.As(errProject, &response) && (response.status == http.StatusUnauthorized || response.status == http.StatusForbidden) {
			return nil, projectAccessDenied{err}
		}
	}
	return groups, err
}

// A single optional budget starts only after all providers have their base quota.
func fetchWeeklyQuotas(parent context.Context, cfg pluginConfig, files []authFile) map[string]quotaGroup {
	if len(files) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, weeklyBudget)
	defer cancel()
	weekly := make(map[string]quotaGroup)
	for _, file := range files {
		if ctx.Err() != nil {
			break
		}
		// Order overlapping generations by request start, not response arrival.
		at := time.Now()
		summary, err := fetchAntigravityWeeklySummary(ctx, cfg, file.AuthIndex, strings.TrimSpace(file.ProjectID))
		if ctx.Err() != nil {
			break
		}
		if err == nil {
			summary.recordPace(file.AuthIndex, at, cfg)
			weekly[file.AuthIndex] = summary.quotaGroup
		}
	}
	return weekly
}

func fetchAntigravityWeeklySummary(ctx context.Context, cfg pluginConfig, authIndex, projectID string) (*weeklySummary, error) {
	data := "{}"
	if projectID != "" {
		body, err := json.Marshal(map[string]string{"project": projectID})
		if err != nil {
			return nil, err
		}
		data = string(body)
	}
	ua := firstNonEmpty(strings.TrimSpace(cfg.advanced.AntigravityUserAgent), defaultAntigravityUserAgent)
	resp, err := cfg.managementAPICall(ctx, apiCallRequest{
		AuthIndex: authIndex,
		Method:    http.MethodPost,
		URL:       "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
		Header: map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"Content-Type":  "application/json",
			"User-Agent":    ua,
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

type weeklyBucket struct {
	quotaModel
	bucketID string // upstream identity, never a synthesized display label
	resetAt  time.Time
}

// time.Parse alone accepts single-digit hours, decimal commas and out-of-range offsets.
var quotaResetSyntax = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func (b antigravitySummaryBucket) weeklyObservation(bucketID, groupName string) (weeklyBucket, bool) {
	var reset string
	var resetAt time.Time
	if quotaResetSyntax.MatchString(b.ResetTime) {
		if at, err := time.Parse(time.RFC3339Nano, b.ResetTime); err == nil {
			reset, resetAt = b.ResetTime, at
		}
	}
	var remaining float64
	if b.RemainingFraction != nil {
		remaining = clampFraction(*b.RemainingFraction)
	} else if reset == "" {
		// Proto3 can omit an exhausted zero, but only a valid reset is evidence.
		return weeklyBucket{}, false
	}
	groupName = strings.TrimSpace(groupName)
	id := firstNonEmpty(bucketID, strings.ToLower(strings.ReplaceAll(groupName, " ", "-")))
	row := quotaModel{ID: id, DisplayName: firstNonEmpty(groupName, strings.TrimSpace(b.DisplayName), id), RemainingFraction: remaining, ResetTime: reset}
	return weeklyBucket{quotaModel: row, bucketID: bucketID, resetAt: resetAt}, true
}

func (b weeklyBucket) limitsBefore(other weeklyBucket) bool {
	if b.RemainingFraction != other.RemainingFraction {
		return b.RemainingFraction < other.RemainingFraction
	}
	if (b.ResetTime == "") != (other.ResetTime == "") {
		return b.ResetTime != ""
	}
	if !b.resetAt.Equal(other.resetAt) {
		return b.resetAt.Before(other.resetAt)
	}
	return b.bucketID != "" && other.bucketID != "" && b.bucketID < other.bucketID
}

// Keep upstream identities separate from display IDs. A negative row index
// means the ID was ambiguous or had no usable observation.
type weeklySummary struct {
	quotaGroup
	rows    map[string]int
	limiter string
}

func (s *weeklySummary) recordPace(authIndex string, at time.Time, cfg pluginConfig) {
	if authIndex == "" {
		return
	}
	for id, i := range s.rows {
		if i < 0 {
			continue
		}
		row := s.Models[i]
		key := paceKey{authIndex: authIndex, weeklyBucket: id}
		sample := paceSample{at: at, remaining: row.RemainingFraction, resetAt: parseResetTime(row.ResetTime)}
		var span time.Duration
		if id == s.limiter {
			span = cfg.paceMinSpan()
		}
		if pace := paceStore.record(key, sample, cfg.paceLookback(), span); pace != nil {
			s.Pace = pace
		}
	}
}

// antigravityWeeklyGroup folds all weekly buckets from retrieveUserQuotaSummary
// (such as gemini-weekly and 3p-weekly) into one "seven-day" group whose
// remainingFraction is the lowest weekly bucket remaining. Individual weekly
// buckets are preserved in Models.
func antigravityWeeklyGroup(payload antigravitySummaryPayload) (weeklySummary, bool) {
	rows := make(map[string]int)
	var models []quotaModel
	var limiting weeklyBucket

	for _, grp := range payload.Groups {
		for _, bucket := range grp.Buckets {
			window := strings.ToLower(strings.TrimSpace(bucket.Window))
			bucketID := strings.TrimSpace(bucket.BucketID)
			if window != "weekly" && !(window == "" && strings.HasSuffix(strings.ToLower(bucketID), "-weekly")) {
				continue
			}

			_, duplicate := rows[bucketID]
			if bucketID != "" {
				rows[bucketID] = -1
			}
			candidate, ok := bucket.weeklyObservation(bucketID, grp.DisplayName)
			if !ok {
				continue
			}
			if len(models) == 0 || candidate.limitsBefore(limiting) {
				limiting = candidate
			}
			if bucketID != "" && !duplicate {
				rows[bucketID] = len(models)
			}
			models = append(models, candidate.quotaModel)
		}
	}

	if len(models) == 0 {
		return weeklySummary{}, false
	}
	group := quotaGroup{
		ID:                "seven-day",
		Label:             "7d Weekly",
		RemainingFraction: limiting.RemainingFraction,
		ResetTime:         limiting.ResetTime,
		Models:            models,
	}
	return weeklySummary{quotaGroup: group, rows: rows, limiter: limiting.bucketID}, true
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
	if err := resp.decodeQuota(&payload); err != nil {
		return nil, err
	}

	models := make([]quotaModel, 0, len(payload.Buckets))
	for _, bucket := range payload.Buckets {
		if strings.TrimSpace(bucket.ModelID) == "" {
			continue
		}
		models = append(models, bucket.model(bucket.ModelID, bucket.ModelID))
	}
	return groupAntigravityModels(models), nil
}

type antigravityModelEntry struct {
	DisplayName string             `json:"displayName"`
	QuotaInfo   *antigravityBucket `json:"quotaInfo"`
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
	if err := resp.decodeQuota(&payload); err != nil {
		return nil, err
	}

	models, err := decodeAntigravityModels(payload.Models)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, noQuotaReading("no Antigravity quota reported")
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
		if entry.QuotaInfo == nil {
			continue
		}
		models = append(models, entry.QuotaInfo.model(id, firstNonEmpty(entry.DisplayName, id)))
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
