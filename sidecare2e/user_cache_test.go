//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Cache behavior through the native encoder and dispatch path, backed
// by the hosted suite's in-process provider cache and controllable clock.
// No model or outside service participates.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Two release builds on the bench, the second handing the model its tools in another order as a run goes on, and a week
// of the fleet's charges. The second build's release is held, its alarm naming the tools; and the on-call is paged for
// the model that fell twelve points under its week and for the one under 80%, from the models' sums alone.
func TestE2eUserCache6(t *testing.T) {
	stock := readUserCacheStockRun(t, "CACHE-6")
	closing := newUserCacheClose(t, stock)
	bench := &userCacheFormsModel{id: "fixture-bench", family: "synthetic-b", api: sidecar.InferApiChatCompletions, cache: userCacheFormsAutomatic()}
	var answered atomic.Int64
	respond := func(*computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		stop := (answered.Add(1) - 1) % userCacheBenchCallCount
		return &computetest.FakeInferenceTurn{Deltas: []string{fmt.Sprintf(userCacheBenchAnswer, stop)}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 14}}
	}
	runUserCacheFormsCase(t, newUserCacheFormsSeller([]*userCacheFormsModel{bench}, respond), time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		checkUserCacheReleases(world.t, ctx, world, closing, stock, bench)
		checkUserCacheFleet(world.t, ctx, world.directComputeWorld, closing)
		closing.finish(ctx, world.t)
		stock.finish(world.t)
	})
}

// The windows CACHE-9's journeys rest on, without a world. The direct burst inherits its salt and key until the strict
// cap. A TEE burst needs a measured hit before it can continue on a new run.
func TestCacheProgramBurstWindows(t *testing.T) {
	for _, kind := range []sidecar.InferCatalogKind{sidecar.InferCatalogKindDirect, sidecar.InferCatalogKindTee} {
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		fixture, err := sidecar.NewInferCacheTestFixture(clock)
		if err != nil {
			t.Fatal(err)
		}
		use := func(run sidecar.Id, cached uint64) (sidecar.Id, string) {
			t.Helper()
			root, key, err := fixture.Burst(kind, run, cached)
			if err != nil || key == "" {
				t.Fatalf("record cache use: %v", err)
			}
			return root, key
		}
		first := sidecar.NewId()
		root, key := use(first, 0)
		if root != first {
			t.Fatal("first run did not draw its own placement")
		}
		if kind == sidecar.InferCatalogKindTee {
			clock.Advance(20 * time.Minute)
			use(first, 5900)
		}
		for range 5 {
			clock.Advance(30 * time.Second)
			if r, k := use(sidecar.NewId(), 5900); r != root || k != key {
				t.Fatal("a warm run lost its placement")
			}
		}
		clock.Advance(25 * time.Minute)
		next, nextKey := use(sidecar.NewId(), 0)
		if shared := kind == sidecar.InferCatalogKindDirect; (next == root) != shared || (nextKey == key) != shared {
			t.Fatal("25 minute gap did not distinguish direct and measured cache lifetimes")
		}
		clock.Advance(24 * time.Hour)
		if r, k := use(sidecar.NewId(), 0); r == next || r == root || k == nextKey || k == key {
			t.Fatal("the next day's run kept the old program linkage")
		}
	}
}

// Dana starts Claude Code with ur claude and works for eight turns on a provider that takes its markers and on one that
// takes explicit breakpoints. Each receives her harness's own head after the salt's line, the same bytes every turn,
// with the markers where Claude Code put them; and the record on her other device holds each request without them.
func TestE2eUserCache11(t *testing.T) {
	runUserCache11(t)
}

// Dana works ten turns on a model that prices a cache write for five minutes and for an hour, and reads what she was
// charged: each charge, the month's statement and her spend count the writes by lifetime, on a line of their own.
func TestE2eUserCache12(t *testing.T) {
	runUserCache12(t)
}

// Dana's agent takes three attempts at a task over a long head, and another of hers asks two children over a short one.
// The first of each set warms a head worth it and the rest read it from the same instance, or go at the bound where the
// instance stays silent.
func TestE2eUserCache13(t *testing.T) {
	runUserCache13(t)
}

// Dana's daily digest runs on three days, its template updated before the last. Two days send one head, the date and the
// day's inputs after it, and the update changes it from the program's fixed text on.
func TestE2eUserCache14(t *testing.T) {
	runUserCache14(t)
}

// Dana's agents pause for her, for a build and for her approval on a model whose heads last five minutes, or an hour at a
// higher price. A pause buys the hour or renewals only where they cost less than the rewrite they save.
func TestE2eUserCache15(t *testing.T) {
	runUserCache15(t)
}

