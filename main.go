package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) {
		return 1;
	}
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
		stored_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pluginName    = "pi-bridge"
	pluginVersion = "0.14.6"

	// pluginSchemaVersion is pinned rather than taken from the SDK, so an SDK
	// bump never silently changes how the host talks to the plugin. 6 is the
	// first schema whose management JSON responses are passed through without
	// HTML escaping; nothing newer gates a capability this plugin declares.
	pluginSchemaVersion = pluginabi.SchemaVersionRawManagementResponse

	routePanel        = "/panel"
	routeCapabilities = "/capabilities"
	routeUsage        = "/usage"
	routeWellKnown    = "/well-known"

	// legacyRoutePrefix keeps the paths used while the plugin was being tested
	// working, so a client can be updated after the server rather than with it.
	legacyRoutePrefix = "/dev"

	// contractHeader selects the response contract. Absent means v1, which is
	// byte-compatible with the sidecar so an unmigrated client keeps working.
	contractHeader = "X-Pi-Contract"
	contractV1     = 1
	contractLatest = 2

	// documentationURL is surfaced to clients still on v1 so the warning they
	// show can point at the upgrade instructions.
	documentationURL = "https://github.com/abix5/pi-cliproxyapi-bridge#pi-bridge"
)

// ---- host RPC envelope ----

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml,omitempty"`
	SchemaVersion uint32 `json:"schema_version,omitempty"`
}

type registration struct {
	SchemaVersion uint32                   `json:"schema_version"`
	Metadata      pluginapi.Metadata       `json:"metadata"`
	Capabilities  registrationCapabilities `json:"capabilities"`
}

type registrationCapabilities struct {
	UsagePlugin   bool `json:"usage_plugin"`
	ManagementAPI bool `json:"management_api"`
	// ModelRouter resolves family aliases such as "opus" for every client.
	ModelRouter bool `json:"model_router"`
}

type managementRegistrationResponse struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

// ---- plugin state ----

// pluginState is one configuration generation: the parsed config and the
// caches built from it. It is replaced as a whole on reconfiguration and read
// with a single atomic load, so a request never mixes an old config with a new
// cache, and the hot model.route path takes no lock at all.
type pluginState struct {
	cfg pluginConfig
	err error
	// cache holds the rendered usage and well-known documents.
	cache *ttlCache
	// lastGood holds the last good quota groups per account for this
	// configuration generation.
	lastGood *lastGoodStore
}

func newPluginState(cfg pluginConfig, err error) *pluginState {
	// A new configuration generation gets a fresh auth-file plan cache.
	cfg.claudePlans = newClaudePlanCache()
	return &pluginState{
		cfg:      cfg,
		err:      err,
		cache:    newTTLCache(),
		lastGood: &lastGoodStore{},
	}
}

var (
	state      atomic.Pointer[pluginState]
	refreshers = newRateLimiter()
)

func init() {
	state.Store(newPluginState(defaultConfig(), nil))
}

func currentState() *pluginState {
	return state.Load()
}

