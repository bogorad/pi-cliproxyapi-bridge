package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// generationServer is a management API whose two xai accounts carry the
// given priorities.
func generationServer(t *testing.T, files string) pluginConfig {
	t.Helper()
	fake := newFakeManagement(t, http.StatusOK, xaiPaceBody(10, time.Now().Add(48*time.Hour)))
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/management/auth-files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(files))
	})
	mux.HandleFunc("/v0/management/routing/strategy", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"strategy": "round-robin"})
	})
	mux.Handle("/v0/management/api-call", fake.server.Config.Handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := fake.config(t, "")
	cfg.advanced.ManagementURL = server.URL + "/v0/management"
	return cfg
}

// serveUsageOn serves usage from one explicit config generation.
func serveUsageOn(t *testing.T, st *pluginState, contract int) usageDocument {
	t.Helper()
	raw, err := handleUsage(st, testClient("k"), url.Values{}, contract)
	return decodeUsage(t, raw, err)
}

func decodeUsage(t *testing.T, raw []byte, err error) usageDocument {
	t.Helper()
	if err != nil {
		t.Fatalf("handleUsage: %v", err)
	}
	var env envelope
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("envelope: %v %s", err, raw)
	}
	if err := json.Unmarshal(env.Result, &resp); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response: %v %d %s", err, resp.StatusCode, resp.Body)
	}
	var doc usageDocument
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func activeOf(t *testing.T, doc usageDocument) string {
	t.Helper()
	active := ""
	for _, a := range doc.Accounts {
		if a.Routing != nil && a.Routing.Active {
			if active != "" {
				t.Fatalf("two active accounts: %s and %s", active, a.AuthIndex)
			}
			active = a.AuthIndex
		}
	}
	return active
}

// Review 2, finding 4: an old configuration's slow refresh that completes
// after the new one's never changes what the new generation serves. Every
// reader sees routing from the same refresh as its quota body.
func TestRoutingFollowsTheCacheGenerationOfItsBody(t *testing.T) {
	resetPaceStore(t)
	oldCfg := generationServer(t, `{"files":[
		{"auth_index":"xai-1","id":"one.json","provider":"xai","priority":100},
		{"auth_index":"xai-2","id":"two.json","provider":"xai","priority":50}]}`)
	newCfg := generationServer(t, `{"files":[
		{"auth_index":"xai-1","id":"one.json","provider":"xai","priority":10},
		{"auth_index":"xai-2","id":"two.json","provider":"xai","priority":90}]}`)
	oldState, newState := newPluginState(oldCfg, nil), newPluginState(newCfg, nil)

	// The old generation's build waits at a barrier until the new one is done.
	release := make(chan struct{})
	entered := make(chan struct{})
	saved := usageBuilder
	usageBuilder = func(ctx context.Context, st *pluginState) (usageDocument, error) {
		if st == oldState {
			close(entered)
			<-release
		}
		return saved(ctx, st)
	}
	t.Cleanup(func() { usageBuilder = saved })

	var oldRaw []byte
	var oldErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		oldRaw, oldErr = handleUsage(oldState, testClient("k"), url.Values{}, contractLatest)
	}()
	<-entered

	if got := activeOf(t, serveUsageOn(t, newState, contractLatest)); got != "xai-2" {
		t.Fatalf("new generation active = %q, want xai-2", got)
	}
	close(release)
	wg.Wait()
	if oldState.lastGood.len() != 2 || newState.lastGood.len() != 2 {
		t.Fatal("each configuration must keep its own last-good quota")
	}

	if got := activeOf(t, decodeUsage(t, oldRaw, oldErr)); got != "xai-1" {
		t.Fatalf("old generation active = %q, want xai-1", got)
	}
	// The old refresh finished last; the new generation's cached body still
	// carries its own routing.
	doc := serveUsageOn(t, newState, contractLatest)
	if got := activeOf(t, doc); got != "xai-2" {
		t.Fatalf("new generation after the old refresh: active = %q, want xai-2", got)
	}
	for _, a := range doc.Accounts {
		if want := map[string]int{"xai-1": 10, "xai-2": 90}[a.AuthIndex]; a.Priority == nil || *a.Priority != want {
			t.Fatalf("%s priority = %v, want %d", a.AuthIndex, a.Priority, want)
		}
	}
	if got := activeOf(t, serveUsageOn(t, oldState, contractLatest)); got != "xai-1" {
		t.Fatalf("old generation cached active = %q, want xai-1", got)
	}
}
