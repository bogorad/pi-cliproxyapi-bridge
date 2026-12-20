package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// routingDoc builds a document of accounts and the snapshot describing them.
func routingDoc(strategy string, accounts []usageAccount, inputs map[string]routingInput) (*usageDocument, routingSnapshot) {
	return &usageDocument{Accounts: accounts}, routingSnapshot{strategy: strategy, inputs: inputs}
}

func routingOf(t *testing.T, doc *usageDocument, authIndex string) accountRouting {
	t.Helper()
	for _, a := range doc.Accounts {
		if a.AuthIndex == authIndex {
			if a.Routing == nil {
				t.Fatalf("%s has no routing", authIndex)
			}
			return *a.Routing
		}
	}
	t.Fatalf("no account %s", authIndex)
	return accountRouting{}
}

func codexAccount(authIndex string) usageAccount {
	return usageAccount{Provider: "codex", AuthIndex: authIndex, Status: "active", Supported: true}
}

func TestRoutingHigherPriorityWins(t *testing.T) {
	doc, snap := routingDoc(routingRoundRobin,
		[]usageAccount{codexAccount("A"), codexAccount("B"), codexAccount("C")},
		map[string]routingInput{
			"A": {provider: "codex", priority: 100, weight: 1},
			"B": {provider: "codex", priority: 50, weight: 1},
			// C sets no priority: 0, like the host.
		})
	attachRouting(doc, snap, time.Now(), "")

	if got := routingOf(t, doc, "A"); !got.Active || got.Share != 1 {
		t.Fatalf("A = %+v", got)
	}
	for _, id := range []string{"B", "C"} {
		if got := routingOf(t, doc, id); got.Active || got.Share != 0 {
			t.Fatalf("%s = %+v", id, got)
		}
	}
	if *doc.Accounts[0].Priority != 100 || *doc.Accounts[2].Priority != 0 || *doc.Accounts[2].Weight != 1 {
		t.Fatalf("priority/weight = %d %d %d", *doc.Accounts[0].Priority, *doc.Accounts[2].Priority, *doc.Accounts[2].Weight)
	}
	if doc.Routing == nil || doc.Routing.Strategy != routingRoundRobin {
		t.Fatalf("document routing = %+v", doc.Routing)
	}
}

func TestRoutingTopAccountUnavailable(t *testing.T) {
	now := time.Now()
	inputs := map[string]routingInput{
		"A": {provider: "codex", priority: 100, weight: 1},
		"B": {provider: "codex", priority: 50, weight: 1},
	}
	cases := map[string]func(doc *usageDocument, in map[string]routingInput){
		"cooldown": func(_ *usageDocument, in map[string]routingInput) {
			a := in["A"]
			a.nextRetryAfter = now.Add(time.Minute)
			in["A"] = a
		},
		"unavailable": func(doc *usageDocument, _ map[string]routingInput) { doc.Accounts[0].Unavailable = true },
		"disabled":    func(doc *usageDocument, _ map[string]routingInput) { doc.Accounts[0].Disabled = true },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := map[string]routingInput{}
			for k, v := range inputs {
				in[k] = v
			}
			doc, snap := routingDoc(routingRoundRobin, []usageAccount{codexAccount("A"), codexAccount("B")}, in)
			mutate(doc, in)
			attachRouting(doc, snap, now, "")
			if got := routingOf(t, doc, "A"); got.Active || got.Share != 0 {
				t.Fatalf("A = %+v", got)
			}
			if got := routingOf(t, doc, "B"); !got.Active || got.Share != 1 {
				t.Fatalf("B = %+v", got)
			}
		})
	}

	// A cooldown that has expired no longer counts.
	in := map[string]routingInput{
		"A": {provider: "codex", priority: 100, weight: 1, nextRetryAfter: now.Add(-time.Second)},
		"B": {provider: "codex", priority: 50, weight: 1},
	}
	doc, snap := routingDoc(routingRoundRobin, []usageAccount{codexAccount("A"), codexAccount("B")}, in)
	attachRouting(doc, snap, now, "")
	if got := routingOf(t, doc, "A"); !got.Active || got.Share != 1 {
		t.Fatalf("A after cooldown = %+v", got)
	}
}

