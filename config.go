package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// pluginConfig mirrors plugins.configs.pi-bridge.
//
// The everyday settings are checkboxes; everything deployment-specific and
// rarely touched lives in the advanced JSON blob, so the management UI stays a
// short form of toggles.
type pluginConfig struct {
	// AllowAllAPIKeys grants quota to every CLIProxyAPI key. Turning it off
	// restricts access to the keys whose own checkbox is ticked.
	AllowAllAPIKeys *bool `yaml:"allow_all_api_keys"`
	// ShowExtraAnalytics exposes CPA Manager Plus analytics when available.
	ShowExtraAnalytics bool `yaml:"show_extra_analytics"`
	// Advanced holds rarely-changed deployment settings as JSON.
	Advanced string `yaml:"advanced"`

	// selectedKeys holds the per-key checkboxes, keyed by generated field name.
	// The plugin declares one boolean field per proxy API key so operators tick
	// keys in the panel instead of typing them.
	selectedKeys map[string]bool `yaml:"-"`

	advanced advancedConfig `yaml:"-"`

	// familyAliases is the compiled set of built-in plus configured aliases.
	familyAliases map[string]compiledAlias `yaml:"-"`
}

// advancedConfig collects settings that have working defaults and normally
// never change. They are parsed from the Advanced JSON blob.
type advancedConfig struct {
	ManagementURL          string `json:"management_url"`
	ManagementKeyEnv       string `json:"management_key_env"`
	ManagementKeyFile      string `json:"management_key_file"`
	CPAMURL                string `json:"cpam_url"`
	CPAMAdminKeyEnv        string `json:"cpam_admin_key_env"`
	CPAMAdminKeyFile       string `json:"cpam_admin_key_file"`
	UsageTTLSeconds        int    `json:"usage_ttl_seconds"`
	CapabilitiesTTLSeconds int    `json:"capabilities_ttl_seconds"`
	PublicBaseURL          string `json:"public_base_url"`

	// LastGoodMaxAgeSeconds bounds how long the last good quota read of an
	// account is served, marked stale, while its reads fail. 0 or absent
	// means the default (24 h); a negative value turns the fallback off.
	LastGoodMaxAgeSeconds int `json:"last_good_max_age_seconds"`

	// XAIClientVersion is sent as x-grok-client-version on the xAI billing
	// read. Grok rejects clients it considers too old, so a deployment can
	// raise it without a new release.
	XAIClientVersion string `json:"xai_client_version"`

	// AntigravityUserAgent is sent as User-Agent on Antigravity's
	// retrieveUserQuotaSummary read. Google gates first-party Gemini weekly
	// buckets behind an antigravity/cli/<ver> (or antigravity/hub/<ver>)
	// client version, so a deployment can raise it without a new release.
	AntigravityUserAgent string `json:"antigravity_user_agent"`

	// PaceLookbackMinutes is how much quota history the burn rate is fitted
	// over. PaceMinMinutes is the shortest history a pace is published for;
	// right after a reset the estimate is mostly noise.
	PaceLookbackMinutes int `json:"pace_lookback_minutes"`
	PaceMinMinutes      int `json:"pace_min_minutes"`

	// FamilyAliases adds or overrides model family aliases such as "opus":
	// alias -> regexp over registered model ids, every capture group a version
	// component. An empty pattern switches a built-in alias off. Not to be
	// confused with ModelAliases, which maps ids onto the models.dev catalogue.
	FamilyAliases map[string]string `json:"aliases"`
	// ProviderPreference breaks ties when several providers register the same
	// newest model.
	ProviderPreference []string `json:"provider_preference"`
	// ProtectedModels adds model names that can never be aliases, on top of
	// the decision plugin's built-in ones.
	ProtectedModels []string `json:"protected_models"`

	// QuotaWindows replaces the built-in description of where a provider's
	// quota numbers live, keyed by provider ("claude", "codex"). Providers
	// change the shape of these payloads without warning; the built-in rules
	// list both the current and the previous shape, and setting this lets a
	// deployment answer the next change by editing configuration instead of
	// waiting for a release.
	QuotaWindows map[string][]quotaRule `json:"quota_windows"`

	// ModelAliases rebinds a proxy model id onto a different models.dev id.
	// Proxy model names rarely match the catalogue exactly, and a near-miss
	// silently yields the wrong context window, so the mapping is explicit.
	ModelAliases map[string]string `json:"model_aliases"`

	// ModelOverrides sets metadata directly for models the catalogue does not
	// know, or where its numbers are wrong for this deployment. It wins over
	// both the alias and the catalogue.
	ModelOverrides map[string]modelOverride `json:"model_overrides"`
}

