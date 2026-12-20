package main

import (
	"maps"
	"sort"
	"sync"
)

// usageRecord is the subset of the host's usage.handle payload the bridge
// needs: which provider, model and credential served the request and the
// token counters reported for it.
type usageRecord struct {
	Provider  string `json:"Provider"`
	Model     string `json:"Model"`
	AuthIndex string `json:"AuthIndex"`
	// Alias, APIKey and SessionID feed the session ledger: the model name the
	// client asked for, the client key that sent the request and its session.
	Alias     string `json:"Alias"`
	APIKey    string `json:"APIKey"`
	SessionID string `json:"SessionID"`
	// Failed requests did not serve the session, so they prove no use of it.
	Failed bool `json:"Failed"`
	Detail struct {
		InputTokens     int64 `json:"InputTokens"`
		OutputTokens    int64 `json:"OutputTokens"`
		ReasoningTokens int64 `json:"ReasoningTokens"`
		CachedTokens    int64 `json:"CachedTokens"`
		TotalTokens     int64 `json:"TotalTokens"`
	} `json:"Detail"`
}

type tokenKey struct {
	provider string
	model    string
}

// modelTokenUsage is one model's cumulative token counters since plugin load.
// Totals are cumulative on purpose: clients diff successive snapshots the same
// way they already diff the request counters.
type modelTokenUsage struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Input     int64  `json:"input"`
	Output    int64  `json:"output"`
	Reasoning int64  `json:"reasoning"`
	Cached    int64  `json:"cached"`
	Total     int64  `json:"total"`
}

// tokenStatsMax bounds the distinct provider/model pairs tracked for the
// process lifetime; model churn beyond it is not counted rather than growing
// the map forever.
const tokenStatsMax = 1024

var (
	tokenStatsMu sync.Mutex
	tokenStats   = map[tokenKey]*modelTokenUsage{}
	// accountTokenStats holds total tokens per auth index, then per model.
	// accountTokenPairs counts its entries against the same tokenStatsMax bound.
	accountTokenStats = map[string]map[string]int64{}
	accountTokenPairs int
)

func recordTokenUsage(rec usageRecord) {
	provider := normalizeProvider(rec.Provider)
	if provider == "" || rec.Model == "" {
		return
	}
	tokenStatsMu.Lock()
	defer tokenStatsMu.Unlock()

	key := tokenKey{provider: provider, model: rec.Model}
	entry, ok := tokenStats[key]
	if !ok {
		if len(tokenStats) >= tokenStatsMax {
			return
		}
		entry = &modelTokenUsage{Provider: provider, Model: rec.Model}
		tokenStats[key] = entry
	}

	d := rec.Detail
	entry.Input += d.InputTokens
	entry.Output += d.OutputTokens
	entry.Reasoning += d.ReasoningTokens
	// The host copies the cache-read count into both CachedTokens and
	// CacheReadTokens, and falls back to CacheCreationTokens when there is no
	// read, so CachedTokens alone is the total. Adding the others double-counts.
	entry.Cached += d.CachedTokens
	// Reasoning tokens are part of the output count, so input plus output is the
	// whole request when the host sends no total.
	total := d.TotalTokens
	if total <= 0 {
		total = d.InputTokens + d.OutputTokens
	}
	entry.Total += total
	recordAccountTokens(rec.AuthIndex, rec.Model, total)
}

// recordAccountTokens must be called with tokenStatsMu held.
func recordAccountTokens(authIndex, model string, total int64) {
	if authIndex == "" || total <= 0 {
		return
	}
	models := accountTokenStats[authIndex]
	if _, ok := models[model]; !ok {
		if accountTokenPairs >= tokenStatsMax {
			return
		}
		if models == nil {
			models = map[string]int64{}
			accountTokenStats[authIndex] = models
		}
		accountTokenPairs++
	}
	models[model] += total
}

// tokenModelSnapshot returns the counters sorted by provider then model so the
// payload order is stable between polls. It also sets each account's Tokens
// under the same lock, so one response never mixes two counter states.
func tokenModelSnapshot(accounts []usageAccount) []modelTokenUsage {
	tokenStatsMu.Lock()
	out := make([]modelTokenUsage, 0, len(tokenStats))
	for _, entry := range tokenStats {
		out = append(out, *entry)
	}
	for i := range accounts {
		accounts[i].Tokens = maps.Clone(accountTokenStats[accounts[i].AuthIndex])
	}
	// Sorted after unlocking, so recording never waits on a sort.
	tokenStatsMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	return out
}
