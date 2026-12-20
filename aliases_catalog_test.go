package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// gatedFetch counts fetches and, while gated, blocks each one until released.
type gatedFetch struct {
	calls  atomic.Int32
	gate   chan struct{}
	mu     sync.Mutex
	models []registeredModel
	err    error
}

func (g *gatedFetch) fetch() ([]registeredModel, error) {
	g.calls.Add(1)
	if g.gate != nil {
		<-g.gate
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.models, g.err
}

func (g *gatedFetch) set(models []registeredModel, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.models, g.err = models, err
}

func testCatalog(g *gatedFetch, clock *fakeClock) *hostModelCatalog {
	c := newHostModelCatalog(g.fetch)
	c.now = clock.Now
	c.coldWait = 50 * time.Millisecond
	return c
}

// settle waits for the running refresh, if any, to finish.
func settle(t *testing.T, c *hostModelCatalog) {
	t.Helper()
	c.mu.Lock()
	done := c.inflight
	c.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not finish")
	}
}

func useCatalog(t *testing.T, c *hostModelCatalog) {
	t.Helper()
	saved := hostModels
	hostModels = c
	t.Cleanup(func() { hostModels = saved })
}

// A slow refresh of an expired snapshot must not hold up readers: they keep
// the last good list while exactly one refresh runs.
func TestCatalogReadersNeverWaitOnASlowRefresh(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	g := &gatedFetch{models: sampleModels}
	c := testCatalog(g, clock)
	if _, ok := c.get(); !ok {
		t.Fatal("cold fetch failed")
	}

	g.gate = make(chan struct{})
	clock.Advance(2 * time.Minute) // past freshFor, within maxAge
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if models, ok := c.get(); !ok || len(models) != len(sampleModels) {
				t.Error("reader did not get the last good list")
			}
		}()
	}
	wg.Wait()
	waited := time.Since(start)
	// All readers returned with the gate still closed. The background
	// fetch may not have been scheduled yet, so count it after it finishes.
	close(g.gate)
	settle(t, c)
	if waited > 500*time.Millisecond {
		t.Fatalf("readers waited %v on a gated refresh", waited)
	}
	if got := g.calls.Load(); got != 2 {
		t.Fatalf("fetches = %d, want the cold one plus exactly one refresh", got)
	}
}

// With no snapshot, callers wait a bounded time for a single refresh and then
// pass the request through instead of queueing.
func TestCatalogColdStartIsBoundedAndSingleFlight(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	g := &gatedFetch{models: sampleModels, gate: make(chan struct{})}
	c := testCatalog(g, clock)
	useCatalog(t, c)

	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := routeAlias(defaultConfig(), "opus"); ok {
				t.Error("an alias was claimed without a model list")
			}
		}()
	}
	wg.Wait()
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("cold callers waited %v, want about coldWait", waited)
	}
	if got := g.calls.Load(); got != 1 {
		t.Fatalf("fetches = %d, want 1 shared refresh", got)
	}
	close(g.gate)
	settle(t, c)
	if resp, ok := routeAlias(defaultConfig(), "opus"); !ok || resp.TargetModel != "claude-opus-5-5" {
		t.Fatalf("after the refresh landed: %+v ok=%v", resp, ok)
	}
}

// Repeated failures are retried at most once per retryAfter, and a snapshot
// past maxAge is never used however often refreshes fail.
func TestCatalogFailureBacksOffAndExpires(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	g := &gatedFetch{models: sampleModels}
	c := testCatalog(g, clock)
	useCatalog(t, c)
	if _, ok := c.get(); !ok {
		t.Fatal("cold fetch failed")
	}

	g.set(nil, errTest)
	clock.Advance(2 * time.Minute)
	c.get()
	settle(t, c)
	for i := 0; i < 10; i++ {
		if _, ok := c.get(); !ok {
			t.Fatal("a snapshot within maxAge must still be served")
		}
	}
	settle(t, c)
	if got := g.calls.Load(); got != 2 {
		t.Fatalf("fetches = %d within the back-off, want 2", got)
	}
	clock.Advance(catalogRetryAfter)
	c.get()
	settle(t, c)
	if got := g.calls.Load(); got != 3 {
		t.Fatalf("fetches = %d after the back-off, want 3", got)
	}

	clock.Advance(catalogMaxAge)
	if _, ok := c.get(); ok {
		t.Fatal("a snapshot past maxAge was used")
	}
	settle(t, c)
	if _, ok := routeAlias(defaultConfig(), "opus"); ok {
		t.Fatal("an alias was routed from an expired snapshot")
	}
}

// A target the host stops listing is no longer routed after the next
// refresh.
func TestCatalogRetiredTargetStopsRouting(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	g := &gatedFetch{models: []registeredModel{{"claude", "claude-opus-5-5"}}}
	c := testCatalog(g, clock)
	useCatalog(t, c)
	if _, ok := routeAlias(defaultConfig(), "opus"); !ok {
		t.Fatal("opus did not resolve")
	}
	g.set([]registeredModel{{"claude", "claude-sonnet-5-5"}}, nil)
	clock.Advance(2 * time.Minute)
	routeAlias(defaultConfig(), "opus") // serves the old snapshot, starts the refresh
	settle(t, c)
	if resp, ok := routeAlias(defaultConfig(), "opus"); ok {
		t.Fatalf("retired target still routed: %+v", resp)
	}
}