// modelOverride carries hand-written metadata for one model id. Absent fields
// fall through to the catalogue rather than zeroing it.
type modelOverride struct {
	Name          string     `json:"name"`
	ContextWindow int        `json:"context_window"`
	MaxTokens     int        `json:"max_tokens"`
	Reasoning     *bool      `json:"reasoning"`
	Cost          *modelCost `json:"cost"`
}

const (
	// maxTTLSeconds caps the cache TTLs at one day.
	maxTTLSeconds = 24 * 60 * 60
	// maxPaceMinutes caps the pace lookback and minimum span at one week.
	maxPaceMinutes = 7 * 24 * 60
)

// camelCaseAdvancedKeys accepts the spellings the approved OpenSpec change
// uses next to the repository's snake_case ones, so a value pasted from the
// artifacts is applied rather than silently ignored as an unknown key.
var camelCaseAdvancedKeys = map[string]string{
	"paceLookbackMinutes": "pace_lookback_minutes",
	"paceMinMinutes":      "pace_min_minutes",
	"providerPreference":  "provider_preference",
	"protectedModels":     "protected_models",
}

// normalizeAdvancedKeys rewrites the camelCase spellings to snake_case. Both
// spellings of one key may be given only with the same value.
func normalizeAdvancedKeys(blob []byte) ([]byte, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(blob, &raw); err != nil {
		return nil, fmt.Errorf("advanced must be a JSON object: %w", err)
	}
	changed := false
	for camel, snake := range camelCaseAdvancedKeys {
		value, ok := raw[camel]
		if !ok {
			continue
		}
		if existing, both := raw[snake]; both && !sameJSON(existing, value) {
			return nil, fmt.Errorf("advanced: %s and %s are the same setting with different values; keep one", camel, snake)
		}
		raw[snake] = value
		delete(raw, camel)
		changed = true
	}
	if !changed {
		return blob, nil
	}
	return json.Marshal(raw)
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func defaultAdvanced() advancedConfig {
	return advancedConfig{
		ManagementURL:    "http://127.0.0.1:8317/v0/management",
		ManagementKeyEnv: "MANAGEMENT_PASSWORD",
		CPAMURL:          "http://cpa-manager-plus:18317",
		// The plugin is the only caller that reaches the providers, so this TTL
		// is what keeps their per-account rate limits happy. Clients cache far
		// more briefly and simply re-read this document.
		UsageTTLSeconds:        120,
		CapabilitiesTTLSeconds: 300,
		LastGoodMaxAgeSeconds:  defaultLastGoodMaxAgeSeconds,
		XAIClientVersion:       "1.0.13",
		AntigravityUserAgent:   "antigravity/cli/1.5.29",
		PaceLookbackMinutes:    60,
		PaceMinMinutes:         15,
		ProviderPreference:     []string{"claude", "codex"},
	}
}

func defaultConfig() pluginConfig {
	allowAll := true
	// The built-in patterns are constants, so compiling them cannot fail.
	aliases, _ := compileAliases(nil, nil)
	return pluginConfig{
		AllowAllAPIKeys: &allowAll,
		advanced:        defaultAdvanced(),
		familyAliases:   aliases,
	}
}

// parseConfig decodes the plugins.configs.<id> YAML block supplied at
// plugin.register.
func parseConfig(raw []byte) (pluginConfig, error) {
	cfg := pluginConfig{}
	block := map[string]any{}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return pluginConfig{}, fmt.Errorf("decode plugin config: %w", err)
		}
		if err := yaml.Unmarshal(raw, &block); err != nil {
			return pluginConfig{}, fmt.Errorf("decode plugin config: %w", err)
		}
	}

	// An omitted checkbox means "all keys", matching the documented default.
	if cfg.AllowAllAPIKeys == nil {
		allowAll := true
		cfg.AllowAllAPIKeys = &allowAll
	}

	// Per-key checkboxes carry generated names, so they are read from the raw
	// block rather than from declared struct fields.
	cfg.selectedKeys = map[string]bool{}
	for name, value := range block {
		if !strings.HasPrefix(name, keyFieldPrefix) {
			continue
		}
		if enabled, ok := value.(bool); ok {
			cfg.selectedKeys[name] = enabled
		}
	}

	adv := defaultAdvanced()
	if blob := strings.TrimSpace(cfg.Advanced); blob != "" {
		normalized, err := normalizeAdvancedKeys([]byte(blob))
		if err != nil {
			return pluginConfig{}, err
		}
		if err := json.Unmarshal(normalized, &adv); err != nil {
			return pluginConfig{}, fmt.Errorf("advanced must be a JSON object: %w", err)
		}
	}

	fallback := defaultAdvanced()
	if strings.TrimSpace(adv.ManagementURL) == "" {
		adv.ManagementURL = fallback.ManagementURL
	}
	if strings.TrimSpace(adv.ManagementKeyEnv) == "" && strings.TrimSpace(adv.ManagementKeyFile) == "" {
		adv.ManagementKeyEnv = fallback.ManagementKeyEnv
	}
	if adv.UsageTTLSeconds <= 0 {
		adv.UsageTTLSeconds = fallback.UsageTTLSeconds
	}
	if adv.CapabilitiesTTLSeconds <= 0 {
		adv.CapabilitiesTTLSeconds = fallback.CapabilitiesTTLSeconds
	}
	// Bounded before any conversion to time.Duration, which would otherwise
	// overflow an enormous value into a negative one.
	adv.UsageTTLSeconds = min(adv.UsageTTLSeconds, maxTTLSeconds)
	adv.CapabilitiesTTLSeconds = min(adv.CapabilitiesTTLSeconds, maxTTLSeconds)
	if adv.LastGoodMaxAgeSeconds == 0 {
		adv.LastGoodMaxAgeSeconds = fallback.LastGoodMaxAgeSeconds
	}
	adv.XAIClientVersion = strings.TrimSpace(adv.XAIClientVersion)
	if adv.XAIClientVersion == "" {
		adv.XAIClientVersion = fallback.XAIClientVersion
	}
	adv.AntigravityUserAgent = strings.TrimSpace(adv.AntigravityUserAgent)
	if adv.AntigravityUserAgent == "" {
		adv.AntigravityUserAgent = fallback.AntigravityUserAgent
	}
	if adv.PaceLookbackMinutes <= 0 {
		adv.PaceLookbackMinutes = fallback.PaceLookbackMinutes
	}
	if adv.PaceMinMinutes <= 0 {
		adv.PaceMinMinutes = fallback.PaceMinMinutes
	}
	adv.PaceLookbackMinutes = min(adv.PaceLookbackMinutes, maxPaceMinutes)
	adv.PaceMinMinutes = min(adv.PaceMinMinutes, maxPaceMinutes)
	// A minimum longer than the history kept could never be met.
	if adv.PaceMinMinutes > adv.PaceLookbackMinutes {
		adv.PaceMinMinutes = adv.PaceLookbackMinutes
	}
	if len(adv.ProviderPreference) == 0 {
		adv.ProviderPreference = fallback.ProviderPreference
	}
	aliases, err := compileAliases(adv.FamilyAliases, adv.ProtectedModels)
	if err != nil {
		return pluginConfig{}, fmt.Errorf("advanced.aliases: %w", err)
	}
	cfg.familyAliases = aliases
	adv.ManagementURL = strings.TrimRight(strings.TrimSpace(adv.ManagementURL), "/")
	adv.CPAMURL = strings.TrimRight(strings.TrimSpace(adv.CPAMURL), "/")

	cfg.advanced = adv
	return cfg, nil
}