// Release two followers on the first actual delta, bounded by the lower
// of measured p95 and 30 seconds. The cache measures the wire requests.
func TestCacheFanOutBound(t *testing.T) {
	for _, scenario := range []struct {
		tokens  int
		p95     time.Duration
		timeout time.Duration
	}{
		{tokens: 60000}, {tokens: 2000}, {tokens: 60000, p95: 4 * time.Second, timeout: 4 * time.Second}, {tokens: 60000, p95: 40 * time.Second, timeout: 30 * time.Second},
	} {
		func() {
			ctx, cancel := context.WithTimeout(t.Context(), sidecartest.Scaled(30*time.Second))
			defer cancel()
			clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
			fixture, err := sidecar.NewInferCacheTestFixture(clock)
			if err != nil {
				t.Fatal(err)
			}
			cache, err := computetest.NewFakePrefixCache(computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheResponses), clock)
			if err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{}, 3)
			first := make(chan struct{})
			done := make(chan error, 3)
			launch := func(attempt int) {
				go func() {
					done <- fixture.Dispatch(ctx, scenario.tokens, fmt.Sprintf("attempt %d", attempt), scenario.p95, func(ctx context.Context, body []byte, emit sidecar.InferEmit) error {
						emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
						entered <- struct{}{}
						select {
						case <-first:
						case <-ctx.Done():
							return ctx.Err()
						}
						if _, err := cache.Observe(computetest.FakePrefixCacheKey{Instance: "one", Account: "fixture"}, body); err != nil {
							return err
						}
						emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "answer"})
						return nil
					})
				}()
			}
			awaitStart := func() {
				t.Helper()
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("call ended before the first token: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			launch(1)
			awaitStart()
			launch(2)
			launch(3)
			if scenario.tokens >= 4096 {
				if err := clock.AwaitTimers(ctx, 2); err != nil {
					t.Fatal(err)
				}
				if scenario.timeout > 0 {
					clock.Advance(scenario.timeout - time.Nanosecond)
				}
				if len(entered) != 0 || len(cache.Records()) != 0 {
					t.Fatal("followers left on a header or before the expiry")
				}
				if scenario.timeout > 0 {
					clock.Advance(time.Nanosecond)
				}
			}
			if scenario.tokens < 4096 || scenario.timeout > 0 {
				awaitStart()
				awaitStart()
			}
			close(first)
			for range 3 {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			records := cache.Records()
			if len(records) != 3 || len(clock.PendingTimers()) != 0 {
				t.Fatal("missing attempts or leaked wait")
			}
			if scenario.tokens == 60000 && scenario.timeout == 0 {
				var charged int64
				for index, record := range records {
					if (index == 0) != (record.Usage.ReadTokenCount == 0) {
						t.Fatal("a cold first write did not lead to exactly two hits")
					}
					charged += record.Usage.InputTokenCount*10 - record.Usage.ReadTokenCount*9
				}
				if charged < 710000 || charged > 730000 {
					t.Fatalf("bill at one tenth cached input: %d tenths", charged)
				}
			}
		}()
	}
}

