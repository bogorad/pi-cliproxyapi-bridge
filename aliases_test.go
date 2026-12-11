package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var errTest = errors.New("test failure")

var sampleModels = []registeredModel{
	{"claude", "claude-opus-4-8"},
	{"claude", "claude-opus-5-5"},
	{"claude", "claude-opus-5-5-thinking"},
	{"claude", "claude-sonnet-5"},
	{"claude", "claude-sonnet-5-5"},
	{"antigravity", "claude-sonnet-5-5"},
	{"codex", "gpt-6-sol"},
	{"codex", "gpt-6.1-sol"},
	{"codex", "gpt-6.2-sol"},
	{"codex", "gpt-6.2-sol-mini"},
	{"codex", "gpt-6-luna"},
	{"claude", "claude-haiku-5-5"},
}

// withHostModels replaces the host model list for one test.
func withHostModels(t *testing.T, models []registeredModel) {
	t.Helper()
	saved := hostModels
	hostModels = newHostModelCatalog(func() ([]registeredModel, error) { return models, nil })
	t.Cleanup(func() { hostModels = saved })
}

func aliasFor(t *testing.T, cfg pluginConfig, name string) compiledAlias {
	t.Helper()
	a, ok := cfg.familyAliases[name]
	if !ok {
		t.Fatalf("alias %q missing", name)
	}
	return a
}

func aliasConfig(t *testing.T, advanced string) pluginConfig {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"advanced": advanced})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig(raw)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	return cfg
}

func TestResolveAliasPicksNewestBaseModel(t *testing.T) {
	cfg := defaultConfig()
	cases := map[string]string{
		"opus":     "claude-opus-5-5", // not 4-8, not the -thinking variant
		"sonnet":   "claude-sonnet-5-5",
		"gpt-sol":  "gpt-6.2-sol", // not -mini
		"gpt-luna": "gpt-6-luna",  // a missing minor version counts as 0
	}
	for alias, want := range cases {
		got, ok := resolveAlias(aliasFor(t, cfg, alias), sampleModels, cfg.advanced.ProviderPreference)
		if !ok || got.id != want {
			t.Errorf("%s -> %v/%q, want %q", alias, ok, got.id, want)
		}
	}
	if _, ok := resolveAlias(aliasFor(t, cfg, "fable"), sampleModels, nil); ok {
		t.Error("fable resolved although no fable model is registered")
	}
}

func TestResolveAliasPrefersConfiguredProviderOnTie(t *testing.T) {
	cfg := defaultConfig()
	if got, _ := resolveAlias(aliasFor(t, cfg, "sonnet"), sampleModels, cfg.advanced.ProviderPreference); got.provider != "claude" {
		t.Fatalf("default tie went to %q, want claude", got.provider)
	}
	cfg = aliasConfig(t, `{"provider_preference": ["antigravity", "claude"]}`)
	if got, _ := resolveAlias(aliasFor(t, cfg, "sonnet"), sampleModels, cfg.advanced.ProviderPreference); got.provider != "antigravity" {
		t.Fatalf("tie went to %q, want antigravity", got.provider)
	}
}

func TestAliasConfigOverridesAndDisables(t *testing.T) {
	cfg := aliasConfig(t, `{"aliases": {"opus": "", "Sol-Old": "^gpt-6\\.(1)-sol$"}}`)
	if _, ok := cfg.familyAliases["opus"]; ok {
		t.Error("empty pattern did not disable the built-in opus alias")
	}
	got, ok := resolveAlias(aliasFor(t, cfg, "sol-old"), sampleModels, nil)
	if !ok || got.id != "gpt-6.1-sol" {
		t.Errorf("custom alias -> %q", got.id)
	}
	if _, ok := cfg.familyAliases["sonnet"]; !ok {
		t.Error("configuring one alias must keep the other built-ins")
	}
}

func TestInvalidAliasPatternIsRejected(t *testing.T) {
	raw, _ := json.Marshal(map[string]string{"advanced": `{"aliases": {"bad": "("}}`})
	if _, err := parseConfig(raw); err == nil || !strings.Contains(err.Error(), "aliases") {
		t.Fatalf("invalid alias regexp accepted: err=%v", err)
	}
}

