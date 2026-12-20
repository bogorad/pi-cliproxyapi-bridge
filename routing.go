package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The routing view tells a client which account new requests go to, so it
// can show that account's quota instead of the fullest one. It mirrors the
// host selector (sdk/cliproxy/auth/selector.go in v8.1.8): per provider only
// the highest priority tier of available credentials is eligible, and the
// strategy spreads requests across that tier.
//
// Priority, weight, credential id and cooldown deadline come from the
// management auth-files list on each upstream refresh, and the strategy from
// the management routing/strategy endpoint. Nothing here runs on the request
// routing path: the view is computed when a contract v2 usage document is
// served.

const (
	routingRoundRobin         = "round-robin"
	routingWeightedRoundRobin = "weighted-round-robin"
	routingFillFirst          = "fill-first"
)

// normalizeRoutingStrategy mirrors the host's spelling rules; anything the
// host would not recognise is its default, round-robin.
func normalizeRoutingStrategy(strategy string) string {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "weighted-round-robin", "weightedroundrobin", "wrr":
		return routingWeightedRoundRobin
	case "fill-first", "fillfirst", "ff":
		return routingFillFirst
	default:
		return routingRoundRobin
	}
}

// accountRouting is an account's place in its provider's rotation.
type accountRouting struct {
	// Active is true for the accounts new requests can go to: the available
	// accounts of the highest priority.
	Active bool `json:"active"`
	// Share is the expected fraction of new requests the account receives.
	Share float64 `json:"share"`
}

// documentRouting describes the host's routing configuration.
type documentRouting struct {
	Strategy string `json:"strategy"`
}

// routingInput is what the auth-files list says about one credential.
type routingInput struct {
	id             string
	provider       string
	planType       authPlan // Display metadata only. Never affects routing.
	priority       int64
	weight         int64
	nextRetryAfter time.Time
}

// routingSnapshot is one refresh's view of every credential. It is cached
// with that refresh's document and never modified after the build.
type routingSnapshot struct {
	strategy string
	inputs   map[string]routingInput
	// models is every credential's registered model ids by auth index, from
	// host.auth.models in the same refresh; nil when that read failed.
	models map[string][]string
}

// authModelsFetcher reads the models each credential registers; tests
// replace it.
var authModelsFetcher = fetchAuthModels

// authModelsWait bounds how long a quota build waits for registrations.
// The native call cannot be cancelled, so a build that times out goes on
// without them; tests shorten it.
var authModelsWait = 2 * time.Second

// authModelsCall is the one outstanding host.auth.models call.
type authModelsCall struct {
	started time.Time
	done    chan struct{}
	models  map[string][]string
	err     error
}

var (
	authModelsMu       sync.Mutex
	authModelsInFlight *authModelsCall
)

// authModelsWithin returns the credentials' registrations, or nil when they
// are not available within authModelsWait. At most one native call is
// outstanding at a time: a build joins a call started less than
// authModelsWait ago and otherwise, while an older call is still stuck,
// goes on at once without registrations. The answer is only ever used by
// the build that waited for it, so a late result never changes a document
// already published.
func authModelsWithin(wait time.Duration) map[string][]string {
	now := time.Now()
	authModelsMu.Lock()
	call := authModelsInFlight
	if call == nil {
		call = &authModelsCall{started: now, done: make(chan struct{})}
		authModelsInFlight = call
		go func() {
			models, err := authModelsFetcher()
			authModelsMu.Lock()
			call.models, call.err = models, err
			authModelsInFlight = nil
			authModelsMu.Unlock()
			close(call.done)
		}()
	}
	authModelsMu.Unlock()

	remaining := wait - now.Sub(call.started)
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-call.done:
		if call.err != nil {
			return nil
		}
		return call.models
	case <-timer.C:
		return nil
	}
}

func fetchAuthModels() (map[string][]string, error) {
	raw, err := callHost(pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		return nil, err
	}
	var resp pluginapi.HostAuthModelsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host.auth.models: %w", err)
	}
	out := map[string][]string{}
	for _, cred := range resp.Credentials {
		if index := strings.TrimSpace(cred.AuthIndex); index != "" {
			out[index] = append(out[index], cred.Models...)
		}
	}
	return out, nil
}

// routingInputFor reads the routing fields of one auth file. Priority is 0
// and weight 1 when unset, as in the host; a negative weight counts as 0.
func routingInputFor(file authFile) routingInput {
	weight := file.Weight.intOr(1)
	if weight < 0 {
		weight = 0
	}
	provider := strings.ToLower(strings.TrimSpace(file.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(file.Type))
	}
	return routingInput{
		id:             strings.TrimSpace(file.ID),
		provider:       provider,
		planType:       file.PlanType,
		priority:       file.Priority.intOr(0),
		weight:         weight,
		nextRetryAfter: parseResetTime(file.NextRetryAfter),
	}
}

