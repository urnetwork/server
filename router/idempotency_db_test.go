package router

// The record of idempotency keys (idempotency.go) on both stores, in front of a
// handler that counts its runs and answers each run differently, so a
// replayed answer is told from a second run. Orderings are forced with holds,
// hooks, store wrappers and a test clock, never with sleeps or short
// timeouts.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A route behind the record whose handler counts its runs. A run answers the
// statuses it is given in order, then 200.
type idempotencyTestRoute struct {
	router *Router
	runs   atomic.Int32
	// the statuses of the first runs
	statuses []int
	// the first run waits for release, after closing entered, when set
	entered chan struct{}
	release chan struct{}
	// the provider key each run saw, "" without one
	stateLock    sync.Mutex
	providerKeys []string
}

func newIdempotencyTestRoute(ctx context.Context, policy *IdempotencyPolicy, statuses ...int) *idempotencyTestRoute {
	self := &idempotencyTestRoute{statuses: statuses}
	handler := func(w http.ResponseWriter, r *http.Request) {
		run := int(self.runs.Add(1))
		providerKey, _ := IdempotencyProviderKey(r.Context())
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.providerKeys = append(self.providerKeys, providerKey)
		}()
		if run == 1 && self.release != nil {
			close(self.entered)
			<-self.release
		}
		body, _ := io.ReadAll(r.Body)
		status := http.StatusOK
		if run <= len(self.statuses) {
			status = self.statuses[run-1]
		}
		if status == 0 {
			panic(fmt.Errorf("synthetic handler panic"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"run":%d,"body":%q}`, run, body)
	}
	route := Idempotent(NewRoute(http.MethodPost, "/idempotency-test", handler), policy)
	self.router = NewRouter(ctx, []*Route{route})
	return self
}

// Holds the first run until release is called.
func (self *idempotencyTestRoute) holdFirstRun() (release func()) {
	self.entered = make(chan struct{})
	self.release = make(chan struct{})
	return sync.OnceFunc(func() { close(self.release) })
}

func (self *idempotencyTestRoute) routeId() string {
	return self.router.routes[0].id
}

func (self *idempotencyTestRoute) serve(ctx context.Context, authorization string, key string, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/idempotency-test", strings.NewReader(body)).WithContext(ctx)
	r.RemoteAddr = "192.0.2.10:4000"
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if key != "" {
		r.Header.Set(UrIdempotencyKeyHeader, key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

func (self *idempotencyTestRoute) providerKeysSeen() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.providerKeys...)
}

func idempotencyTestPolicies() []*IdempotencyPolicy {
	return []*IdempotencyPolicy{
		{Store: RedisIdempotencyStore(), Scope: IdempotencyScopeRoute, Settings: DefaultIdempotencySettings()},
		{Store: PgIdempotencyStore(), Scope: IdempotencyScopeRoute, Settings: DefaultDurableIdempotencySettings()},
	}
}

func idempotencyTestErrorCode(t testing.TB, w *httptest.ResponseRecorder) string {
	t.Helper()
	var refusal struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("refusal %q: %s", w.Body.String(), err)
	}
	return refusal.Code
}

// The secrets the gate derives for key in scope on the route, with the server
// pepper of the test vault.
func idempotencyTestSecrets(t testing.TB, scope string, routeId string, key string) *idempotencyKeySecrets {
	t.Helper()
	pepper, err := idempotencyPepper.get(time.Now())
	if err != nil {
		t.Fatalf("no server pepper in the test vault: %v", err)
	}
	return newIdempotencyKeySecrets(pepper, scope, http.MethodPost, routeId, key)
}

// The record key of a route-scoped key on a route that does not fold the
// request into it.
func idempotencyTestRecordKey(t testing.TB, routeId string, key string) [32]byte {
	t.Helper()
	return idempotencyTestSecrets(t, "route", routeId, key).recordKey([32]byte{}, false)
}

// A store whose calls a test counts, fails or hooks; every other call goes to
// the store it wraps.
type idempotencyTestStore struct {
	IdempotencyStore
	stateLock sync.Mutex
	claims    int
	reads     int
	// every claim fails before it reaches the store, as when the store cannot
	// be reached
	unavailable bool
	// the next claim that lands reports a failure, as a claim does whose reply
	// arrives after its deadline (RedisWithDeadline keeps late replies) or
	// whose context ends after its INSERT committed
	loseNextClaimReply bool
	// runs after each claim and read, with the number of both so far
	afterLook func(looks int)
}

func (self *idempotencyTestStore) look(claim bool) (looks int, unavailable bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if claim {
		self.claims += 1
	} else {
		self.reads += 1
	}
	return self.claims + self.reads, self.unavailable
}

// Makes the next claim that lands report a failure.
func (self *idempotencyTestStore) loseNextReply() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.loseNextClaimReply = true
}

func (self *idempotencyTestStore) counts() (claims int, reads int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.claims, self.reads
}

func (self *idempotencyTestStore) claim(ctx context.Context, recordKey [32]byte, claimValue []byte, settings *IdempotencySettings) ([]byte, bool, error) {
	looks, unavailable := self.look(true)
	if unavailable {
		return nil, false, errors.New("synthetic store unavailable")
	}
	previous, claimed, err := self.IdempotencyStore.claim(ctx, recordKey, claimValue, settings)
	lose := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		lose := err == nil && claimed && self.loseNextClaimReply
		self.loseNextClaimReply = false
		return lose
	}()
	if self.afterLook != nil {
		self.afterLook(looks)
	}
	if lose {
		return nil, false, errors.New("synthetic reply lost after the claim landed")
	}
	return previous, claimed, err
}

func (self *idempotencyTestStore) read(ctx context.Context, recordKey [32]byte) ([]byte, error) {
	looks, _ := self.look(false)
	value, err := self.IdempotencyStore.read(ctx, recordKey)
	if self.afterLook != nil {
		self.afterLook(looks)
	}
	return value, err
}

// A repeat of a key runs nothing and gets the first answer, marked replayed;
// another key runs. A request without a key runs as before.
func TestIdempotentRepeatRunsOnceAndAnswersFirst(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			route := newIdempotencyTestRoute(ctx, policy)
			key := server.NewId().String()
			first := route.serve(ctx, "", key, `{"a":1}`)
			repeat := route.serve(ctx, "", key, `{"a":1}`)
			if first.Code != http.StatusOK || repeat.Code != http.StatusOK || repeat.Body.String() != first.Body.String() {
				t.Fatalf("%s: first %d %q, repeat %d %q", policy.Store.name(), first.Code, first.Body.String(), repeat.Code, repeat.Body.String())
			}
			if repeat.Header().Get(IdempotentReplayedHeader) != "true" || first.Header().Get(IdempotentReplayedHeader) != "" {
				t.Fatalf("%s: the replayed answer is not marked, or the first is", policy.Store.name())
			}
			if repeat.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%s: the replayed answer lost its headers", policy.Store.name())
			}
			if runs := route.runs.Load(); runs != 1 {
				t.Fatalf("%s: a repeated key ran %d times", policy.Store.name(), runs)
			}
			route.serve(ctx, "", server.NewId().String(), `{"a":1}`)
			route.serve(ctx, "", "", `{"a":1}`)
			route.serve(ctx, "", "", `{"a":1}`)
			if runs := route.runs.Load(); runs != 4 {
				t.Fatalf("%s: another key and two unkeyed requests ran %d times in all, want 4", policy.Store.name(), runs)
			}
		}
	})
}

// A copy that arrives while the first copy runs waits for it and gets its
// answer. The first copy is released only once the copy found the key held.
func TestIdempotentRepeatWaitsForCopyInFlight(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			route := newIdempotencyTestRoute(ctx, policy)
			release := route.holdFirstRun()
			key := server.NewId().String()
			first := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				first <- route.serve(ctx, "", key, `{"a":1}`)
			}()
			<-route.entered
			settings := *policy.Settings
			// a bound, not a timing: the holder is released when the copy waits
			settings.PendingWaitTimeout = time.Minute
			copied := route.serve(Testing_WithIdempotencySettings(ctx, &settings, release), "", key, `{"a":1}`)
			firstAnswer := <-first
			if firstAnswer.Code != http.StatusOK || copied.Body.String() != firstAnswer.Body.String() {
				t.Fatalf("%s: first %d %q, copy %d %q", policy.Store.name(), firstAnswer.Code, firstAnswer.Body.String(), copied.Code, copied.Body.String())
			}
			if runs := route.runs.Load(); runs != 1 {
				t.Fatalf("%s: two copies of one request ran %d times", policy.Store.name(), runs)
			}
		}
	})
}

// A copy that waits for the holder of its key reads the record, and writes no
// claim of its own until the key is free: one claim per copy, however many
// times it looks. The holder is released only after the copy looked twice
// more.
func TestIdempotentWaitingCopyOnlyReads(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			store := &idempotencyTestStore{IdempotencyStore: policy.Store}
			route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: policy.Scope, Settings: policy.Settings})
			release := route.holdFirstRun()
			// the holder's claim, the copy's claim, then two more looks
			store.afterLook = func(looks int) {
				if 4 <= looks {
					release()
				}
			}
			key := server.NewId().String()
			first := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				first <- route.serve(ctx, "", key, `{"a":1}`)
			}()
			<-route.entered
			settings := *policy.Settings
			// bounds, not timings: the holder is released by the copy's looks
			settings.PendingWaitTimeout = time.Minute
			settings.PendingPollInterval = time.Millisecond
			settings.PendingPollMaxInterval = time.Millisecond
			copied := route.serve(Testing_WithIdempotencySettings(ctx, &settings, nil), "", key, `{"a":1}`)
			firstAnswer := <-first
			claims, reads := store.counts()
			if firstAnswer.Code != http.StatusOK || copied.Body.String() != firstAnswer.Body.String() {
				t.Fatalf("%s: first %d %q, copy %d %q", policy.Store.name(), firstAnswer.Code, firstAnswer.Body.String(), copied.Code, copied.Body.String())
			}
			if claims != 2 || reads < 2 {
				t.Fatalf("%s: the holder and a waiting copy wrote %d claims and read %d times, want 2 claims and reads while it waited", policy.Store.name(), claims, reads)
			}
		}
	})
}

// A copy that finds the key still held when its wait ends is answered 409,
// in progress, with a retry hint, and runs nothing. Asked again after the
// holder answered, it gets the holder's answer.
func TestIdempotentRepeatAnsweredInProgressWhileHeld(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			route := newIdempotencyTestRoute(ctx, policy)
			release := route.holdFirstRun()
			key := server.NewId().String()
			first := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				first <- route.serve(ctx, "", key, `{"a":1}`)
			}()
			<-route.entered
			settings := *policy.Settings
			settings.PendingWaitTimeout = 0
			pending := false
			copied := route.serve(Testing_WithIdempotencySettings(ctx, &settings, func() { pending = true }), "", key, `{"a":1}`)
			if copied.Code != http.StatusConflict || idempotencyTestErrorCode(t, copied) != IdempotencyErrorCodeInProgress || copied.Header().Get("Retry-After") != "1" {
				release()
				t.Fatalf("%s: a copy of a held key was answered %d %q (Retry-After %q)", policy.Store.name(), copied.Code, copied.Body.String(), copied.Header().Get("Retry-After"))
			}
			if !pending {
				release()
				t.Fatalf("%s: the copy did not find the key held", policy.Store.name())
			}
			release()
			firstAnswer := <-first
			again := route.serve(ctx, "", key, `{"a":1}`)
			if again.Body.String() != firstAnswer.Body.String() {
				t.Fatalf("%s: the copy asked again got %q, not the holder's %q", policy.Store.name(), again.Body.String(), firstAnswer.Body.String())
			}
			if runs := route.runs.Load(); runs != 1 {
				t.Fatalf("%s: one key ran %d times", policy.Store.name(), runs)
			}
		}
	})
}

// A key sent again with another body, or with another value of a fingerprint
// header, is refused 422 and runs nothing.
func TestIdempotentKeyReusedForOtherRequestIsRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			policy.FingerprintHeaders = X402FingerprintHeaders()
			route := newIdempotencyTestRoute(ctx, policy)
			key := server.NewId().String()
			route.serve(ctx, "", key, `{"a":1}`)
			otherBody := route.serve(ctx, "", key, `{"a":2}`)
			otherHeader := route.serve(ctx, "", key, `{"a":1}`, "X-UR-X402", "1")
			for _, w := range []*httptest.ResponseRecorder{otherBody, otherHeader} {
				if w.Code != http.StatusUnprocessableEntity || idempotencyTestErrorCode(t, w) != IdempotencyErrorCodeKeyReused {
					t.Fatalf("%s: a key reused for another request was answered %d %q", policy.Store.name(), w.Code, w.Body.String())
				}
			}
			if runs := route.runs.Load(); runs != 1 {
				t.Fatalf("%s: a reused key ran %d times", policy.Store.name(), runs)
			}
		}
	})
}

// A route that folds the request into its record key runs another body under
// a key as an operation of its own, recorded apart, instead of refusing it:
// neither a 422 nor a replay tells the sender about a body that did not run.
// A repeat of either body gets that body's own answer.
func TestIdempotentFingerprintInRecordKeyRunsAnotherBodyApart(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			policy.FingerprintInRecordKey = true
			route := newIdempotencyTestRoute(ctx, policy)
			key := server.NewId().String()
			first := route.serve(ctx, "", key, `{"password":"synthetic-a"}`)
			other := route.serve(ctx, "", key, `{"password":"synthetic-b"}`)
			firstAgain := route.serve(ctx, "", key, `{"password":"synthetic-a"}`)
			otherAgain := route.serve(ctx, "", key, `{"password":"synthetic-b"}`)
			if first.Code != http.StatusOK || other.Code != http.StatusOK || other.Body.String() == first.Body.String() {
				t.Fatalf("%s: another body under the key was answered %d %q (first %d %q)", policy.Store.name(), other.Code, other.Body.String(), first.Code, first.Body.String())
			}
			if firstAgain.Body.String() != first.Body.String() || otherAgain.Body.String() != other.Body.String() ||
				firstAgain.Header().Get(IdempotentReplayedHeader) != "true" || otherAgain.Header().Get(IdempotentReplayedHeader) != "true" {
				t.Fatalf("%s: the repeats were answered %q and %q", policy.Store.name(), firstAgain.Body.String(), otherAgain.Body.String())
			}
			if runs := route.runs.Load(); runs != 2 {
				t.Fatalf("%s: two bodies under one key ran %d times, want 2", policy.Store.name(), runs)
			}
		}
	})
}

// An answer that is not final gives the key back: the repeat runs again, and
// the repeat's final answer is recorded. The provider key is the same for
// both runs.
func TestIdempotentAnswerNotFinalGivesKeyBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
				route := newIdempotencyTestRoute(ctx, policy, status)
				key := server.NewId().String()
				refused := route.serve(ctx, "", key, `{"a":1}`)
				ran := route.serve(ctx, "", key, `{"a":1}`)
				replayed := route.serve(ctx, "", key, `{"a":1}`)
				if refused.Code != status || ran.Code != http.StatusOK || replayed.Body.String() != ran.Body.String() {
					t.Fatalf("%s %d: answered %d, %d %q, %d %q", policy.Store.name(), status, refused.Code, ran.Code, ran.Body.String(), replayed.Code, replayed.Body.String())
				}
				if runs := route.runs.Load(); runs != 2 {
					t.Fatalf("%s %d: ran %d times, want 2", policy.Store.name(), status, runs)
				}
				providerKeys := route.providerKeysSeen()
				if len(providerKeys) != 2 || providerKeys[0] == "" || providerKeys[0] != providerKeys[1] {
					t.Fatalf("%s %d: provider keys %v", policy.Store.name(), status, providerKeys)
				}
			}
		}
	})
}

// A handler that panics gives the key back: the router answers 500, and a
// repeat runs again.
func TestIdempotentPanicGivesKeyBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			// status 0 panics
			route := newIdempotencyTestRoute(ctx, policy, 0)
			key := server.NewId().String()
			panicked := route.serve(ctx, "", key, `{"a":1}`)
			ran := route.serve(ctx, "", key, `{"a":1}`)
			if panicked.Code != http.StatusInternalServerError || ran.Code != http.StatusOK {
				t.Fatalf("%s: answered %d then %d %q", policy.Store.name(), panicked.Code, ran.Code, ran.Body.String())
			}
			if runs := route.runs.Load(); runs != 2 {
				t.Fatalf("%s: ran %d times, want 2", policy.Store.name(), runs)
			}
		}
	})
}

// When Redis cannot take the claim, a keyed request runs without a record:
// availability over deduplication.
func TestIdempotentRedisUnavailableRunsUnrecorded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := &idempotencyTestStore{IdempotencyStore: RedisIdempotencyStore(), unavailable: true}
		route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: IdempotencyScopeRoute, Settings: DefaultIdempotencySettings()})
		key := server.NewId().String()
		for range 2 {
			if w := route.serve(ctx, "", key, `{"a":1}`); w.Code != http.StatusOK {
				t.Fatalf("a keyed request without Redis was answered %d %q", w.Code, w.Body.String())
			}
		}
		if runs := route.runs.Load(); runs != 2 {
			t.Fatalf("without Redis two keyed requests ran %d times, want 2", runs)
		}
		// a provider still gets one key for both runs, and deduplicates them
		providerKeys := route.providerKeysSeen()
		if len(providerKeys) != 2 || providerKeys[0] == "" || providerKeys[0] != providerKeys[1] {
			t.Fatalf("without Redis the runs gave providers keys %v", providerKeys)
		}
	})
}

// When Postgres cannot take the claim, a keyed request to a money route is
// refused 503 with a retry hint and runs nothing.
func TestIdempotentDurableUnavailableRefuses(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := &idempotencyTestStore{IdempotencyStore: PgIdempotencyStore(), unavailable: true}
		route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: IdempotencyScopeRoute, Settings: DefaultDurableIdempotencySettings()})
		w := route.serve(ctx, "", server.NewId().String(), `{"a":1}`)
		if w.Code != http.StatusServiceUnavailable || idempotencyTestErrorCode(t, w) != IdempotencyErrorCodeUnavailable || w.Header().Get("Retry-After") != "1" {
			t.Fatalf("a keyed money request without Postgres was answered %d %q", w.Code, w.Body.String())
		}
		if runs := route.runs.Load(); runs != 0 {
			t.Fatalf("a refused keyed money request ran %d times", runs)
		}
	})
}

// A request whose claim landed but whose reply was lost does not leave its
// key held. On Redis it ran and recorded its answer under the claim, so its
// resend gets that answer; on Postgres it was refused 503 and ran nothing,
// and its claim was given back, so its resend runs. A claim nobody records or
// gives back answers every resend 409 in progress until ClaimTimeout ends,
// after which a Redis resend runs the request a second time.
func TestIdempotentClaimWithLostReplyDoesNotHoldItsKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			store := &idempotencyTestStore{IdempotencyStore: policy.Store, loseNextClaimReply: true}
			route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: policy.Scope, Settings: policy.Settings})
			settings := *policy.Settings
			// a held key is answered at once: no copy is in flight here
			settings.PendingWaitTimeout = 0
			testCtx := Testing_WithIdempotencySettings(ctx, &settings, nil)
			key := server.NewId().String()

			first := route.serve(testCtx, "", key, `{"a":1}`)
			resend := route.serve(testCtx, "", key, `{"a":1}`)
			runs := route.runs.Load()
			switch policy.Store.name() {
			case "redis":
				if first.Code != http.StatusOK || resend.Code != http.StatusOK || resend.Body.String() != first.Body.String() || runs != 1 {
					t.Errorf("redis: a claim whose reply was lost left its key held or ran twice: first %d, resend %d %q, runs %d", first.Code, resend.Code, resend.Body.String(), runs)
				}
			case "pg":
				if first.Code != http.StatusServiceUnavailable || resend.Code != http.StatusOK || runs != 1 {
					t.Errorf("pg: a refused request whose claim reply was lost left its key held: first %d, resend %d %q, runs %d", first.Code, resend.Code, resend.Body.String(), runs)
				}
			}
		}
	})
}

// A request whose claim landed but whose reply was lost after the request
// ended (its client went away) gives the claim back: the request runs
// nothing, and its resend finds the key free and runs. A claim left behind
// would answer the resend 409 in progress until ClaimTimeout ends.
func TestIdempotentClaimWithLostReplyOfAnEndedRequestIsGivenBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			store := &idempotencyTestStore{IdempotencyStore: policy.Store, loseNextClaimReply: true}
			route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: policy.Scope, Settings: policy.Settings})
			settings := *policy.Settings
			// a held key is answered at once: no copy is in flight here
			settings.PendingWaitTimeout = 0
			testCtx := Testing_WithIdempotencySettings(ctx, &settings, nil)
			endedCtx, end := context.WithCancel(testCtx)
			// the request's client goes away as its claim lands
			store.afterLook = func(looks int) {
				if looks == 1 {
					end()
				}
			}
			key := server.NewId().String()

			route.serve(endedCtx, "", key, `{"a":1}`)
			store.afterLook = nil
			resend := route.serve(testCtx, "", key, `{"a":1}`)
			if runs := route.runs.Load(); resend.Code != http.StatusOK || runs != 1 {
				t.Errorf("%s: the resend of an ended request whose claim reply was lost was answered %d %q, runs %d", policy.Store.name(), resend.Code, resend.Body.String(), runs)
			}
		}
	})
}

// A copy that waited for the holder of its key, then claimed the freed key
// and lost the claim's reply, gives the claim back and is answered in
// progress: the holder may have answered meanwhile, so running now could run
// twice, and a claim left behind would answer the next resend in progress
// until ClaimTimeout ends. The holder answers 500 here, giving its own claim
// back, so the next resend runs.
func TestIdempotentWaitingCopyWhoseClaimReplyIsLostGivesItBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			store := &idempotencyTestStore{IdempotencyStore: policy.Store}
			route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: store, Scope: policy.Scope, Settings: policy.Settings}, http.StatusInternalServerError)
			release := route.holdFirstRun()
			key := server.NewId().String()
			first := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				first <- route.serve(ctx, "", key, `{"a":1}`)
			}()
			<-route.entered
			settings := *policy.Settings
			// bounds, not timings: the copy waits until the holder gives the key back
			settings.PendingWaitTimeout = time.Minute
			settings.PendingPollInterval = time.Millisecond
			settings.PendingPollMaxInterval = time.Millisecond
			copied := route.serve(Testing_WithIdempotencySettings(ctx, &settings, func() {
				// the copy's next claim, once the holder gave the key back, loses its reply
				store.loseNextReply()
				release()
			}), "", key, `{"a":1}`)
			if held := <-first; held.Code != http.StatusInternalServerError {
				t.Fatalf("%s: the holder was answered %d", policy.Store.name(), held.Code)
			}
			if copied.Code != http.StatusConflict || idempotencyTestErrorCode(t, copied) != IdempotencyErrorCodeInProgress {
				t.Fatalf("%s: the copy whose claim reply was lost was answered %d %q", policy.Store.name(), copied.Code, copied.Body.String())
			}
			noWait := *policy.Settings
			noWait.PendingWaitTimeout = 0
			resend := route.serve(Testing_WithIdempotencySettings(ctx, &noWait, nil), "", key, `{"a":1}`)
			if runs := route.runs.Load(); resend.Code != http.StatusOK || runs != 2 {
				t.Errorf("%s: the next resend was answered %d %q, runs %d (the copy's claim was left behind)", policy.Store.name(), resend.Code, resend.Body.String(), runs)
			}
		}
	})
}

// A holder whose claim's record ended and was taken over by a resend cannot
// give back the resend's claim: its release, after an answer that is not
// final, compares its own claim (its token: both claims carry one fingerprint
// and, under one clock, one end), so the resend still holds the key and a
// third copy is answered in progress; the resend's answer is then recorded.
// Postgres, whose record end a test moves without waiting: the row's
// expire_time is set to the past.
func TestIdempotentStaleHolderCannotReleaseTakenOverClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		// one clock for every copy, so the claims differ only by their tokens
		fixedNow := time.Now()
		ctx := Testing_WithIdempotencyNow(t.Context(), func() time.Time { return fixedNow })
		var runs atomic.Int32
		entered := []chan struct{}{make(chan struct{}), make(chan struct{})}
		release := []chan struct{}{make(chan struct{}), make(chan struct{})}
		releases := []func(){
			sync.OnceFunc(func() { close(release[0]) }),
			sync.OnceFunc(func() { close(release[1]) }),
		}
		defer releases[0]()
		defer releases[1]()
		// the first run fails after its claim was taken over; the second runs
		statuses := []int{http.StatusInternalServerError, http.StatusOK}
		handler := func(w http.ResponseWriter, r *http.Request) {
			run := int(runs.Add(1))
			io.ReadAll(r.Body)
			status := http.StatusOK
			if run <= len(statuses) {
				close(entered[run-1])
				<-release[run-1]
				status = statuses[run-1]
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"run":%d}`, run)
		}
		policy := &IdempotencyPolicy{Store: PgIdempotencyStore(), Scope: IdempotencyScopeRoute, Settings: DefaultDurableIdempotencySettings()}
		route := Idempotent(NewRoute(http.MethodPost, "/idempotency-test", handler), policy)
		testRoute := &idempotencyTestRoute{router: NewRouter(ctx, []*Route{route})}
		key := server.NewId().String()
		recordKey := idempotencyTestRecordKey(t, route.id, key)
		await := func(c chan struct{}, what string) {
			select {
			case <-c:
			case <-time.After(time.Minute):
				t.Fatalf("%s never happened", what)
			}
		}

		answers := []chan *httptest.ResponseRecorder{make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)}
		go func() {
			answers[0] <- testRoute.serve(ctx, "", key, `{"a":1}`)
		}()
		await(entered[0], "the first run")
		// the first run's record ends while it runs
		server.Db(ctx, func(conn server.PgConn) {
			tag := server.RaisePgResult(conn.Exec(ctx, `UPDATE http_idempotency_record SET expire_time = create_time - INTERVAL '1 second' WHERE record_key = $1`, recordKey[:]))
			if tag.RowsAffected() != 1 {
				t.Fatalf("the first run's claim is not in the table")
			}
		})
		go func() {
			answers[1] <- testRoute.serve(ctx, "", key, `{"a":1}`)
		}()
		await(entered[1], "the resend's run (a takeover of the ended record)")
		releases[0]()
		if first := <-answers[0]; first.Code != http.StatusInternalServerError {
			t.Fatalf("the first run was answered %d", first.Code)
		}

		settings := DefaultDurableIdempotencySettings()
		settings.PendingWaitTimeout = 0
		third := testRoute.serve(Testing_WithIdempotencySettings(ctx, settings, nil), "", key, `{"a":1}`)
		releases[1]()
		resend := <-answers[1]
		replay := testRoute.serve(ctx, "", key, `{"a":1}`)
		if third.Code != http.StatusConflict || idempotencyTestErrorCode(t, third) != IdempotencyErrorCodeInProgress {
			t.Fatalf("while the resend held the key, a third copy was answered %d %q (the first run's release gave back the resend's claim)", third.Code, third.Body.String())
		}
		if resend.Code != http.StatusOK || replay.Body.String() != resend.Body.String() {
			t.Fatalf("the resend %d %q was not recorded: then %d %q", resend.Code, resend.Body.String(), replay.Code, replay.Body.String())
		}
		if count := runs.Load(); count != 2 {
			t.Fatalf("ran %d times, want 2", count)
		}
	})
}