func currentConfig() (pluginConfig, error) {
	st := currentState()
	return st.cfg, st.err
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) (rc C.int) {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	// pluginCall recovers handler panics; this catches the cgo shim itself.
	defer func() {
		if r := recover(); r != nil {
			writeResponse(response, errorEnvelope("plugin_panic", fmt.Sprintf("recovered from panic: %v", r)))
			rc = 1
		}
	}()
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	name := C.GoString(method)
	raw, failed := pluginCall(name, uint64(requestLen), func(n int) []byte {
		if request == nil {
			return nil
		}
		if name == pluginabi.MethodModelRoute {
			// Every inference request is routed through here. The router
			// reads one string from the envelope and copies it, so it gets a
			// view of the host buffer, valid for this call, instead of a copy
			// of the whole request body.
			return unsafe.Slice((*byte)(unsafe.Pointer(request)), n)
		}
		// n is bounded by envelopeLimit, which fits a C.int.
		return C.GoBytes(unsafe.Pointer(request), C.int(n))
	})
	writeResponse(response, raw)
	if failed {
		return 1
	}
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, length C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = length
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		applyLifecycleConfig(request)
		return okEnvelope(pluginRegistration())

	case pluginabi.MethodUsageHandle:
		var record usageRecord
		if len(request) > 0 {
			_ = json.Unmarshal(request, &record)
		}
		recordTokenUsage(record)
		sessions.observe(record)
		return okEnvelope(struct{}{})

	case pluginabi.MethodManagementRegister:
		// Routes are registered as resources: resource requests are not
		// management-authenticated, so the plugin can accept an ordinary
		// CLIProxyAPI API key instead of the CPA Management Key.
		//
		// Only the panel declares a Menu. A menu entry is opened by the
		// management UI with a plain browser navigation, which cannot carry
		// an Authorization header, so a bearer-protected API route listed as
		// a menu item would always render as 401 for a human clicking it.
		return okEnvelope(managementRegistrationResponse{
			Resources: []pluginapi.ResourceRoute{
				{
					Path:        routePanel,
					Menu:        "Pi Bridge",
					Description: "Provider quota for the Pi CLIProxyAPI extension.",
				},
				{
					Path:        routeCapabilities,
					Description: "Capability contract consumed by the Pi CLIProxyAPI plugin.",
				},
				{
					Path:        routeUsage,
					Description: "Cached provider quota for authorized Pi client keys.",
				},
				{
					Path:        routeWellKnown,
					Description: "Model catalogue served to the Pi extension.",
				},
				// Superseded paths, still served for clients not yet updated.
				{Path: legacyRoutePrefix + routeCapabilities},
				{Path: legacyRoutePrefix + routeUsage},
				{Path: legacyRoutePrefix + routeWellKnown},
			},
		})

	case pluginabi.MethodManagementHandle:
		return handleResourceRequest(request)

	case pluginabi.MethodModelRoute:
		return handleModelRoute(request)

	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func applyLifecycleConfig(request []byte) {
	var lifecycle lifecycleRequest
	if len(request) > 0 {
		_ = json.Unmarshal(request, &lifecycle)
	}
	parsed, err := parseConfig(lifecycle.ConfigYAML)
	if err != nil {
		// Fail closed: keep no client keys so every request is refused until
		// the operator fixes the configuration.
		state.Store(newPluginState(defaultConfig(), err))
		return
	}
	state.Store(newPluginState(parsed, nil))
}

// keyCheckboxFields declares one checkbox per API key the proxy accepts, so the
// management UI renders a tickable list instead of a free-text field. The panel
// only turns enum fields into pickers and treats array fields as raw JSON, so
// booleans are the one control that gives a real choice.
//
// Registration is synchronous, so this is best effort: an unreachable
// management API yields no checkboxes rather than a failed plugin load.
func keyCheckboxFields(cfg pluginConfig) []pluginapi.ConfigField {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	keys, err := cfg.fetchAPIKeys(ctx)
	if err != nil {
		return nil
	}

	fields := make([]pluginapi.ConfigField, 0, len(keys))
	seen := map[string]bool{}
	for _, key := range keys {
		if key = strings.TrimSpace(key); key == "" {
			continue
		}
		name := keyFieldName(key)
		if seen[name] {
			continue
		}
		seen[name] = true
		fields = append(fields, pluginapi.ConfigField{
			Name:        name,
			Type:        pluginapi.ConfigFieldTypeBoolean,
			Description: "Let " + maskKey(key) + " read provider quota.",
		})
	}
	return fields
}

func pluginRegistration() registration {
	cfg, _ := currentConfig()

	fields := []pluginapi.ConfigField{
		{Name: "allow_all_api_keys", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Let every CLIProxyAPI API key read provider quota. Turn off to pick individual keys below. Default: on."},
	}
	fields = append(fields, keyCheckboxFields(cfg)...)
	fields = append(fields,
		pluginapi.ConfigField{Name: "show_extra_analytics", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Use CPA Manager Plus for curated model prices and extra analytics. Its admin key is read from /CLIProxyAPI/cpam-admin-key or $CPAM_ADMIN_KEY, never from this config."},
		// The management API runs every field description through
		// html.EscapeString before the panel renders it as text, so a literal
		// quote arrives as &#34; and JSON examples become unreadable. Keep this
		// text free of quotes, angle brackets and ampersands; the README carries
		// the full examples.
		pluginapi.ConfigField{Name: "advanced", Type: pluginapi.ConfigFieldTypeString, Description: "Optional JSON overriding defaults that rarely change: cache TTLs, model aliases and overrides, and quota window rules. Leave empty otherwise. See the plugin README for the keys and examples."},
	)

	return registration{
		SchemaVersion: pluginSchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             pluginName,
			Version:          pluginVersion,
			Author:           "self-hosted",
			GitHubRepository: "https://github.com/abix5/pi-cliproxyapi",
			ConfigFields:     fields,
		},
		// This fork reports quota without intercepting inference requests.
		Capabilities: registrationCapabilities{UsagePlugin: true, ManagementAPI: true, ModelRouter: false},
	}
}

// ---- request handling ----

func handleResourceRequest(raw []byte) ([]byte, error) {
	var req pluginapi.ManagementRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("decode management request: %w", err)
		}
	}

	// The panel carries no secrets and is reached by browser navigation, so it
	// is served before authentication and independently of configuration state.
	if strings.HasSuffix(req.Path, routePanel) {
		return okEnvelope(panelResponse())
	}

	st := currentState()
	cfg := st.cfg
	if st.err != nil {
		return okEnvelope(jsonResponse(http.StatusServiceUnavailable, map[string]string{"error": "plugin configuration is invalid"}))
	}

	// Authorization is checked against the keys CLIProxyAPI itself accepts.
	// If that list cannot be read the plugin fails closed rather than serving
	// quota to an unverified caller.
	authCtx, cancelAuth := context.WithTimeout(context.Background(), 15*time.Second)
	knownKeys, keysErr := cfg.fetchAPIKeys(authCtx)
	cancelAuth()
	if keysErr != nil {
		return okEnvelope(jsonResponse(http.StatusServiceUnavailable, map[string]string{"error": "cannot verify credentials"}))
	}

	client, ok := authenticate(cfg, knownKeys, req.Headers)
	if !ok {
		return okEnvelope(jsonResponse(http.StatusUnauthorized, map[string]string{"error": "unauthorized"}))
	}

	switch {
	case strings.HasSuffix(req.Path, routeCapabilities):
		return handleCapabilities(cfg, client, contractFrom(req.Headers))
	case strings.HasSuffix(req.Path, routeUsage):
		return handleUsage(st, client, req.Query, contractFrom(req.Headers))
	case strings.HasSuffix(req.Path, routeWellKnown):
		return handleWellKnown(st, req.Query, contractFrom(req.Headers))
	default:
		return okEnvelope(jsonResponse(http.StatusNotFound, map[string]string{"error": "not found"}))
	}
}