// Check the stable program instruction and the changing input on actual
// request bytes, including an update at the start of the third day.
func TestCacheProgramHeadAcrossDays(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fixture, err := sidecar.NewInferCacheTestFixture(clock)
	if err != nil {
		t.Fatal(err)
	}
	head := func(template, input string) []byte {
		t.Helper()
		body, err := fixture.Body(t.Context(), sidecar.InferApiResponses, sidecar.InferCatalogKindDirect, template, input, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := bytes.Index(body, []byte(input))
		fixed := bytes.Index(body, []byte(template))
		if start < 0 || fixed < 0 || fixed >= start {
			t.Fatal("program and variable input were not ordered")
		}
		clock.Advance(24 * time.Hour)
		return body[:start]
	}
	first := head("April summary", "2026-04-02 north")
	second := head("April summary", "2026-04-03 south")
	third := head("Updated summary", "2026-04-04 east")
	if !bytes.Equal(first, second) || bytes.Equal(second, third) {
		t.Fatal("program prefix changed at the wrong boundary")
	}
}

// The provider evicts a head at the precise expiry. A timer that fires
// only then pays a rewrite instead of a read and fails these assertions.
func TestCacheRenewalsBeforeExpiry(t *testing.T) {
	for _, scenario := range []struct {
		wait  time.Duration
		pings int
		kind  sidecar.InferCatalogKind
		late  bool
	}{
		{wait: 25 * time.Minute, pings: 5, kind: sidecar.InferCatalogKindDirect},
		{wait: 3 * time.Hour, kind: sidecar.InferCatalogKindDirect},
		{wait: 25 * time.Minute, kind: sidecar.InferCatalogKindTee},
		{wait: 25 * time.Minute, kind: sidecar.InferCatalogKindDirect, late: true},
		{kind: sidecar.InferCatalogKindDirect, pings: 11},
	} {
		func() {
			ctx, cancel := context.WithTimeout(t.Context(), sidecartest.Scaled(30*time.Second))
			defer cancel()
			clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
			fixture, err := sidecar.NewInferCacheTestFixture(clock)
			if err != nil {
				t.Fatal(err)
			}
			cache, err := computetest.NewFakePrefixCache(computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheMessages), clock)
			if err != nil {
				t.Fatal(err)
			}
			key := computetest.FakePrefixCacheKey{Account: "fixture"}
			body, err := fixture.Body(ctx, sidecar.InferApiMessages, scenario.kind, "", ".", nil)
			if err != nil {
				t.Fatal(err)
			}
			usage, err := cache.Observe(key, body)
			if err != nil || usage.WriteTokenCount == 0 {
				t.Fatalf("cold write: %v", err)
			}
			until := time.Time{}
			if scenario.wait > 0 {
				until = clock.Now().Add(scenario.wait)
			}
			done := make(chan uint64, 1)
			go func() {
				done <- fixture.Renew(ctx, scenario.kind, until, func(context.Context) string { return sidecar.HarnessCacheLongerAuto }, func(context.Context) bool {
					usage, err := cache.Observe(key, body)
					if err != nil || usage.ReadTokenCount == 0 {
						t.Errorf("an attempted renewal missed: %v", err)
						return false
					}
					return true
				})
			}()
			count := scenario.pings
			if scenario.late || until.IsZero() {
				count++
			}
			for range count {
				if err := clock.AwaitTimers(ctx, 1); err != nil {
					t.Fatal(err)
				}
				delay := 250 * time.Second
				if until.IsZero() {
					delay = 270 * time.Second
				}
				next := clock.PendingTimers()
				if len(next) != 1 || next[0].Sub(clock.Now()) != delay {
					t.Fatal("renewal did not leave the required margin")
				}
				if scenario.late {
					delay = 5 * time.Minute
				}
				clock.Advance(delay)
			}
			select {
			case sent := <-done:
				if sent != uint64(scenario.pings) || len(cache.Records()) != 1+scenario.pings {
					t.Fatalf("wrong number of renewal attempts: %d", sent)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if !until.IsZero() {
				clock.AdvanceTo(until)
				final, err := cache.Observe(key, body)
				if err != nil || (final.ReadTokenCount > 0) != (scenario.pings > 0) || (scenario.pings == 0 && final.WriteTokenCount == 0) {
					t.Fatalf("wrong final read or rewrite: %v", err)
				}
			}
		}()
	}
}

// Evaluate the actual retention encoder for both the provider charging for
// an hour and pre-5.6 Responses. This also runs after the app turns it off.
func userCacheRetention(t testing.TB, ctx context.Context, mode func(context.Context) string, enabled bool) {
	t.Helper()
	for _, api := range []sidecar.InferApiForm{sidecar.InferApiMessages, sidecar.InferApiResponses} {
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		fixture, err := sidecar.NewInferCacheTestFixture(clock)
		if err != nil {
			t.Fatal(err)
		}
		for step := 0; step < 3; step++ {
			body, err := fixture.Body(ctx, api, sidecar.InferCatalogKindDirect, "", fmt.Sprintf("question %d", step), mode)
			if err != nil {
				t.Fatal(err)
			}
			want := enabled && step == 2
			if api == sidecar.InferApiMessages {
				if bytes.Contains(body, []byte(`"ttl":"1h"`)) != want {
					t.Fatal("wrong paid lifetime")
				}
			} else {
				var parsed struct {
					Retention string `json:"prompt_cache_retention"`
				}
				if err := json.Unmarshal(body, &parsed); err != nil {
					t.Fatal(err)
				}
				expected := "in_memory"
				if want {
					expected = "24h"
				}
				if parsed.Retention != expected {
					t.Fatalf("expected %s, received %s", expected, parsed.Retention)
				}
			}
			if step == 0 {
				clock.Advance(time.Minute)
			} else {
				clock.Advance(10 * time.Minute)
			}
		}
		if !enabled && fixture.Renew(ctx, sidecar.InferCatalogKindDirect, clock.Now().Add(25*time.Minute), mode, func(context.Context) bool {
			t.Error("a disabled cache sent a ping")
			return false
		}) != 0 {
			t.Fatal("renewals after withdrawal")
		}
	}
}

// The standalone provider observation needs neither a user nor a host.
func TestCacheRetentionOnAndOff(t *testing.T) {
	userCacheRetention(t, t.Context(), func(context.Context) string { return sidecar.HarnessCacheLongerAuto }, true)
	userCacheRetention(t, t.Context(), func(context.Context) string { return sidecar.HarnessCacheLongerOff }, false)
}