// A key whose record this release cannot read (a later release's format
// during a rolling deploy, or an answer that does not open) shows that a
// request with the key ran or is running: a resend does not run again, and is
// answered 409 in progress.
func TestIdempotentUnreadableRecordDoesNotRunAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			route := newIdempotencyTestRoute(ctx, policy)
			later := server.NewId().String()
			unopenable := server.NewId().String()
			request := httptest.NewRequest(http.MethodPost, "/idempotency-test", nil)
			unopenableSecrets := idempotencyTestSecrets(t, "route", route.routeId(), unopenable)
			fingerprint := unopenableSecrets.fingerprint(request, route.routeId(), nil, []byte(`{"a":1}`))
			for key, value := range map[string][]byte{
				// an answered record of the next format version
				later: append([]byte{idempotencyRecordVersion + 1, idempotencyRecordAnswered}, make([]byte, 32+64)...),
				// an answer of this request sealed under another key's secrets
				unopenable: idempotencyTestSecrets(t, "route", route.routeId(), server.NewId().String()).answerValue(
					idempotencyTestRecordKey(t, route.routeId(), unopenable), fingerprint,
					&idempotencyAnswer{status: http.StatusOK, header: http.Header{}, body: []byte(`{}`), retained: true},
				),
			} {
				storeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, claimed, err := policy.Store.claim(storeCtx, idempotencyTestRecordKey(t, route.routeId(), key), value, policy.Settings)
				cancel()
				if err != nil || !claimed {
					t.Fatalf("%s: the unreadable record was not written: %v", policy.Store.name(), err)
				}
				w := route.serve(ctx, "", key, `{"a":1}`)
				if runs := route.runs.Load(); runs != 0 || w.Code != http.StatusConflict || idempotencyTestErrorCode(t, w) != IdempotencyErrorCodeInProgress {
					t.Errorf("%s: a key whose record this release cannot read was answered %d %q, ran %d times", policy.Store.name(), w.Code, w.Body.String(), runs)
				}
			}
		}
	})
}