// contractFrom resolves the requested response contract. Anything absent,
// malformed, or older resolves to v1, so a client that knows nothing about
// contracts receives exactly what the sidecar served.
func contractFrom(headers http.Header) int {
	if headers == nil {
		return contractV1
	}
	requested, err := strconv.Atoi(strings.TrimSpace(headers.Get(contractHeader)))
	if err != nil || requested < contractV1 {
		return contractV1
	}
	if requested > contractLatest {
		return contractLatest
	}
	return requested
}

type capabilitiesDocument struct {
	SchemaVersion    int            `json:"schemaVersion"`
	Plugin           string         `json:"plugin"`
	Version          string         `json:"version"`
	Contract         int            `json:"contract"`
	LatestContract   int            `json:"latestContract"`
	Client           clientIdentity `json:"client"`
	Permissions      []string       `json:"permissions"`
	Upstream         upstreamInfo   `json:"upstream"`
	Endpoints        endpointInfo   `json:"endpoints"`
	DocumentationURL string         `json:"documentationUrl"`
}

type upstreamInfo struct {
	CPAVersion string `json:"cpaVersion,omitempty"`
	Panel      string `json:"panel"`
	CPAMMode   string `json:"cpamMode,omitempty"`
}

type endpointInfo struct {
	Usage string `json:"usage"`
}

