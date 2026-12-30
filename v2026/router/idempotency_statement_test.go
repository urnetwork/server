package router

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The process's server pepper in place of the vault's for a test: present, or
// missing on every read.
func pushIdempotencyStatementTestPepper(t *testing.T, present *bool) {
	t.Helper()
	previous := idempotencyPepper
	t.Cleanup(func() {
		idempotencyPepper = previous
	})
	settings := DefaultIdempotencyPepperSettings()
	// a missing pepper is read again by the next request
	settings.RetryInterval = 0
	idempotencyPepper = newIdempotencyPepperState(settings, func() ([]byte, error) {
		if !*present {
			return nil, errors.New("synthetic missing pepper")
		}
		return []byte("synthetic-idempotency-statement-pepper"), nil
	})
}

// A keyed route, whose handler counts its runs, and routes without keys, one
// of which panics.
func idempotencyStatementTestRoutes(runCount *int) []*Route {
	policy := &IdempotencyPolicy{
		Store:    &idempotencyMetricsTestStore{values: map[[32]byte][]byte{}},
		Scope:    IdempotencyScopeRoute,
		Settings: DefaultIdempotencySettings(),
	}
	return []*Route{
		Idempotent(NewRoute(http.MethodPost, "/statement-test/keyed", func(w http.ResponseWriter, r *http.Request) {
			*runCount += 1
			_, _ = w.Write([]byte(`{"ran":true}`))
		}), policy),
		NewRoute(http.MethodGet, "/statement-test/plain", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}),
		NewRoute(http.MethodGet, "/statement-test/panic", func(w http.ResponseWriter, r *http.Request) {
			panic("synthetic")
		}),
	}
}

// Every answer of a router that serves keyed routes says that the process runs
// each key once, whichever route it is from: a client learns it from any
// answer, and takes one without it as a server that does not. A replayed
// answer says it once.
func TestRouterSaysItRunsAKeyOnce(t *testing.T) {
	present := true
	pushIdempotencyStatementTestPepper(t, &present)
	runCount := 0
	handler := NewRouter(t.Context(), idempotencyStatementTestRoutes(&runCount))
	for _, c := range []struct {
		name   string
		method string
		path   string
		key    string
		status int
	}{
		{name: "a route without keys", method: http.MethodGet, path: "/statement-test/plain", status: http.StatusOK},
		{name: "a keyed route without a key", method: http.MethodPost, path: "/statement-test/keyed", status: http.StatusOK},
		{name: "the first request of a key", method: http.MethodPost, path: "/statement-test/keyed", key: "statement-test-key-0000000001", status: http.StatusOK},
		{name: "a repeat of the key", method: http.MethodPost, path: "/statement-test/keyed", key: "statement-test-key-0000000001", status: http.StatusOK},
		{name: "a malformed key", method: http.MethodPost, path: "/statement-test/keyed", key: "short", status: http.StatusBadRequest},
		{name: "a method the route does not take", method: http.MethodPut, path: "/statement-test/keyed", status: http.StatusMethodNotAllowed},
		{name: "no route", method: http.MethodGet, path: "/statement-test/none", status: http.StatusNotFound},
		{name: "a panic", method: http.MethodGet, path: "/statement-test/panic", status: http.StatusInternalServerError},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(`{"synthetic":true}`))
		if c.key != "" {
			r.Header.Set(UrIdempotencyKeyHeader, c.key)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		values := w.Result().Header.Values("X-UR-Idempotency")
		if w.Code != c.status || len(values) != 1 || values[0] != "1" {
			t.Errorf("%s: answered %d with the statement %q, want %d and one 1", c.name, w.Code, values, c.status)
		}
	}
	if runCount != 2 {
		t.Errorf("the keyed route ran %d times, want once without a key and once for the key", runCount)
	}
}

// A process that cannot name records runs every copy on a Redis route, so it
// says nothing until its pepper is in place.
func TestRouterWithoutAPepperDoesNotSayItRunsAKeyOnce(t *testing.T) {
	present := false
	pushIdempotencyStatementTestPepper(t, &present)
	runCount := 0
	handler := NewRouter(t.Context(), idempotencyStatementTestRoutes(&runCount))
	stated := func() string {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/statement-test/plain", nil))
		return w.Header().Get(UrIdempotencyHeader)
	}
	if value := stated(); value != "" {
		t.Fatalf("without a pepper the answer said %q", value)
	}
	present = true
	if value := stated(); value != "1" {
		t.Fatalf("with the pepper in place the answer said %q, want 1", value)
	}
}

// A router without a keyed route says nothing, and asks for no pepper.
func TestRouterWithoutKeyedRoutesSaysNothingOfKeys(t *testing.T) {
	previous := idempotencyPepper
	defer func() {
		idempotencyPepper = previous
	}()
	idempotencyPepper = newIdempotencyPepperState(DefaultIdempotencyPepperSettings(), func() ([]byte, error) {
		t.Error("a router without keyed routes read the pepper")
		return nil, errors.New("synthetic")
	})
	handler := NewRouter(t.Context(), []*Route{
		NewRoute(http.MethodGet, "/statement-test/plain", func(w http.ResponseWriter, r *http.Request) {}),
	})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/statement-test/plain", nil))
	if value := w.Header().Get(UrIdempotencyHeader); value != "" {
		t.Errorf("the answer said %q", value)
	}
}

// The record keeps no statement: the process that replays an answer says its
// own.
func TestIdempotencyRecordKeepsNoStatement(t *testing.T) {
	header := http.Header{}
	stateIdempotency(header, newIdempotencyPepperState(DefaultIdempotencyPepperSettings(), func() ([]byte, error) {
		return []byte("synthetic"), nil
	}), time.Now())
	header.Set("Content-Type", "application/json")
	kept := idempotencyAnswerHeader(header)
	if header.Get(UrIdempotencyHeader) != "1" || kept.Get(UrIdempotencyHeader) != "" || kept.Get("Content-Type") != "application/json" {
		t.Fatalf("said %q, kept %v", header.Get(UrIdempotencyHeader), kept)
	}
}