// A Postgres claim whose holder ended without an answer (here, a holder still
// held while a later copy's clock passed its claim's end) is never taken
// over: the copy is answered 409 outcome unknown and runs nothing, since the
// holder may have committed. The holder's answer is then recorded and
// replayed. A Redis claim past its end is gone from Redis, so a Redis copy
// meets only a live claim.
func TestIdempotentEndedClaimIsOutcomeUnknownOnPostgres(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		policy := &IdempotencyPolicy{Store: PgIdempotencyStore(), Scope: IdempotencyScopeRoute, Settings: DefaultDurableIdempotencySettings()}
		route := newIdempotencyTestRoute(ctx, policy)
		release := route.holdFirstRun()
		defer release()
		key := server.NewId().String()
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- route.serve(ctx, "", key, `{"a":1}`)
		}()
		<-route.entered
		later := Testing_WithIdempotencyNow(ctx, func() time.Time {
			return time.Now().Add(policy.Settings.ClaimTimeout + time.Minute)
		})
		copied := route.serve(later, "", key, `{"a":1}`)
		if copied.Code != http.StatusConflict || idempotencyTestErrorCode(t, copied) != IdempotencyErrorCodeOutcomeUnknown {
			t.Fatalf("a copy of a key whose claim ended without an answer was answered %d %q", copied.Code, copied.Body.String())
		}
		if runs := route.runs.Load(); runs != 1 {
			t.Fatalf("a claim that ended without an answer was taken over: %d runs", runs)
		}
		release()
		firstAnswer := <-first
		replay := route.serve(ctx, "", key, `{"a":1}`)
		if firstAnswer.Code != http.StatusOK || replay.Body.String() != firstAnswer.Body.String() {
			t.Fatalf("the holder %d %q was not recorded: then %d %q", firstAnswer.Code, firstAnswer.Body.String(), replay.Code, replay.Body.String())
		}
	})
}