// attachRouting sets priority, weight and routing on every account and the
// strategy on the document. Only contract v2 calls this.
func attachRouting(doc *usageDocument, snap routingSnapshot, now time.Time, model string) {
	strategy := snap.strategy
	if strategy == "" {
		strategy = routingRoundRobin
	}
	doc.Routing = &documentRouting{Strategy: strategy}

	type member struct {
		index int
		in    routingInput
	}

	// For a named model the host only selects credentials registering it.
	// A provider none of whose credentials registers it keeps the
	// provider-level estimate; so does every provider when no model was
	// named or the registrations are unknown.
	key := routeModelKey(model)
	scoped := key != "" && snap.models != nil
	serving := map[string]bool{}
	if scoped {
		for i := range doc.Accounts {
			in := snap.inputs[doc.Accounts[i].AuthIndex]
			provider := firstNonEmpty(in.provider, doc.Accounts[i].Provider)
			if registersModel(snap.models[doc.Accounts[i].AuthIndex], key) {
				serving[provider] = true
			}
		}
	}

	byProvider := map[string][]member{}
	var order []string
	for i := range doc.Accounts {
		account := &doc.Accounts[i]
		in, ok := snap.inputs[account.AuthIndex]
		if !ok {
			in = routingInput{weight: 1}
		}
		if in.provider == "" {
			in.provider = account.Provider
		}
		priority, weight := int(in.priority), in.weight
		if account.Provider == "codex" {
			account.PlanType = string(in.planType)
		}
		account.Priority = &priority
		account.Weight = &weight
		account.Routing = &accountRouting{}

		if !routingAvailable(account, in, strategy, now) {
			continue
		}
		if serving[in.provider] && !registersModel(snap.models[account.AuthIndex], key) {
			continue
		}
		if _, seen := byProvider[in.provider]; !seen {
			order = append(order, in.provider)
		}
		byProvider[in.provider] = append(byProvider[in.provider], member{index: i, in: in})
	}

	for _, provider := range order {
		members := byProvider[provider]
		top := members[0].in.priority
		for _, m := range members[1:] {
			if m.in.priority > top {
				top = m.in.priority
			}
		}
		var tier []member
		for _, m := range members {
			if m.in.priority == top {
				tier = append(tier, m)
			}
		}

		switch strategy {
		case routingFillFirst:
			// The host takes the first candidate ordered by credential id.
			sort.SliceStable(tier, func(a, b int) bool {
				return routingOrderKey(doc, tier[a].index, tier[a].in) < routingOrderKey(doc, tier[b].index, tier[b].in)
			})
			for n, m := range tier {
				share := 0.0
				if n == 0 {
					share = 1
				}
				doc.Accounts[m.index].Routing = &accountRouting{Active: true, Share: share}
			}
		case routingWeightedRoundRobin:
			var total int64
			for _, m := range tier {
				total += m.in.weight
			}
			for _, m := range tier {
				doc.Accounts[m.index].Routing = &accountRouting{Active: true, Share: roundTo(float64(m.in.weight)/float64(total), 4)}
			}
		default:
			for _, m := range tier {
				doc.Accounts[m.index].Routing = &accountRouting{Active: true, Share: roundTo(1/float64(len(tier)), 4)}
			}
		}
	}
}

// routingAvailable reports whether the host could pick the account for a new
// request at now: enabled, not blocked and, under weighted-round-robin, with
// a positive weight.
//
// Blocking follows the host's availabilityBlock (selector.go in v8.1.8). The
// management list reports an active cooldown as unavailable together with
// its deadline, so an unavailable account is blocked until that deadline and
// selectable again after it, even from a snapshot read before it passed. An
// unavailable account without a deadline (sign-in required, persistent
// error) stays blocked until a refresh says otherwise.
func routingAvailable(account *usageAccount, in routingInput, strategy string, now time.Time) bool {
	if account.Disabled || account.Status == "disabled" {
		return false
	}
	if strategy == routingWeightedRoundRobin && in.weight <= 0 {
		return false
	}
	if account.Unavailable && in.nextRetryAfter.IsZero() {
		return false
	}
	return !in.nextRetryAfter.After(now)
}

// routingOrderKey is the host's fill-first order: the credential id, or the
// auth index when the list carries no id.
func routingOrderKey(doc *usageDocument, index int, in routingInput) string {
	if in.id != "" {
		return in.id
	}
	return doc.Accounts[index].AuthIndex
}

// routeModelKey is the host's canonical model key (canonicalModelKey in
// v8.1.8): the requested name without a trailing thinking suffix such as
// "(high)".
func routeModelKey(model string) string {
	model = strings.TrimSpace(model)
	if strings.HasSuffix(model, ")") {
		if open := strings.LastIndex(model, "("); open > 0 {
			if name := strings.TrimSpace(model[:open]); name != "" {
				return name
			}
		}
	}
	return model
}

// registersModel reports whether a credential's registered ids include key.
// Like the host's ClientSupportsModel the full id is compared
// case-insensitively: "codex/M" is not a registration for "M", nor "M" for
// "codex/M". The host's per-credential selection rewrites (OAuth model
// aliases) are not visible to the plugin and are not applied.
func registersModel(ids []string, key string) bool {
	for _, id := range ids {
		if strings.EqualFold(strings.TrimSpace(id), key) {
			return true
		}
	}
	return false
}
