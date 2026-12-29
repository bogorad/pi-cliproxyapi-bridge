package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var httpClient = &http.Client{Timeout: 30 * time.Second}

const (
	managementV0 = "/v0/management"
	managementV8 = "/v8/management"
)

func (c pluginConfig) proxyRoot() string {
	return strings.TrimSuffix(strings.TrimSuffix(c.advanced.ManagementURL, managementV8), managementV0)
}

// getJSON performs an authenticated read-only upstream GET.
// Errors never include the response body so upstream payloads cannot leak
// into client-visible messages or logs.
func getJSON(ctx context.Context, url, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer closeUpstreamResponse(resp)
	return decodeUpstreamJSON(resp, out)
}

func closeUpstreamResponse(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

// managementRequest selects the route family from management_url. The default
// v8 URL can fall back when an older host has no v8 route. The management
// middleware stamps X-CPA-VERSION even on a v8 handler's own 404 response.
func (c pluginConfig) managementRequest(ctx context.Context, method, v0Path, v8Path string, payload any) (*http.Response, bool, error) {
	key := c.managementKey()
	if key == "" {
		return nil, false, fmt.Errorf("management key is not configured")
	}
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			return nil, false, err
		}
	}
	send := func(target string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return httpClient.Do(req)
	}
	base := c.advanced.ManagementURL
	if strings.HasSuffix(base, managementV8) {
		resp, err := send(base + v8Path)
		if err != nil || v0Path == "" || resp.StatusCode != http.StatusNotFound || resp.Header.Get("X-CPA-VERSION") != "" {
			return resp, false, err
		}
		closeUpstreamResponse(resp)
		base = strings.TrimSuffix(base, managementV8) + managementV0
	}
	if v0Path == "" {
		return nil, true, fmt.Errorf("management v8 is required")
	}
	resp, err := send(base + v0Path)
	return resp, true, err
}

func decodeUpstreamJSON(resp *http.Response, out any) error {
	if resp.StatusCode != http.StatusOK {
		return quotaHTTPError{status: resp.StatusCode, management: true}
	}
	if out == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode upstream response: %w", err)
	}
	return nil
}

// getManagementJSON uses the same destination for both route families when
// legacyOut is nil.
func (c pluginConfig) getManagementJSON(ctx context.Context, v0Path, v8Path string, out, legacyOut any) error {
	resp, legacy, err := c.managementRequest(ctx, http.MethodGet, v0Path, v8Path, nil)
	if err != nil {
		return err
	}
	defer closeUpstreamResponse(resp)
	if legacy && legacyOut != nil {
		out = legacyOut
	}
	return decodeUpstreamJSON(resp, out)
}

// ---- CPA management ----

// fetchAPIKeys reads the API keys CLIProxyAPI itself accepts. The plugin
// authorizes callers against this list so operators never copy key material
// or fingerprints into the plugin configuration.
func (c pluginConfig) fetchAPIKeys(ctx context.Context) ([]string, error) {
	var keys []string
	var resp struct {
		APIKeys []string `json:"api-keys"`
	}
	if err := c.getManagementJSON(ctx, "/api-keys", "/config/access/api-keys", &keys, &resp); err != nil {
		return nil, err
	}
	if keys == nil {
		keys = resp.APIKeys
	}
	return keys, nil
}