// The effect of a run of the in-transaction test route: one row per run, in
// the record table under a digest of the test's key and the run, so it
// commits or rolls back with the run's transaction.
func idempotencyTestEffectKey(key string, run int32) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("synthetic idempotency effect %s %d", key, run)))
}

// A Postgres route whose handler records its answer in its transaction, with
// the effect it commits. A run waits for release[run] when it is set, before
// its transaction, and the answer the handler writes after the transaction is
// status[run] when set.
type idempotencyTestTxRoute struct {
	router  *Router
	routeId string
	runs    atomic.Int32
	entered map[int32]chan struct{}
	release map[int32]chan struct{}
	// the answer written after a committed transaction, by run; 200 when unset
	statuses map[int32]int
	// raise after recording, so the transaction rolls back, by run
	raises map[int32]bool
	// after the transaction, read whether the recorded answer committed
	// (IdempotencyAnswerCommitted), by run
	readsOutcome map[int32]bool
	// after the transaction, answer that the outcome is unknown
	// (IdempotencyOutcomeUnknown), by run
	outcomeUnknown map[int32]bool
	// what IdempotencyRecordInTx returned, by run
	stateLock sync.Mutex
	recorded  map[int32]bool
	// what IdempotencyAnswerCommitted returned, by run
	outcomes map[int32]idempotencyTestTxOutcome
}