func TestRoutingWeightedTie(t *testing.T) {
	doc, snap := routingDoc(routingWeightedRoundRobin,
		[]usageAccount{codexAccount("A"), codexAccount("B"), codexAccount("Z")},
		map[string]routingInput{
			"A": {provider: "codex", priority: 100, weight: 3},
			"B": {provider: "codex", priority: 100, weight: 1},
			// A non-positive weight excludes the credential under this strategy.
			"Z": {provider: "codex", priority: 100, weight: 0},
		})
	attachRouting(doc, snap, time.Now(), "")
	if got := routingOf(t, doc, "A"); !got.Active || got.Share != 0.75 {
		t.Fatalf("A = %+v", got)
	}
	if got := routingOf(t, doc, "B"); !got.Active || got.Share != 0.25 {
		t.Fatalf("B = %+v", got)
	}
	if got := routingOf(t, doc, "Z"); got.Active || got.Share != 0 {
		t.Fatalf("Z = %+v", got)
	}
}

func TestRoutingRoundRobinSplitsEvenly(t *testing.T) {
	doc, snap := routingDoc(routingRoundRobin,
		[]usageAccount{codexAccount("A"), codexAccount("B"), codexAccount("C")},
		map[string]routingInput{
			"A": {provider: "codex", weight: 3},
			"B": {provider: "codex", weight: 1},
			"C": {provider: "codex", weight: 0},
		})
	attachRouting(doc, snap, time.Now(), "")
	for _, id := range []string{"A", "B", "C"} {
		if got := routingOf(t, doc, id); !got.Active || got.Share != 0.3333 {
			t.Fatalf("%s = %+v", id, got)
		}
	}
}

func TestRoutingFillFirstTakesTheFirstByID(t *testing.T) {
	doc, snap := routingDoc(routingFillFirst,
		[]usageAccount{codexAccount("A"), codexAccount("B")},
		map[string]routingInput{
			"A": {id: "zeta.json", provider: "codex", priority: 100, weight: 1},
			"B": {id: "alpha.json", provider: "codex", priority: 100, weight: 1},
		})
	attachRouting(doc, snap, time.Now(), "")
	if got := routingOf(t, doc, "B"); !got.Active || got.Share != 1 {
		t.Fatalf("B = %+v", got)
	}
	if got := routingOf(t, doc, "A"); !got.Active || got.Share != 0 {
		t.Fatalf("A = %+v", got)
	}
}

func TestRoutingTiersArePerProvider(t *testing.T) {
	claude := usageAccount{Provider: "claude", AuthIndex: "C1", Status: "active", Supported: true}
	doc, snap := routingDoc(routingRoundRobin,
		[]usageAccount{codexAccount("A"), claude},
		map[string]routingInput{
			"A":  {provider: "codex", priority: 100, weight: 1},
			"C1": {provider: "claude", weight: 1},
		})
	attachRouting(doc, snap, time.Now(), "")
	if got := routingOf(t, doc, "C1"); !got.Active || got.Share != 1 {
		t.Fatalf("claude account = %+v", got)
	}
}

