package main

import (
	"context"
	"encoding/json"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Two clients missing the cache at the same time share one upstream read and
// one pace sample, and each still gets its own session binding.
func TestConcurrentUsageMissesShareOneBuild(t *testing.T) {
	resetPaceStore(t)
	resetSessions(t)
	withHostModels(t, []registeredModel{{"xai", "grok-5"}})
	withAffinity(t, map[string]string{"xai|grok-5|header:alpha": "xai-1", "xai|grok-5|header:beta": "xai-2"})
	used("key-a", "header:alpha", "xai", "grok-5", "")
	used("key-b", "header:beta", "xai", "grok-5", "")
	cfg, fake := usageServer(t, xaiPaceBody(10, time.Now().Add(48*time.Hour)))

	var builds atomic.Int32
	entered := make(chan struct{}, 2)
	gate := make(chan struct{})
	saved := usageBuilder
	usageBuilder = func(ctx context.Context, cfg pluginConfig) (usageDocument, error) {
		builds.Add(1)
		entered <- struct{}{}
		<-gate
		return saved(ctx, cfg)
	}
	t.Cleanup(func() { usageBuilder = saved })

	clients := []struct{ key, session string }{{"key-a", "alpha"}, {"key-b", "beta"}}
	bodies := make([][]byte, len(clients))
	var bodiesMu sync.Mutex
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Add(1)
		go func(i int, key, session string) {
			defer wg.Done()
			raw, err := handleUsage(newStateLike(cfg), testClient(key),
				url.Values{"session": {session}, "model": {"grok-5"}}, contractLatest)
			if err != nil {
				t.Error(err)
				return
			}
			var env envelope
			var resp pluginapi.ManagementResponse
			if json.Unmarshal(raw, &env) != nil || json.Unmarshal(env.Result, &resp) != nil {
				t.Errorf("bad envelope %s", raw)
				return
			}
			bodiesMu.Lock()
			bodies[i] = resp.Body
			bodiesMu.Unlock()
		}(i, c.key, c.session)
	}
	<-entered
	// Give the second request time to reach the cache and, without
	// coalescing, start its own build.
	select {
	case <-entered:
	case <-time.After(200 * time.Millisecond):
	}
	close(gate)
	wg.Wait()

	if got := builds.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1 for concurrent misses", got)
	}
	if fake.calls != 1 {
		t.Fatalf("upstream quota reads = %d, want 1", fake.calls)
	}
	if got := len(paceStore.samples("xai-1", "seven-day")); got != 1 {
		t.Fatalf("pace samples = %d, want 1", got)
	}
	var a, b usageDocument
	if json.Unmarshal(bodies[0], &a) != nil || json.Unmarshal(bodies[1], &b) != nil {
		t.Fatalf("bodies: %s / %s", bodies[0], bodies[1])
	}
	if a.Session == nil || b.Session == nil || a.Session.AuthIndex != "xai-1" || b.Session.AuthIndex != "xai-2" {
		t.Fatalf("sessions = %+v / %+v, want each client's own binding", a.Session, b.Session)
	}
	if a.Client == nil || b.Client == nil || a.Client.KeyHint != maskKey("key-a") || b.Client.KeyHint != maskKey("key-b") {
		t.Fatalf("clients = %+v / %+v", a.Client, b.Client)
	}
}