func TestRegisteredModelsFromHostResponse(t *testing.T) {
	got := registeredModelsFrom(pluginapi.HostAuthModelsResponse{Credentials: []pluginapi.HostAuthModels{
		{Provider: "Claude", Models: []string{"claude/claude-opus-5-5", "claude-opus-5-5", " "}},
		{Provider: "codex", Models: []string{"gpt-6.2-sol"}},
		{Provider: "", Models: []string{"orphan"}},
	}})
	// Ids are kept exactly as registered; the prefixed one is a separate route.
	want := []registeredModel{{"claude", "claude-opus-5-5"}, {"claude", "claude/claude-opus-5-5"}, {"codex", "gpt-6.2-sol"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("models = %+v, want %+v", got, want)
	}
}

func TestRouteAliasTargetsProviderAndModel(t *testing.T) {
	withHostModels(t, sampleModels)
	resp, ok := routeAlias(defaultConfig(), "Haiku")
	if !ok || resp.TargetKind != pluginapi.ModelRouteTargetProvider || resp.Target != "claude" || resp.TargetModel != "claude-haiku-5-5" {
		t.Fatalf("route = %+v ok=%v", resp, ok)
	}
	if _, ok := routeAlias(defaultConfig(), "claude-opus-5-5"); ok {
		t.Fatal("a concrete model id must not be treated as an alias")
	}
	if _, ok := routeAlias(defaultConfig(), "fable"); ok {
		t.Fatal("an alias with no matching model must not be claimed")
	}
}

func routeViaRPC(t *testing.T, requested string) pluginapi.ModelRouteResponse {
	t.Helper()
	body, _ := json.Marshal(rpcModelRouteRequest{ModelRouteRequest: pluginapi.ModelRouteRequest{RequestedModel: requested}, HostCallbackID: "cb"})
	raw, err := handleMethod(pluginabi.MethodModelRoute, body)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("envelope: %v %s", err, raw)
	}
	var resp pluginapi.ModelRouteResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestModelRouteMethodClaimsOnlyAliases(t *testing.T) {
	withHostModels(t, sampleModels)
	if resp := routeViaRPC(t, "gpt-sol"); !resp.Handled || resp.Target != "codex" || resp.TargetModel != "gpt-6.2-sol" {
		t.Fatalf("gpt-sol route = %+v", resp)
	}
	for _, concrete := range []string{"claude-opus-5-5", "gpt-6.2-sol", "", "fable"} {
		if resp := routeViaRPC(t, concrete); resp.Handled {
			t.Fatalf("%q was claimed: %+v", concrete, resp)
		}
	}
}

func TestRegistrationKeepsReadOnlyWithoutModelRouter(t *testing.T) {
	if pluginRegistration().Capabilities.ModelRouter {
		t.Fatal("deploy build must keep model_router disabled (read-only reporter)")
	}
}

// Without a host (as in these tests) the model list is unavailable, which
// must publish no aliases and claim no requests rather than fail.
func TestAliasesWithoutHostDegradeQuietly(t *testing.T) {
	saved := hostModels
	hostModels = newHostModelCatalog(fetchHostModels)
	t.Cleanup(func() { hostModels = saved })
	if got := resolvedAliases(defaultConfig()); len(got) != 0 {
		t.Fatalf("aliases = %+v without a host", got)
	}
	if _, ok := routeAlias(defaultConfig(), "opus"); ok {
		t.Fatal("routed an alias without a host model list")
	}
}

// ---- 4.2 well-known ----

func TestResolvedAliasesListsOnlyResolvingAliases(t *testing.T) {
	withHostModels(t, sampleModels)
	got := resolvedAliases(defaultConfig())
	byAlias := map[string]publishedAlias{}
	for _, a := range got {
		byAlias[a.Alias] = a
	}
	if _, ok := byAlias["fable"]; ok {
		t.Fatal("fable published although nothing resolves it")
	}
	raw, _ := json.Marshal(byAlias["opus"])
	if string(raw) != `{"alias":"opus","model":"claude-opus-5-5","provider":"claude","pattern":"^claude-opus-(\\d+)(?:-(\\d+))?$"}` {
		t.Fatalf("opus entry = %s", raw)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Alias >= got[i].Alias {
			t.Fatalf("aliases are not sorted: %+v", got)
		}
	}
}

func TestWellKnownAliasesAreV2Only(t *testing.T) {
	withHostModels(t, sampleModels)
	base := discoveryDocument{
		SchemaVersion:    1,
		BuiltinProviders: map[string]builtinProvider{},
		CustomModelPool:  []customModel{{ID: "m"}},
	}
	without, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	encoded := withAliases(without, resolvedAliases(defaultConfig()))
	var decoded discoveryDocument
	if err := json.Unmarshal(encoded, &decoded); err != nil || len(decoded.Aliases) == 0 {
		t.Fatalf("spliced document does not decode with aliases: %v %s", err, encoded)
	}

	v1 := shapeDiscovery(encoded, contractV1)
	if strings.Contains(string(v1), `"aliases"`) {
		t.Fatalf("v1 carries aliases: %s", v1)
	}
	if string(v1) != string(shapeDiscovery(without, contractV1)) {
		t.Fatalf("v1 is not byte-identical with and without aliases:\n%s\n%s", v1, shapeDiscovery(without, contractV1))
	}

	if !strings.Contains(string(shapeWellKnown(defaultConfig(), without, contractLatest)),
		`{"alias":"opus","model":"claude-opus-5-5","provider":"claude","pattern":"^claude-opus-(\\d+)(?:-(\\d+))?$"}`) {
		t.Fatal("v2 lost the opus resolution")
	}
}

// ---- 6.3 published pattern ----

func TestPublishedAliasCarriesItsPattern(t *testing.T) {
	withHostModels(t, sampleModels)
	var opus *publishedAlias
	for _, a := range resolvedAliases(defaultConfig()) {
		if a.Alias == "opus" {
			a := a
			opus = &a
		}
	}
	if opus == nil {
		t.Fatal("opus is not published")
	}
	if opus.Pattern != `^claude-opus-(\d+)(?:-(\d+))?$` {
		t.Fatalf("pattern = %q", opus.Pattern)
	}
	raw, _ := json.Marshal(opus)
	if !strings.Contains(string(raw), `"pattern":"^claude-opus-(\\d+)(?:-(\\d+))?$"`) {
		t.Fatalf("encoded entry = %s", raw)
	}
}
