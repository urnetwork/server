package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// An in-memory store with the Redis store's semantics, without expiry: a
// claim writes an absent key, and record and release compare the claim.
type idempotencyMetricsTestStore struct {
	stateLock sync.Mutex
	values    map[[32]byte][]byte
}

func (self *idempotencyMetricsTestStore) claim(ctx context.Context, recordKey [32]byte, claimValue []byte, settings *IdempotencySettings) ([]byte, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if previous, ok := self.values[recordKey]; ok {
		return previous, false, nil
	}
	self.values[recordKey] = claimValue
	return nil, true, nil
}

func (self *idempotencyMetricsTestStore) record(ctx context.Context, recordKey [32]byte, claimValue []byte, value []byte, recordTimeout time.Duration) (bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if string(self.values[recordKey]) != string(claimValue) {
		return false, nil
	}
	self.values[recordKey] = value
	return true, nil
}

func (self *idempotencyMetricsTestStore) release(ctx context.Context, recordKey [32]byte, claimValue []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if string(self.values[recordKey]) == string(claimValue) {
		delete(self.values, recordKey)
	}
	return nil
}

func (self *idempotencyMetricsTestStore) read(ctx context.Context, recordKey [32]byte) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.values[recordKey], nil
}

func (self *idempotencyMetricsTestStore) runsUnrecorded() bool {
	return true
}

func (self *idempotencyMetricsTestStore) name() string {
	return "metrics_test"
}

// The results of every series of the counter under one route, from the
// default registry the process exports.
func idempotencyMetricsTestSeries(t *testing.T, routeId string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "urnetwork_http_idempotency_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["route"] == routeId && labels["store"] == "metrics_test" {
				series[labels["result"]] = metric.GetCounter().GetValue()
			}
		}
	}
	return series
}

// Every result of an opted-in route is exported at zero before its first keyed
// request, in a process that serves it over HTTP (Idempotent) or in process
// (IdempotentHandler); each keyed request is then counted under its own route
// and result, and another route's series do not move.
func TestIdempotencyCountsByRouteAndResult(t *testing.T) {
	store := &idempotencyMetricsTestStore{values: map[[32]byte][]byte{}}
	policy := &IdempotencyPolicy{Store: store, Scope: IdempotencyScopeRoute, Settings: DefaultIdempotencySettings()}
	minted := 0
	mint := Idempotent(NewRoute(http.MethodPost, "/metrics-test/mint", func(w http.ResponseWriter, r *http.Request) {
		minted += 1
		fmt.Fprintf(w, `{"minted":%d}`, minted)
	}), policy)
	localRoute := NewRoute(http.MethodPost, "/metrics-test/local", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{}`)
	})
	local := IdempotentHandler(localRoute, policy)

	for _, routeId := range []string{mint.id, localRoute.id} {
		series := idempotencyMetricsTestSeries(t, routeId)
		for _, result := range idempotencyResults {
			if value, ok := series[result]; !ok || value != 0 {
				t.Fatalf("route %q result %s: exported=%t value=%v before any request, want an exported zero", routeId, result, ok, value)
			}
		}
	}

	send := func(handler http.HandlerFunc, path string, key string) *httptest.ResponseRecorder {
		// a synthetic pepper: the test runs without a vault
		ctx := Testing_WithIdempotencyPepper(context.Background(), []byte("synthetic-idempotency-metrics-test-pepper"))
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"synthetic":true}`))
		r.Header.Set(UrIdempotencyKeyHeader, key)
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	key := "metrics-test-key-0000000001"
	if w := send(mint.handler, "/metrics-test/mint", key); w.Code != http.StatusOK {
		t.Fatalf("the first request answered %d", w.Code)
	}
	if w := send(mint.handler, "/metrics-test/mint", key); w.Code != http.StatusOK || w.Header().Get(IdempotentReplayedHeader) != "true" {
		t.Fatalf("the repeat answered %d, replayed=%q", w.Code, w.Header().Get(IdempotentReplayedHeader))
	}
	if w := send(mint.handler, "/metrics-test/mint", "short"); w.Code != http.StatusBadRequest {
		t.Fatalf("the short key answered %d", w.Code)
	}
	if w := send(local, "/metrics-test/local", key); w.Code != http.StatusOK {
		t.Fatalf("the local request answered %d", w.Code)
	}
	if minted != 1 {
		t.Fatalf("the route ran %d times, want once", minted)
	}

	for _, c := range []struct {
		routeId string
		want    map[string]float64
	}{
		{routeId: mint.id, want: map[string]float64{"claimed": 1, "recorded": 1, "replayed": 1, "invalid_key": 1}},
		{routeId: localRoute.id, want: map[string]float64{"claimed": 1, "recorded": 1}},
	} {
		series := idempotencyMetricsTestSeries(t, c.routeId)
		for _, result := range idempotencyResults {
			if series[result] != c.want[result] {
				t.Errorf("route %q result %s = %v, want %v", c.routeId, result, series[result], c.want[result])
			}
		}
	}
}