func handleCapabilities(cfg pluginConfig, client authenticatedClient, contract int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	doc := capabilitiesDocument{
		SchemaVersion:    1,
		Plugin:           pluginName,
		Version:          pluginVersion,
		Contract:         contract,
		LatestContract:   contractLatest,
		Client:           clientIdentity{KeyHint: client.KeyHint},
		Permissions:      client.Permissions,
		Upstream:         upstreamInfo{Panel: "native"},
		Endpoints:        endpointInfo{Usage: routeUsage},
		DocumentationURL: documentationURL,
	}

	if version, err := cfg.cpaVersion(ctx); err == nil {
		doc.Upstream.CPAVersion = version
	}
	if info, ok := cfg.probeCPAM(ctx); ok {
		doc.Upstream.Panel = "cpam"
		doc.Upstream.CPAMMode = info.Mode
	}

	return okEnvelope(jsonResponse(http.StatusOK, doc))
}

func handleUsage(st *pluginState, client authenticatedClient, query url.Values, contract int) ([]byte, error) {
	cfg, usageCache := st.cfg, st.cache
	if !client.allows(permissionUsage) {
		return okEnvelope(jsonResponse(http.StatusForbidden, map[string]string{"error": "usage is not enabled for this key"}))
	}

	// The upstream document is identical for every authorized caller, so one
	// cache entry serves all of them and upstream is polled once per TTL.
	// Contract shaping happens after the cache read.
	const cacheKey = "usage"
	ttl := time.Duration(cfg.advanced.UsageTTLSeconds) * time.Second

	if isTruthy(query.Get("refresh")) {
		// Refresh is rate limited per client so a Pi UI cannot be used to
		// hammer the upstream provider quota endpoints. Reuse the cache TTL as
		// the floor: a manual refresh may skip the wait once the cached copy is
		// due anyway, but it must not poll faster than the providers allow.
		if refreshers.allow(client.KeyHint, ttl) {
			usageCache.invalidate(cacheKey)
		}
	}

	extras := usageExtras{paceMinSpan: cfg.paceMinSpan(), lastGoodMaxAge: cfg.lastGoodMaxAge()}
	// The session lookup is a cheap in-process host call made per request, so
	// clients with different sessions still share one upstream fetch.
	if contract >= contractLatest {
		sessionID, model := strings.TrimSpace(query.Get("session")), strings.TrimSpace(query.Get("model"))
		extras.model = model
		if target, ok := resolveFamilyAlias(cfg, model); ok {
			extras.model = target.id
		}
		if sessionID != "" && model != "" {
			extras.session = lookupSession(cfg, client, sessionID, model, query.Get("provider"))
		}
	}

	// Waiters share the base and optional phases, plus a margin for assembly.
	ctx, cancel := context.WithTimeout(context.Background(), baseQuotaBudget+weeklyBudget+nativeBudget+time.Second)
	defer cancel()

	// Concurrent misses share one build; each caller then attaches its own
	// client, session and pace below.
	// The routing inputs are cached with the bytes of the refresh that read
	// them, so a reader never pairs a body with another refresh's routing.
	encoded, meta, storedAt, err := usageCache.getOrBuildWithMeta(ctx, cacheKey, ttl, func() ([]byte, any, error) {
		doc, err := usageBuilder(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		encoded, err := json.Marshal(doc)
		if err == nil {
			doc.lastGood = st.lastGood.update(doc.Accounts, time.Now(), extras.lastGoodMaxAge)
		}
		return encoded, doc.usageMetadata, err
	})
	if err != nil {
		return okEnvelope(jsonResponse(http.StatusBadGateway, map[string]string{"error": "upstream usage is unavailable"}))
	}
	extras.usageMetadata, _ = meta.(usageMetadata)
	return okEnvelope(rawJSONResponse(http.StatusOK,
		shapeForContract(encoded, contract, client, storedAt, ttl, extras), contract))
}

// usageBuilder reads the upstream quota document; tests wrap it.
var usageBuilder = buildUsage

// usageExtras carries what contract v2 attaches per request, outside the
// shared cache.
type usageExtras struct {
	// paceMinSpan is the shortest history a pace is published for; zero
	// publishes no pace at all.
	paceMinSpan    time.Duration
	lastGoodMaxAge time.Duration
	// session is the requesting session's binding, nil when not asked for.
	session *sessionBinding
	usageMetadata
	// model is the routed model the request asked about, alias resolved;
	// empty for a provider-level routing estimate.
	model string
}

// shapeForContract renders the cached upstream document for one contract
// version. v1 is the sidecar's shape exactly; v2 adds cache provenance, the
// authenticated client hint and the per-window pace.
func shapeForContract(encoded []byte, contract int, client authenticatedClient, storedAt time.Time, ttl time.Duration, extras usageExtras) []byte {
	if contract < contractLatest {
		return encoded
	}

	var doc usageDocument
	if err := json.Unmarshal(encoded, &doc); err != nil {
		return encoded
	}
	now := time.Now()
	for i := range doc.Accounts {
		for j := range doc.Accounts[i].Groups {
			group := &doc.Accounts[i].Groups[j]
			group.Stale = resetPassed(group.ResetTime, now)
		}
	}
	doc.Client = &clientIdentity{KeyHint: client.KeyHint}
	doc.Models = tokenModelSnapshot(doc.Accounts)
	doc.Cache = &cacheInfo{
		UpdatedAt: storedAt.UTC().Format(time.RFC3339),
		Stale:     false,
		TTLMs:     int(ttl.Milliseconds()),
	}
	if extras.paceMinSpan > 0 {
		attachPace(&doc, paceStore, extras.paceMinSpan)
	}
	for i := range doc.Accounts {
		a := &doc.Accounts[i]
		if prior, ok := extras.lastGood[i]; ok {
			a.LastGood = prior.visible(now, extras.lastGoodMaxAge)
		}
		if g, ok := extras.weekly[a.AuthIndex]; ok && a.Provider == "antigravity" {
			if resetPassed(g.ResetTime, now) {
				g.Stale = true
				g.Pace = nil
			}
			a.Groups = append(a.Groups, g)
		}
		if a.Provider == "codex" {
			a.PlanType = string(extras.codexPlans[i])
		}
		if a.Provider == "claude" {
			a.PlanType = extras.claudePlans[i]
		}
	}
	attachRouting(&doc, extras.routing, now, extras.model)
	doc.Session = extras.session

	patched, err := json.Marshal(doc)
	if err != nil {
		return encoded
	}
	return patched
}

// handleWellKnown serves the model catalogue. Like usage, the document is
// identical for every authorized caller, so one cache entry serves all.
func handleWellKnown(st *pluginState, query url.Values, contract int) ([]byte, error) {
	cfg, usageCache := st.cfg, st.cache
	const cacheKey = "well-known"
	ttl := time.Duration(cfg.advanced.CapabilitiesTTLSeconds) * time.Second

	if isTruthy(query.Get("refresh")) {
		usageCache.invalidate(cacheKey)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	encoded, _, err := usageCache.getOrBuild(ctx, cacheKey, ttl, func() ([]byte, error) {
		doc, err := buildDiscovery(ctx, cfg, cfg.publicBaseURL())
		if err != nil {
			return nil, err
		}
		return json.Marshal(doc)
	})
	if err != nil {
		return okEnvelope(jsonResponse(http.StatusBadGateway, map[string]string{"error": "upstream model list is unavailable"}))
	}
	return okEnvelope(rawJSONResponse(http.StatusOK, shapeWellKnown(cfg, encoded, contract), contract))
}

// shapeWellKnown renders the cached discovery document for one contract.
func shapeWellKnown(cfg pluginConfig, encoded []byte, contract int) []byte {
	if contract < contractLatest {
		return shapeDiscovery(encoded, contract)
	}
	return withAliases(encoded, resolvedAliases(cfg))
}

// withAliases attaches the alias resolution to an encoded discovery document
// that carries none. The resolution comes from the same freshness-bounded
// resolver as routing, never from the discovery cache, so Pi is never told a
// target the router no longer uses. The rest of the document is left
// byte-for-byte as cached.
func withAliases(encoded []byte, aliases []publishedAlias) []byte {
	if len(aliases) == 0 {
		return encoded
	}
	trimmed := bytes.TrimRight(encoded, " \t\r\n")
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '}' {
		return encoded
	}
	list, err := json.Marshal(aliases)
	if err != nil {
		return encoded
	}
	out := make([]byte, 0, len(trimmed)+len(list)+12)
	out = append(out, trimmed[:len(trimmed)-1]...)
	if len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) > 0 {
		out = append(out, ',')
	}
	out = append(out, `"aliases":`...)
	out = append(out, list...)
	return append(out, '}')
}

// shapeDiscovery strips the v2-only sections for v1 callers, so the document
// stays byte-compatible with what the sidecar served.
func shapeDiscovery(encoded []byte, contract int) []byte {
	if contract >= contractLatest {
		return encoded
	}
	var doc discoveryDocument
	if err := json.Unmarshal(encoded, &doc); err != nil {
		return encoded
	}
	doc.Upstream = nil
	doc.Catalog = nil
	doc.Providers = nil
	doc.Aliases = nil
	for i := range doc.CustomModelPool {
		doc.CustomModelPool[i].FromCatalog = false
		doc.CustomModelPool[i].MetadataSource = ""
	}
	patched, err := json.Marshal(doc)
	if err != nil {
		return encoded
	}
	return patched
}

// withCacheInfo stamps cache provenance onto an already-encoded document.
func isTruthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// ---- response helpers ----

func jsonResponse(status int, payload any) pluginapi.ManagementResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"error":"internal error"}`)
		status = http.StatusInternalServerError
	}
	return rawJSONResponse(status, body, contractV1)
}

// rawJSONResponse echoes the served contract so a client can detect which shape
// it received without parsing the body.
func rawJSONResponse(status int, body []byte, contract int) pluginapi.ManagementResponse {
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":         []string{"application/json; charset=utf-8"},
			"Cache-Control":        []string{"no-store"},
			contractHeader:         []string{strconv.Itoa(contract)},
			"X-Pi-Contract-Latest": []string{strconv.Itoa(contractLatest)},
		},
		Body: body,
	}
}

func okEnvelope(result any) ([]byte, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

// callHost invokes a host callback such as host.auth.models and returns its
// result payload. Without a host (unit tests) it fails cleanly.
func callHost(method string, payload any) (json.RawMessage, error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal host callback %s: %w", method, err)
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	var response C.cliproxy_buffer
	var requestPtr *C.uint8_t
	if len(rawPayload) > 0 {
		cPayload := C.CBytes(rawPayload)
		if cPayload == nil {
			return nil, fmt.Errorf("allocate host callback %s", method)
		}
		defer C.free(cPayload)
		requestPtr = (*C.uint8_t)(cPayload)
	}
	code := C.call_host_api(cMethod, requestPtr, C.size_t(len(rawPayload)), &response)
	if response.ptr != nil {
		// Released on every path, including a rejected length.
		defer C.free_host_buffer(response.ptr, response.len)
	}
	var rawResponse []byte
	if response.ptr != nil && response.len > 0 {
		n, err := hostResponseLen(uint64(response.len))
		if err != nil {
			return nil, fmt.Errorf("host callback %s: %w", method, err)
		}
		rawResponse = C.GoBytes(response.ptr, C.int(n))
	}
	if len(rawResponse) == 0 {
		return nil, fmt.Errorf("host callback %s returned no response, code=%d", method, int(code))
	}
	var env envelope
	if err := json.Unmarshal(rawResponse, &env); err != nil {
		return nil, fmt.Errorf("decode host envelope %s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
		}
		return nil, fmt.Errorf("host callback %s failed", method)
	}
	return env.Result, nil
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