func (c pluginConfig) paceLookback() time.Duration {
	return time.Duration(c.advanced.PaceLookbackMinutes) * time.Minute
}

func (c pluginConfig) paceMinSpan() time.Duration {
	return time.Duration(c.advanced.PaceMinMinutes) * time.Minute
}

// defaultLastGoodMaxAgeSeconds keeps a last good quota read for one day. That
// covers the short read failures seen in practice by far, and a weekly window
// still shows a usable number after it.
const defaultLastGoodMaxAgeSeconds = 24 * 60 * 60

// lastGoodMaxAge is the maximum age of a last good quota read. Zero means the
// fallback is off.
func (c pluginConfig) lastGoodMaxAge() time.Duration {
	if c.advanced.LastGoodMaxAgeSeconds <= 0 {
		return 0
	}
	return time.Duration(c.advanced.LastGoodMaxAgeSeconds) * time.Second
}

func (c pluginConfig) allowAll() bool {
	return c.AllowAllAPIKeys == nil || *c.AllowAllAPIKeys
}

// keyFieldPrefix marks the generated per-key checkbox fields.
const keyFieldPrefix = "key_"

// keyFieldName derives a stable, YAML-safe field name from an API key. It
// embeds only the masked form, so the config file never carries usable key
// material, and the same key always maps to the same checkbox.
func keyFieldName(apiKey string) string {
	var b strings.Builder
	b.WriteString(keyFieldPrefix)
	for _, r := range maskKey(apiKey) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// keySelected reports whether the operator ticked this key's checkbox.
func (c pluginConfig) keySelected(apiKey string) bool {
	return c.selectedKeys[keyFieldName(apiKey)]
}

// readSecret resolves a secret from a file first, then an environment
// variable. The value itself is never logged or returned to clients.
func readSecret(envName, filePath string) string {
	if p := strings.TrimSpace(filePath); p != "" {
		if raw, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	if name := strings.TrimSpace(envName); name != "" {
		return strings.TrimSpace(os.Getenv(name))
	}
	return ""
}

func (c pluginConfig) managementKey() string {
	return readSecret(c.advanced.ManagementKeyEnv, c.advanced.ManagementKeyFile)
}

// defaultCPAMAdminKeyFile is the default location the plugin reads the CPAM
// admin key from, so the secret stays out of config.yaml.
const defaultCPAMAdminKeyFile = "/CLIProxyAPI/cpam-admin-key"

// cpamAdminKey resolves the CPA Manager Plus admin key.
//
// The key is deliberately NOT a config field: a plugin cannot rewrite
// config.yaml, so anything typed into the panel would stay in that file in
// clear text and be readable through the plugin listing. It is read from a
// file or environment variable instead.
func (c pluginConfig) cpamAdminKey() string {
	if key := readSecret(c.advanced.CPAMAdminKeyEnv, c.advanced.CPAMAdminKeyFile); key != "" {
		return key
	}
	return readSecret("CPAM_ADMIN_KEY", defaultCPAMAdminKeyFile)
}

// publicBaseURL is the endpoint clients should call. It defaults to the value
// configured in advanced settings and falls back to the proxy's own address.
func (c pluginConfig) publicBaseURL() string {
	if url := strings.TrimSpace(c.advanced.PublicBaseURL); url != "" {
		return strings.TrimRight(url, "/")
	}
	return strings.TrimSuffix(c.advanced.ManagementURL, "/v0/management") + "/v1"
}