// fetchModels reads the model list the proxy serves.
//
// /v1/models is a client endpoint and rejects the management key, so discovery
// borrows one of the proxy's own API keys. The plugin already reads that list
// to authorize callers, so this introduces no new secret.
func (c pluginConfig) fetchModels(ctx context.Context) ([]upstreamModel, error) {
	keys, err := c.fetchAPIKeys(ctx)
	if err != nil {
		return nil, err
	}
	var clientKey string
	for _, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			clientKey = key
			break
		}
	}
	if clientKey == "" {
		return nil, fmt.Errorf("proxy has no API key to read the model list with")
	}

	// The model list lives on the proxy root, not under the management prefix.
	var resp struct {
		Data []upstreamModel `json:"data"`
	}
	if err := getJSON(ctx, c.proxyRoot()+"/v1/models", clientKey, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

type authFilesResponse struct {
	Files []authFile `json:"files"`
}

type authFile struct {
	AuthIndex     string `json:"auth_index"`
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	Type          string `json:"type"`
	Label         string `json:"label"`
	Email         string `json:"email"`
	Account       string `json:"account"`
	ProjectID     string `json:"project_id"`
	Status        string `json:"status"`
	StatusMessage string `json:"status_message"`
	Disabled      bool   `json:"disabled"`
	Unavailable   bool   `json:"unavailable"`
	RuntimeOnly   bool   `json:"runtime_only"`
	SupportsQuota bool   `json:"supports_quota"`
	QuotaPluginID string `json:"quota_plugin_id"`
	Success       int    `json:"success"`
	Failed        int    `json:"failed"`
	LastRefresh   string `json:"last_refresh"`
	UpdatedAt     string `json:"updated_at"`
	// ID, Priority, Weight and NextRetryAfter feed the routing view: the
	// host orders fill-first candidates by ID, picks the highest available
	// priority tier, and skips credentials cooling down until NextRetryAfter.
	ID             string   `json:"id"`
	Priority       *flexInt `json:"priority"`
	Weight         *flexInt `json:"weight"`
	NextRetryAfter string   `json:"next_retry_after"`
	// Scope quota history to the workspace reported by management.
	IDToken *codexIdentity `json:"id_token,omitempty"`
}

// Read only the workspace ID and plan from management metadata. Opaque tokens or
// malformed metadata must not break other accounts or enter the cache.
type codexIdentity struct {
	AccountID string   `json:"chatgpt_account_id"`
	PlanType  authPlan `json:"plan_type,omitempty"`
	invalid   bool
}

func (id *codexIdentity) UnmarshalJSON(raw []byte) error {
	type fields codexIdentity
	var decoded fields
	if err := json.Unmarshal(raw, &decoded); err != nil {
		*id = codexIdentity{invalid: true}
		return nil
	}
	*id = codexIdentity(decoded)
	return nil
}

// Ignore unknown plans without losing an otherwise usable workspace.
type authPlan string

func (p *authPlan) UnmarshalJSON(raw []byte) error {
	*p = ""
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		switch plan := strings.ToLower(strings.TrimSpace(value)); plan {
		case "plus", "prolite", "pro", "promax":
			*p = authPlan(plan)
		}
	}
	return nil
}

// flexInt decodes an integer the host may write as a number or a numeric
// string. An unusable value decodes as unset instead of failing the whole
// auth-files list.
type flexInt struct {
	value int64
	set   bool
}

func (f *flexInt) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		*f = flexInt{value: n, set: true}
	} else if v, err := strconv.ParseFloat(text, 64); err == nil && v == math.Trunc(v) && math.Abs(v) < 1<<53 {
		*f = flexInt{value: int64(v), set: true}
	}
	return nil
}

// intOr returns the decoded value, or fallback when the field was absent or
// unusable.
func (f *flexInt) intOr(fallback int64) int64 {
	if f == nil || !f.set {
		return fallback
	}
	return f.value
}

// fetchRoutingStrategy reads routing.strategy through the management API,
// the only place the host exposes it to a plugin. Any failure, or a value the
// host itself would not recognise, reads as the host default round-robin.
func (c pluginConfig) fetchRoutingStrategy(ctx context.Context) string {
	var strategy string
	var resp struct {
		Strategy string `json:"strategy"`
	}
	if err := c.getManagementJSON(ctx, "/routing/strategy", "/config/routing/strategy", &strategy, &resp); err != nil {
		return routingRoundRobin
	}
	return normalizeRoutingStrategy(firstNonEmpty(strategy, resp.Strategy))
}

func (c pluginConfig) fetchAuthFiles(ctx context.Context) ([]authFile, error) {
	var resp authFilesResponse
	if err := c.getManagementJSON(ctx, "/auth-files", "/credentials", &resp, nil); err != nil {
		return nil, err
	}
	return resp.Files, nil
}

type openAICompatResponse struct {
	Providers []openAICompatProvider `json:"openai-compatibility"`
}