// What IdempotencyAnswerCommitted returned to a run.
type idempotencyTestTxOutcome struct {
	committed bool
	recorded  bool
	err       error
}

func newIdempotencyTestTxRoute(ctx context.Context, key string, settings *IdempotencySettings) *idempotencyTestTxRoute {
	self := &idempotencyTestTxRoute{
		entered:        map[int32]chan struct{}{},
		release:        map[int32]chan struct{}{},
		statuses:       map[int32]int{},
		raises:         map[int32]bool{},
		readsOutcome:   map[int32]bool{},
		outcomeUnknown: map[int32]bool{},
		recorded:       map[int32]bool{},
		outcomes:       map[int32]idempotencyTestTxOutcome{},
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		run := self.runs.Add(1)
		io.ReadAll(r.Body)
		if release, ok := self.release[run]; ok {
			close(self.entered[run])
			<-release
		}
		body := []byte(fmt.Sprintf(`{"run":%d}`, run))
		committed := false
		server.HandleError(func() {
			server.Tx(r.Context(), func(tx server.PgTx) {
				effectKey := idempotencyTestEffectKey(key, run)
				server.RaisePgResult(tx.Exec(
					r.Context(),
					`INSERT INTO http_idempotency_record (record_key, value, create_time, expire_time) VALUES ($1, $2, now(), now() + INTERVAL '1 hour')`,
					effectKey[:],
					[]byte("synthetic effect"),
				))
				recorded := IdempotencyRecordInTx(r.Context(), tx, http.StatusOK, body)
				func() {
					self.stateLock.Lock()
					defer self.stateLock.Unlock()
					self.recorded[run] = recorded
				}()
				if !recorded {
					// another copy holds the key: commit nothing
					server.Raise(errors.New("synthetic claim lost"))
				}
				if self.raises[run] {
					server.Raise(errors.New("synthetic failure after the record"))
				}
			}, server.OptNoRetry())
			committed = true
		})
		if self.readsOutcome[run] {
			var outcome idempotencyTestTxOutcome
			outcome.committed, outcome.recorded, outcome.err = IdempotencyAnswerCommitted(r.Context())
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.outcomes[run] = outcome
			}()
		}
		if self.outcomeUnknown[run] {
			RaiseHttpError(IdempotencyOutcomeUnknown(r.Context()), w)
			return
		}
		status := http.StatusInternalServerError
		if committed {
			status = http.StatusOK
			if answer, ok := self.statuses[run]; ok {
				status = answer
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}
	policy := &IdempotencyPolicy{Store: PgIdempotencyStore(), Scope: IdempotencyScopeRoute, RecordsInTransaction: true, Settings: settings}
	route := Idempotent(NewRoute(http.MethodPost, "/idempotency-test", handler), policy)
	self.routeId = route.id
	self.router = NewRouter(ctx, []*Route{route})
	return self
}

func (self *idempotencyTestTxRoute) serve(ctx context.Context, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/idempotency-test", strings.NewReader(`{"a":1}`)).WithContext(ctx)
	r.RemoteAddr = "192.0.2.10:4000"
	r.Header.Set(UrIdempotencyKeyHeader, key)
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

// The runs whose effect committed, of the first count runs.
func idempotencyTestCommittedRuns(ctx context.Context, key string, count int32) []int32 {
	committed := []int32{}
	for run := int32(1); run <= count; run += 1 {
		effectKey := idempotencyTestEffectKey(key, run)
		server.Db(ctx, func(conn server.PgConn) {
			var n int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM http_idempotency_record WHERE record_key = $1`, effectKey[:]).Scan(&n))
			if n == 1 {
				committed = append(committed, run)
			}
		})
	}
	return committed
}

// A handler that records its answer in its transaction commits the answer
// with its effect: a server error it answers after the commit gives nothing
// back, and a repeat gets the committed answer instead of running again. A
// transaction that rolls back after the record rolls the record back too, and
// the repeat runs.
func TestIdempotentRecordInTransactionCommitsWithTheEffect(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()

		key := server.NewId().String()
		route := newIdempotencyTestTxRoute(ctx, key, DefaultDurableIdempotencySettings())
		// the first run commits, then answers a server error
		route.statuses[1] = http.StatusInternalServerError
		failed := route.serve(ctx, key)
		repeat := route.serve(ctx, key)
		if failed.Code != http.StatusInternalServerError || repeat.Code != http.StatusOK || repeat.Body.String() != `{"run":1}` || repeat.Header().Get(IdempotentReplayedHeader) != "true" {
			t.Fatalf("a committed run answered %d, then its repeat %d %q", failed.Code, repeat.Code, repeat.Body.String())
		}
		if runs := route.runs.Load(); runs != 1 {
			t.Fatalf("a run whose answer committed with its effect ran %d times", runs)
		}

		rolledBack := server.NewId().String()
		route = newIdempotencyTestTxRoute(ctx, rolledBack, DefaultDurableIdempotencySettings())
		route.raises[1] = true
		failed = route.serve(ctx, rolledBack)
		repeat = route.serve(ctx, rolledBack)
		if failed.Code != http.StatusInternalServerError || repeat.Code != http.StatusOK || repeat.Body.String() != `{"run":2}` {
			t.Fatalf("a rolled back run answered %d, then its repeat %d %q", failed.Code, repeat.Code, repeat.Body.String())
		}
		if committed := idempotencyTestCommittedRuns(ctx, rolledBack, 2); len(committed) != 1 || committed[0] != 2 {
			t.Fatalf("the committed runs are %v, want the repeat's alone", committed)
		}
	})
}

// On a route that records in its transaction, a claim whose holder outlived
// it is taken over by a later copy, which runs and commits; the old holder's
// record then finds the claim replaced, and its transaction rolls back with
// its effect. One effect commits, and repeats get its answer.
func TestIdempotentEndedClaimOfARouteThatRecordsInItsTransactionIsTakenOver(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		key := server.NewId().String()
		settings := DefaultDurableIdempotencySettings()
		route := newIdempotencyTestTxRoute(ctx, key, settings)
		route.entered[1] = make(chan struct{})
		route.release[1] = make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(route.release[1]) })
		defer releaseFirst()

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- route.serve(ctx, key)
		}()
		select {
		case <-route.entered[1]:
		case <-time.After(time.Minute):
			t.Fatal("the first run never started")
		}
		later := Testing_WithIdempotencyNow(ctx, func() time.Time {
			return time.Now().Add(settings.ClaimTimeout + time.Minute)
		})
		takenOver := route.serve(later, key)
		releaseFirst()
		stale := <-first
		repeat := route.serve(ctx, key)

		if takenOver.Code != http.StatusOK || takenOver.Body.String() != `{"run":2}` {
			t.Fatalf("the copy that took the ended claim over was answered %d %q", takenOver.Code, takenOver.Body.String())
		}
		if stale.Code != http.StatusInternalServerError {
			t.Fatalf("the holder whose claim was taken over was answered %d %q", stale.Code, stale.Body.String())
		}
		if repeat.Body.String() != `{"run":2}` {
			t.Fatalf("a repeat was answered %d %q, not the committed run's", repeat.Code, repeat.Body.String())
		}
		if committed := idempotencyTestCommittedRuns(ctx, key, 2); len(committed) != 1 || committed[0] != 2 {
			t.Fatalf("the committed runs are %v, want the copy's alone", committed)
		}
	})
}

// A handler that recorded its answer in its transaction learns, once that
// transaction's COMMIT result is lost, whether the answer committed by
// reading the record: the answer it wrote when the transaction committed, its
// claim when it rolled back.
func TestIdempotentAnswerCommittedReadsWhatTheTransactionLeft(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, rollsBack := range []bool{false, true} {
			key := server.NewId().String()
			route := newIdempotencyTestTxRoute(ctx, key, DefaultDurableIdempotencySettings())
			route.raises[1] = rollsBack
			route.readsOutcome[1] = true
			route.serve(ctx, key)
			outcome := route.outcomes[1]
			if outcome.err != nil || !outcome.recorded || outcome.committed == rollsBack {
				t.Fatalf("rolled back %t: the record read committed %t, recorded %t, err %v", rollsBack, outcome.committed, outcome.recorded, outcome.err)
			}
		}
	})
}

// A handler that cannot tell whether its effect committed answers what the
// record answers a repeat whose holder ended without an answer: 409
// idempotency_outcome_unknown, the same body, counted outcome_unknown. Its
// claim stays, as that holder's: a repeat is answered in progress until the
// claim's time ends, and then, on a route that records in its transaction,
// takes the claim over, since its transaction committed nothing. One effect.
func TestIdempotentHandlerThatCannotTellItsOutcomeKeepsItsClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		key := server.NewId().String()
		settings := DefaultDurableIdempotencySettings()
		route := newIdempotencyTestTxRoute(ctx, key, settings)
		route.raises[1] = true
		route.outcomeUnknown[1] = true
		unknownCount := func() float64 {
			metric := &dto.Metric{}
			if err := idempotencyCounter.WithLabelValues(PgIdempotencyStore().name(), route.routeId, "outcome_unknown").Write(metric); err != nil {
				t.Fatal(err)
			}
			return metric.GetCounter().GetValue()
		}
		before := unknownCount()

		unknown := route.serve(ctx, key)
		gate := httptest.NewRecorder()
		writeIdempotencyRefusal(gate, http.StatusConflict, IdempotencyErrorCodeOutcomeUnknown, idempotencyOutcomeUnknownMessage, 0)
		if unknown.Code != http.StatusConflict || unknown.Body.String() != gate.Body.String() || unknown.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("a handler that cannot tell its outcome answered %d %q %q, not the record's %q", unknown.Code, unknown.Header().Get("Content-Type"), unknown.Body.String(), gate.Body.String())
		}
		if counted := unknownCount() - before; counted != 1 {
			t.Fatalf("outcome_unknown counted %v times, want once", counted)
		}

		// asked at once, not after the pending wait
		atOnce := *settings
		atOnce.PendingWaitTimeout = 0
		pending := false
		held := route.serve(Testing_WithIdempotencySettings(ctx, &atOnce, func() { pending = true }), key)
		if held.Code != http.StatusConflict || idempotencyTestErrorCode(t, held) != IdempotencyErrorCodeInProgress || !pending || route.runs.Load() != 1 {
			t.Fatalf("a repeat while the claim stays was answered %d %q (held %t) after %d runs", held.Code, held.Body.String(), pending, route.runs.Load())
		}
		later := Testing_WithIdempotencyNow(ctx, func() time.Time {
			return time.Now().Add(settings.ClaimTimeout + time.Minute)
		})
		takenOver := route.serve(later, key)
		if takenOver.Code != http.StatusOK || takenOver.Body.String() != `{"run":2}` {
			t.Fatalf("a repeat once the claim ended was answered %d %q", takenOver.Code, takenOver.Body.String())
		}
		if committed := idempotencyTestCommittedRuns(ctx, key, 2); len(committed) != 1 || committed[0] != 2 {
			t.Fatalf("the committed runs are %v, want the repeat's alone", committed)
		}
	})
}

// A final answer larger than the record keeps is recorded without its body:
// a repeat is answered 409 not retained, and runs nothing.
func TestIdempotentAnswerTooLargeIsNotRetained(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultIdempotencySettings()
		settings.MaxAnswerBodyByteCount = 8
		route := newIdempotencyTestRoute(ctx, &IdempotencyPolicy{Store: RedisIdempotencyStore(), Scope: IdempotencyScopeRoute, Settings: settings})
		key := server.NewId().String()
		first := route.serve(ctx, "", key, `{"a":1}`)
		repeat := route.serve(ctx, "", key, `{"a":1}`)
		if first.Code != http.StatusOK || repeat.Code != http.StatusConflict || idempotencyTestErrorCode(t, repeat) != IdempotencyErrorCodeNotRetained {
			t.Fatalf("answered %d, then %d %q", first.Code, repeat.Code, repeat.Body.String())
		}
		if runs := route.runs.Load(); runs != 1 {
			t.Fatalf("a key whose answer was not retained ran %d times", runs)
		}
	})
}

// A Redis handler that outlives its claim still records its answer while no
// other copy holds the key: a repeat after it answered gets its answer. The
// claim's end is the key's expiry in Redis, which the test makes happen by
// deleting the key while the handler runs.
func TestIdempotentSlowHandlerIsRecordedAfterItsClaimEnds(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		route := newIdempotencyTestRoute(ctx, idempotencyTestPolicies()[0])
		release := route.holdFirstRun()
		defer release()
		key := server.NewId().String()
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- route.serve(ctx, "", key, `{"a":1}`)
		}()
		<-route.entered
		recordKey := idempotencyTestRecordKey(t, route.routeId(), key)
		server.Redis(ctx, func(r server.RedisClient) {
			if count := r.Del(ctx, redisIdempotencyKey(recordKey)).Val(); count != 1 {
				t.Fatalf("the running handler's claim was not in Redis (%d)", count)
			}
		})
		release()
		firstAnswer := <-first
		repeat := route.serve(ctx, "", key, `{"a":1}`)
		if firstAnswer.Code != http.StatusOK || repeat.Body.String() != firstAnswer.Body.String() {
			t.Fatalf("the slow handler's answer %d %q was not recorded: a repeat got %d %q", firstAnswer.Code, firstAnswer.Body.String(), repeat.Code, repeat.Body.String())
		}
		if runs := route.runs.Load(); runs != 1 {
			t.Fatalf("a repeat of a slow handler's key ran again: %d runs", runs)
		}
	})
}

// The stored record names neither the key nor the answer: it is found by a
// keyed digest with the server pepper, and the answer, a token here, is sealed
// with the key's secret.
func TestIdempotentRecordHoldsNoAnswerInTheClear(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			route := newIdempotencyTestRoute(ctx, policy)
			key := server.NewId().String()
			answer := route.serve(ctx, "", key, `{"secret":"synthetic-secret-value"}`)
			if answer.Code != http.StatusOK {
				t.Fatalf("%s: answered %d", policy.Store.name(), answer.Code)
			}
			storeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			value, err := policy.Store.read(storeCtx, idempotencyTestRecordKey(t, route.routeId(), key))
			if err != nil || len(value) == 0 {
				t.Fatalf("%s: no record (%v)", policy.Store.name(), err)
			}
			if value[1] != idempotencyRecordAnswered {
				t.Fatalf("%s: the record holds no answer", policy.Store.name())
			}
			for _, clear := range [][]byte{[]byte("synthetic-secret-value"), []byte(key), answer.Body.Bytes()} {
				if bytes.Contains(value, clear) {
					t.Fatalf("%s: the record holds %q in the clear", policy.Store.name(), clear)
				}
			}
			// without the pepper the key names no record
			unpeppered := newIdempotencyKeySecrets(nil, "route", http.MethodPost, route.routeId(), key).recordKey([32]byte{}, false)
			if value, err := policy.Store.read(storeCtx, unpeppered); err != nil || value != nil {
				t.Fatalf("%s: the key's record is found without the server pepper (%v)", policy.Store.name(), err)
			}
		}
	})
}

// A malformed key is refused 400 and runs nothing.
func TestIdempotentMalformedKeyIsRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		route := newIdempotencyTestRoute(ctx, idempotencyTestPolicies()[0])
		short := route.serve(ctx, "", "short", `{"a":1}`)
		two := route.serve(ctx, "", "synthetic-key-0000000001", `{"a":1}`, IdempotencyKeyHeader, "synthetic-key-0000000002")
		for _, w := range []*httptest.ResponseRecorder{short, two} {
			if w.Code != http.StatusBadRequest || idempotencyTestErrorCode(t, w) != IdempotencyErrorCodeInvalidKey {
				t.Fatalf("a malformed key was answered %d %q", w.Code, w.Body.String())
			}
		}
		if runs := route.runs.Load(); runs != 0 {
			t.Fatalf("malformed keys ran %d times", runs)
		}
	})
}

// Mints a network and a client of it, with a root token and a client token.
func idempotencyTestTokens(ctx context.Context) (networkId server.Id, userId server.Id, networkToken string, clientToken string) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("idem%s", strings.ReplaceAll(networkId.String(), "-", "")[:12]), userId)
	deviceId := server.NewId()
	clientId := server.NewId()
	model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "idempotency", "idempotency")
	byJwt := session.NewByJwt(networkId, userId, "idempotency", false, false)
	return networkId, userId, "Bearer " + byJwt.Testing_Sign(), "Bearer " + byJwt.Client(deviceId, clientId).Testing_Sign()
}

// A route that authenticates its caller, answering with its run and the
// caller's network and principal.
func newIdempotencyTestCallerRoute(ctx context.Context, policy *IdempotencyPolicy, optional bool) (*idempotencyTestRoute, *atomic.Int32) {
	var runs atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		impl := func(input map[string]any, clientSession *session.ClientSession) (map[string]any, error) {
			answer := map[string]any{"run": runs.Add(1)}
			if clientSession.ByJwt != nil {
				answer["network_id"] = clientSession.ByJwt.NetworkId
				answer["principal"] = clientSession.ByJwt.Principal
			}
			return answer, nil
		}
		if optional {
			WrapWithInputOptionalAuth(impl, w, r)
		} else {
			WrapWithInputRequireAuth(impl, w, r)
		}
	}
	route := Idempotent(NewRoute(http.MethodPost, "/idempotency-test", handler), policy)
	return &idempotencyTestRoute{router: NewRouter(ctx, []*Route{route})}, &runs
}

// A key belongs to its caller: another network's request with the same key
// runs, and so does a client token's of the same network; a renewed token of
// the same caller finds the record. A request whose credential does not
// verify reaches the handler, which refuses it.
func TestIdempotentCallerScopeSeparatesCallers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := Testing_WithIdempotencyPepper(t.Context(), idempotencyTestPepper)
		testRoute, runs := newIdempotencyTestCallerRoute(ctx, &IdempotencyPolicy{
			Store:    RedisIdempotencyStore(),
			Scope:    IdempotencyScopeCaller,
			Settings: DefaultIdempotencySettings(),
		}, false)
		_, _, networkA, clientA := idempotencyTestTokens(ctx)
		_, _, networkB, _ := idempotencyTestTokens(ctx)
		key := server.NewId().String()

		first := testRoute.serve(ctx, networkA, key, `{}`)
		other := testRoute.serve(ctx, networkB, key, `{}`)
		client := testRoute.serve(ctx, clientA, key, `{}`)
		repeat := testRoute.serve(ctx, networkA, key, `{}`)
		refused := testRoute.serve(ctx, "Bearer not.a.jwt", key, `{}`)
		if first.Code != http.StatusOK || other.Code != http.StatusOK || client.Code != http.StatusOK || repeat.Code != http.StatusOK {
			t.Fatalf("answered %d, %d, %d, %d", first.Code, other.Code, client.Code, repeat.Code)
		}
		if repeat.Body.String() != first.Body.String() || other.Body.String() == first.Body.String() || client.Body.String() == first.Body.String() {
			t.Fatal("a key was shared across callers, or the same caller's repeat ran again")
		}
		if refused.Code != http.StatusUnauthorized {
			t.Fatalf("a credential that does not verify was answered %d", refused.Code)
		}
		if count := runs.Load(); count != 3 {
			t.Fatalf("three callers with one key ran %d times, want 3", count)
		}
	})
}

// A replay goes only to a credential that is still valid. A client token
// whose client was removed after its keyed request ran still passes the
// scope's signature check, and finds the record; its resend is refused 401,
// as the handler refuses it, and is not answered with the recorded answer.
// (An API key is refused before its claim instead: its scope looks it up.)
func TestIdempotentReplayIsRefusedToACredentialNoLongerValid(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := Testing_WithIdempotencyPepper(t.Context(), idempotencyTestPepper)
		testRoute, runs := newIdempotencyTestCallerRoute(ctx, &IdempotencyPolicy{
			Store:    RedisIdempotencyStore(),
			Scope:    IdempotencyScopeCaller,
			Settings: DefaultIdempotencySettings(),
		}, false)
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("idem%s", strings.ReplaceAll(networkId.String(), "-", "")[:12]), userId)
		deviceId := server.NewId()
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "idempotency", "idempotency")
		clientToken := "Bearer " + session.NewByJwt(networkId, userId, "idempotency", false, false).Client(deviceId, clientId).Testing_Sign()
		key := server.NewId().String()

		first := testRoute.serve(ctx, clientToken, key, `{}`)
		// Exercise an actual stored reply before retiring the credential.
		// An unrecorded request can also be refused after retirement.
		repeated := testRoute.serve(ctx, clientToken, key, `{}`)
		if repeated.Code != http.StatusOK || repeated.Header().Get(IdempotentReplayedHeader) != "true" || repeated.Body.String() != first.Body.String() {
			t.Fatal("the active client's keyed answer was not replayed")
		}
		// the client is removed
		server.Db(ctx, func(conn server.PgConn) {
			tag := server.RaisePgResult(conn.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
			if tag.RowsAffected() != 1 {
				t.Fatalf("the client was not removed")
			}
		})
		replay := testRoute.serve(ctx, clientToken, key, `{}`)
		if first.Code != http.StatusOK {
			t.Fatalf("the first request was answered %d %q", first.Code, first.Body.String())
		}
		if replay.Code != http.StatusUnauthorized || replay.Body.String() == first.Body.String() || replay.Header().Get(IdempotentReplayedHeader) != "" {
			t.Fatalf("a removed client's resend was answered %d %q (replayed %q)", replay.Code, replay.Body.String(), replay.Header().Get(IdempotentReplayedHeader))
		}
		if count := runs.Load(); count != 1 {
			t.Fatalf("ran %d times, want 1", count)
		}
	})
}

// A network token is its network and the principal and roles it carries: two
// sessions of one network with different principals or roles are different
// callers of a key, and the same principal and roles in another order are one
// caller, as a renewed token is.
func TestIdempotentNetworkTokenScopeIsItsPrincipalAndRoles(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := Testing_WithIdempotencyPepper(t.Context(), idempotencyTestPepper)
		testRoute, runs := newIdempotencyTestCallerRoute(ctx, &IdempotencyPolicy{
			Store:    RedisIdempotencyStore(),
			Scope:    IdempotencyScopeCaller,
			Settings: DefaultIdempotencySettings(),
		}, false)
		networkId, userId, _, _ := idempotencyTestTokens(ctx)
		token := func(principal string, roles ...string) string {
			byJwt := session.NewByJwt(networkId, userId, "idempotency", false, false)
			byJwt.Principal = principal
			byJwt.Roles = roles
			return "Bearer " + byJwt.Testing_Sign()
		}
		key := server.NewId().String()
		first := testRoute.serve(ctx, token("synthetic-principal-a", "synthetic-role-a", "synthetic-role-b"), key, `{}`)
		reordered := testRoute.serve(ctx, token("synthetic-principal-a", "synthetic-role-b", "synthetic-role-a"), key, `{}`)
		otherPrincipal := testRoute.serve(ctx, token("synthetic-principal-b", "synthetic-role-a", "synthetic-role-b"), key, `{}`)
		otherRoles := testRoute.serve(ctx, token("synthetic-principal-a", "synthetic-role-a"), key, `{}`)
		for _, w := range []*httptest.ResponseRecorder{first, reordered, otherPrincipal, otherRoles} {
			if w.Code != http.StatusOK {
				t.Fatalf("answered %d %q", w.Code, w.Body.String())
			}
		}
		if reordered.Body.String() != first.Body.String() {
			t.Fatal("the same principal and roles were not answered with the first answer")
		}
		if otherPrincipal.Body.String() == first.Body.String() || otherRoles.Body.String() == first.Body.String() {
			t.Fatal("another principal or other roles of the network were answered with the first principal's answer")
		}
		if count := runs.Load(); count != 3 {
			t.Fatalf("three callers of one network ran %d times, want 3", count)
		}
	})
}

// A route whose credential is optional scopes a request without one by the
// route and a request with a valid one by its caller, so neither is answered
// with the other's answer; a request whose credential does not verify reaches
// the handler, which refuses it as it refuses a bad credential, and writes no
// claim.
func TestIdempotentCallerOrRouteScopeFollowsTheCredential(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := &idempotencyTestStore{IdempotencyStore: RedisIdempotencyStore()}
		testRoute, runs := newIdempotencyTestCallerRoute(ctx, &IdempotencyPolicy{
			Store:    store,
			Scope:    IdempotencyScopeCallerOrRoute,
			Settings: DefaultIdempotencySettings(),
		}, true)
		_, _, networkA, _ := idempotencyTestTokens(ctx)
		_, _, networkB, _ := idempotencyTestTokens(ctx)
		key := server.NewId().String()

		signedOut := testRoute.serve(ctx, "", key, `{}`)
		signedOutAgain := testRoute.serve(ctx, "", key, `{}`)
		caller := testRoute.serve(ctx, networkA, key, `{}`)
		callerAgain := testRoute.serve(ctx, networkA, key, `{}`)
		otherCaller := testRoute.serve(ctx, networkB, key, `{}`)
		claimsBefore, _ := store.counts()
		refused := testRoute.serve(ctx, "Bearer not.a.jwt", key, `{}`)
		claimsAfter, _ := store.counts()

		if signedOut.Code != http.StatusOK || caller.Code != http.StatusOK || otherCaller.Code != http.StatusOK {
			t.Fatalf("answered %d, %d, %d", signedOut.Code, caller.Code, otherCaller.Code)
		}
		if signedOutAgain.Body.String() != signedOut.Body.String() || callerAgain.Body.String() != caller.Body.String() {
			t.Fatal("a repeat was not answered with its own scope's first answer")
		}
		if caller.Body.String() == signedOut.Body.String() || otherCaller.Body.String() == caller.Body.String() {
			t.Fatal("a caller's key shared a record with a signed-out request or another caller")
		}
		if refused.Code != http.StatusUnauthorized || claimsAfter != claimsBefore {
			t.Fatalf("a credential that does not verify was answered %d and wrote %d claims", refused.Code, claimsAfter-claimsBefore)
		}
		if count := runs.Load(); count != 3 {
			t.Fatalf("a signed-out request and two callers with one key ran %d times, want 3", count)
		}
	})
}

// A bearer that only looks like an API key gets no scope and writes no claim:
// one of the wrong length, and a well formed key no network holds, reach the
// handler, which refuses them, without a store write. A key a network holds is
// its own caller.
func TestIdempotentJunkApiKeyWritesNoClaim(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			store := &idempotencyTestStore{IdempotencyStore: policy.Store}
			testRoute, runs := newIdempotencyTestCallerRoute(ctx, &IdempotencyPolicy{
				Store:    store,
				Scope:    IdempotencyScopeCaller,
				Settings: policy.Settings,
			}, false)
			networkId, _, _, _ := idempotencyTestTokens(ctx)
			created, err := apikey.Testing_CreateApiKey(networkId, ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, junk := range []string{
				"Bearer urn_synthetic",
				"Bearer urn_" + strings.Repeat("0", 52),
				"Bearer urn_" + strings.Repeat("z", 52),
			} {
				if w := testRoute.serve(ctx, junk, server.NewId().String(), `{}`); w.Code != http.StatusUnauthorized {
					t.Fatalf("%s: a junk API key was answered %d %q", policy.Store.name(), w.Code, w.Body.String())
				}
			}
			if claims, _ := store.counts(); claims != 0 {
				t.Fatalf("%s: junk API keys wrote %d claims", policy.Store.name(), claims)
			}
			key := server.NewId().String()
			first := testRoute.serve(ctx, "Bearer "+created.ApiKey, key, `{}`)
			repeat := testRoute.serve(ctx, "Bearer "+created.ApiKey, key, `{}`)
			if first.Code != http.StatusOK || repeat.Body.String() != first.Body.String() || runs.Load() != 1 {
				t.Fatalf("%s: an API key's repeat was answered %d %q, %d runs", policy.Store.name(), repeat.Code, repeat.Body.String(), runs.Load())
			}
		}
	})
}

// A policy's RecordedBody is what a repeat is answered: the first request
// gets the handler's whole answer, and the record keeps the body as
// RecordedBody makes it.
func TestIdempotentRepeatGetsTheRecordedBody(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, policy := range idempotencyTestPolicies() {
			policy.RecordedBody = func(body []byte) []byte {
				return []byte(`{"recorded":true}`)
			}
			route := newIdempotencyTestRoute(ctx, policy)
			key := server.NewId().String()
			first := route.serve(ctx, "", key, `{"a":1}`)
			repeat := route.serve(ctx, "", key, `{"a":1}`)
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"run":1`) {
				t.Fatalf("%s: first %d %q", policy.Store.name(), first.Code, first.Body.String())
			}
			if repeat.Code != http.StatusOK || repeat.Body.String() != `{"recorded":true}` {
				t.Fatalf("%s: repeat %d %q", policy.Store.name(), repeat.Code, repeat.Body.String())
			}
			if runs := route.runs.Load(); runs != 1 {
				t.Fatalf("%s: a repeated key ran %d times", policy.Store.name(), runs)
			}
		}
	})
}