func TestRoutingStrategySpellings(t *testing.T) {
	for in, want := range map[string]string{
		"": routingRoundRobin, "RR": routingRoundRobin, "bogus": routingRoundRobin,
		"wrr": routingWeightedRoundRobin, "Weighted-Round-Robin": routingWeightedRoundRobin,
		"ff": routingFillFirst, "fill-first": routingFillFirst,
	} {
		if got := normalizeRoutingStrategy(in); got != want {
			t.Errorf("normalizeRoutingStrategy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAuthFileRoutingFieldsDecodeTolerantly(t *testing.T) {
	var resp authFilesResponse
	raw := `{"files":[
		{"auth_index":"a","id":"a.json","provider":"codex","priority":100,"weight":3,"next_retry_after":"2026-11-30T10:00:00.5Z"},
		{"auth_index":"b","provider":"codex","priority":"50","weight":"2"},
		{"auth_index":"c","provider":"codex","priority":{"x":1},"weight":-4},
		{"auth_index":"d","provider":"codex"}]}`
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []struct{ priority, weight int64 }{{100, 3}, {50, 2}, {0, 0}, {0, 1}}
	for i, w := range want {
		in := routingInputFor(resp.Files[i])
		if in.priority != w.priority || in.weight != w.weight {
			t.Errorf("file %d: priority %d weight %d, want %d %d", i, in.priority, in.weight, w.priority, w.weight)
		}
	}
	if in := routingInputFor(resp.Files[0]); in.id != "a.json" || in.nextRetryAfter.IsZero() {
		t.Fatalf("file 0 = %+v", in)
	}
}

// routingServer is a management API with two xai accounts at different
// priorities and a configurable strategy endpoint.
func routingServer(t *testing.T, strategyStatus int, strategy string) pluginConfig {
	t.Helper()
	fake := newFakeManagement(t, http.StatusOK, xaiPaceBody(10, time.Now().Add(48*time.Hour)))
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/management/auth-files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"files":[
			{"auth_index":"xai-1","id":"one.json","provider":"xai","priority":100,"weight":3},
			{"auth_index":"xai-2","id":"two.json","provider":"xai","priority":"50"}]}`))
	})
	mux.HandleFunc("/v0/management/routing/strategy", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+xaiTestManagementKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(strategyStatus)
		_ = json.NewEncoder(w).Encode(map[string]string{"strategy": strategy})
	})
	mux.Handle("/v0/management/api-call", fake.server.Config.Handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := fake.config(t, "")
	cfg.advanced.ManagementURL = server.URL + "/v0/management"
	installState(t, cfg)
	return cfg
}

func TestUsageV2PublishesRoutingAndV1IsUnchanged(t *testing.T) {
	resetPaceStore(t)
	cfg := routingServer(t, http.StatusOK, "wrr")

	var doc usageDocument
	v2 := serveUsage(t, cfg, url.Values{}, contractLatest)
	if err := json.Unmarshal(v2, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Routing == nil || doc.Routing.Strategy != routingWeightedRoundRobin {
		t.Fatalf("document routing = %+v", doc.Routing)
	}
	first, second := doc.Accounts[0], doc.Accounts[1]
	if *first.Priority != 100 || *first.Weight != 3 || !first.Routing.Active || first.Routing.Share != 1 {
		t.Fatalf("xai-1 = %+v %+v", first, first.Routing)
	}
	if *second.Priority != 50 || *second.Weight != 1 || second.Routing.Active || second.Routing.Share != 0 {
		t.Fatalf("xai-2 = %+v %+v", second, second.Routing)
	}
	if !bytes.Contains(v2, []byte(`"routing":{"active":true,"share":1}`)) || !bytes.Contains(v2, []byte(`"routing":{"strategy":"weighted-round-robin"}`)) {
		t.Fatalf("v2 shape: %s", v2)
	}

	// v1 is exactly the cached document: no routing fields, and the same
	// bytes whatever the routing snapshot says.
	v1 := serveUsage(t, cfg, url.Values{}, contractV1)
	for _, field := range []string{`"priority"`, `"weight"`, `"routing"`} {
		if bytes.Contains(v1, []byte(field)) {
			t.Fatalf("v1 carries %s: %s", field, v1)
		}
	}
	cached, _, ok := currentState().cache.get("usage")
	if !ok || !bytes.Equal(v1, cached) {
		t.Fatalf("v1 is not the cached document:\n%s\n%s", v1, cached)
	}
}

func TestCodexWorkspaceAndPlanShareMetadata(t *testing.T) {
	var file authFile
	if err := json.Unmarshal([]byte(`{"auth_index":"i","email":"a@example.org","id_token":{"plan_type":" Pro ","chatgpt_account_id":"workspace"}}`), &file); err != nil {
		t.Fatal(err)
	}
	if got := identityForQuota("codex", file); got.scope != "workspace" || file.IDToken.PlanType != "pro" {
		t.Fatal("expected workspace and plan from one metadata object")
	}
}

func TestUsageCodexPlanTypeIsV2Only(t *testing.T) {
	resetPaceStore(t)
	fake := newFakeManagement(t, http.StatusOK, `{"rate_limit":{"primary_window":{"used_percent":12,"reset_at":4070908800,"limit_window_seconds":604800}}}`)
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/management/auth-files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"files":[
			{"auth_index":"max","provider":"codex","weight":1,"id_token":{"plan_type":"promax","chatgpt_account_id":"private-id"}},
			{"auth_index":"regular","type":"openai","weight":7,"id_token":{"plan_type":" PRO "}},
			{"auth_index":"other","provider":"xai","id_token":{"plan_type":"promax"}},
			{"auth_index":"unknown","provider":"codex","id_token":{"plan_type":"private-unknown"}},
			{"auth_index":"opaque","provider":"codex","id_token":"private-opaque"},
			{"auth_index":"invalid","provider":"codex","id_token":{"plan_type":42}},
			{"auth_index":"missing","provider":"codex"},
			{"auth_index":"null","provider":"codex","id_token":null},
			{"auth_index":"shared","provider":"codex","id_token":{"plan_type":"pro"}},
			{"auth_index":"shared","provider":"codex"},
			{"auth_index":"plus","provider":"codex","id_token":{"plan_type":"plus"}},
			{"auth_index":"lite","provider":"codex","id_token":{"plan_type":" ProLite "}},
			{"auth_index":"business","provider":"codex","id_token":{"plan_type":"self_serve_business_prolite"}}]}`))
	})
	mux.Handle("/v0/management/api-call", fake.server.Config.Handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := fake.config(t, "")
	cfg.advanced.ManagementURL = server.URL + "/v0/management"
	installState(t, cfg)

	v2 := serveUsage(t, cfg, nil, contractLatest)
	var doc usageDocument
	if err := json.Unmarshal(v2, &doc); err != nil {
		t.Fatal(err)
	}
	wantPlans := []string{"promax", "pro", "", "", "", "", "", "", "pro", "", "plus", "prolite", ""}
	if len(doc.Accounts) != len(wantPlans) || bytes.Count(v2, []byte(`"planType"`)) != 5 {
		t.Fatal("expected planType only on Codex accounts with a recognized individual plan")
	}
	for index, want := range wantPlans {
		if got := doc.Accounts[index].PlanType; got != want {
			t.Errorf("account %d planType = %q, want %q", index, got, want)
		}
	}
	for i, want := range []int64{1, 7} {
		if got := doc.Accounts[i].Weight; got == nil || *got != want {
			t.Errorf("account %d did not keep its configured weight %d", i, want)
		}
	}
	v1 := serveUsage(t, cfg, nil, contractV1)
	cached, _, ok := currentState().cache.get("usage")
	if !ok || !bytes.Equal(v1, cached) || bytes.Contains(v1, []byte("planType")) {
		t.Fatal("v1 must retain the cached bytes without planType")
	}
	for _, body := range [][]byte{v1, v2} {
		if bytes.Contains(body, []byte("private-")) || bytes.Contains(body, []byte("id_token")) {
			t.Fatal("unexpected private token metadata in usage")
		}
	}
}

func TestRoutingStrategyFailureDefaultsToRoundRobin(t *testing.T) {
	resetPaceStore(t)
	cfg := routingServer(t, http.StatusInternalServerError, "fill-first")
	doc, err := buildUsage(context.Background(), cfg)
	if err != nil {
		t.Fatalf("buildUsage: %v", err)
	}
	if got := doc.routing.strategy; got != routingRoundRobin {
		t.Fatalf("strategy = %q, want round-robin", got)
	}
}