type openAICompatProvider struct {
	Name          string                 `json:"name"`
	Prefix        string                 `json:"prefix"`
	BaseURL       string                 `json:"base-url"`
	Disabled      bool                   `json:"disabled"`
	APIKeyEntries []openAICompatKeyEntry `json:"api-key-entries"`
	Keys          []openAICompatKeyEntry `json:"keys"`
}

type openAICompatKeyEntry struct {
	LegacyAuthIndex string `json:"auth-index"`
	AuthIndex       string `json:"auth_index"`
	// api-key is intentionally omitted so raw provider keys never enter plugin memory.
}

func (c pluginConfig) fetchOpenAICompatibility(ctx context.Context) ([]openAICompatProvider, error) {
	var providers []openAICompatProvider
	var resp openAICompatResponse
	if err := c.getManagementJSON(ctx, "/openai-compatibility", "/config/api-keys/openai-compatibility", &providers, &resp); err != nil {
		return nil, err
	}
	return append(providers, resp.Providers...), nil
}

// apiCallRequest is the fixed management passthrough shape. The plugin only
// ever issues provider quota reads through it; it is never driven by client input.
type apiCallRequest struct {
	AuthIndex string            `json:"auth_index,omitempty"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header,omitempty"`
	Data      string            `json:"data,omitempty"`
}

type apiCallResponse struct {
	StatusCode int         `json:"status_code"`
	Body       string      `json:"body"`
	Header     http.Header `json:"header"`
}

func (c pluginConfig) managementAPICall(ctx context.Context, req apiCallRequest) (apiCallResponse, error) {
	httpResp, _, err := c.managementRequest(ctx, http.MethodPost, "/api-call", "/requests/api-call", req)
	if err != nil {
		return apiCallResponse{}, err
	}
	defer closeUpstreamResponse(httpResp)
	var resp apiCallResponse
	err = decodeUpstreamJSON(httpResp, &resp)
	return resp, err
}

// cpaVersion reads the build version exposed on management responses.
func (c pluginConfig) cpaVersion(ctx context.Context) (string, error) {
	resp, _, err := c.managementRequest(ctx, http.MethodGet, "/latest-version", "/server/latest-version", nil)
	if err != nil {
		return "", err
	}
	defer closeUpstreamResponse(resp)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	return resp.Header.Get("X-CPA-VERSION"), nil
}

// cpamPrices is CPAM's model price table, which also carries context limits in
// its raw upstream payload.
type cpamPrices struct {
	Prices map[string]struct {
		Prompt        float64 `json:"prompt"`
		Completion    float64 `json:"completion"`
		CacheRead     float64 `json:"cacheRead"`
		CacheCreation float64 `json:"cacheCreation"`
		SourceModelID string  `json:"sourceModelId"`
		RawJSON       string  `json:"rawJson"`
	} `json:"prices"`
}

// fetchCPAMPrices reads the operator-curated price table from CPA Manager Plus.
// It needs the CPAM admin key, which is separate from the CPA management key.
func (c pluginConfig) fetchCPAMPrices(ctx context.Context) (cpamPrices, error) {
	key := c.cpamAdminKey()
	if key == "" || c.advanced.CPAMURL == "" {
		return cpamPrices{}, fmt.Errorf("CPAM admin key is not configured")
	}
	var out cpamPrices
	if err := getJSON(ctx, c.advanced.CPAMURL+"/v0/management/model-prices", key, &out); err != nil {
		return cpamPrices{}, err
	}
	return out, nil
}

// ---- CPAM ----

type cpamInfo struct {
	Service    string `json:"service"`
	Mode       string `json:"mode"`
	Configured bool   `json:"configured"`
}

// probeCPAM detects a CPA Manager Plus deployment through its unauthenticated
// mode-detection endpoint.
func (c pluginConfig) probeCPAM(ctx context.Context) (cpamInfo, bool) {
	if !c.ShowExtraAnalytics || c.advanced.CPAMURL == "" {
		return cpamInfo{}, false
	}
	var info cpamInfo
	if err := getJSON(ctx, c.advanced.CPAMURL+"/usage-service/info", "", &info); err != nil {
		return cpamInfo{}, false
	}
	if info.Service != "cpa-manager-plus" {
		return cpamInfo{}, false
	}
	return info, true
}
