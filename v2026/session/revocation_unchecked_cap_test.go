package session

// Root cause: decision 3 (revocation_check.go) accepted a credential whose
// revocation check Redis left unanswered for as long as Redis stayed
// unanswered, and a lease held a transport whose rechecks went unanswered for
// as long, up to the credential's horizon. A credential revoked while one
// host's Redis client could not reach its keys kept working on that host for
// the whole failure. Now a credential's run of unanswered checks in a process
// is accepted for RevocationUncheckedCap, then answers 503 and closes its
// transports with 4002 until a check of it is answered.
//
// These tests need neither PostgreSQL nor Redis: the record and session marker
// reads are stand-ins (revocation_refusal_memory_test.go), and the runs' clock
// is the test's.

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Sets the clock of the runs of unanswered checks to the returned value, in
// Unix nanoseconds, for the rest of the test.
func testingUncheckedRunClock(t *testing.T) *atomic.Int64 {
	t.Helper()
	clock := &atomic.Int64{}
	clock.Store(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano())
	now := uncheckedRunNow
	t.Cleanup(func() { uncheckedRunNow = now })
	uncheckedRunNow = func() time.Time { return time.Unix(0, clock.Load()) }
	return clock
}

func testingCappedChecks(path string, credential string) float64 {
	return testutil.ToFloat64(sessionCheckUnavailableCappedCounter.WithLabelValues(path, credential))
}

// A credential whose record goes unanswered at the api is accepted unchecked
// for the cap, then answered 503 (never a credential rejection) until a check
// of it is answered, which starts it over. Before, it was accepted unchecked
// for as long as Redis did not answer.
func TestApiAnswersUnavailableOnceACredentialWentUncheckedForTheCap(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	testingUseByJwtTestKeyring(t)
	credential := testingTaggedClientCredential()
	answer := testingAnswerRevocationRecord(t, credential, nil)
	clock := testingUncheckedRunClock(t)
	authenticate := func() error {
		request, err := http.NewRequest(http.MethodPost, "https://api.example.test/network/clients", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+credential.Testing_Sign())
		clientSession := NewLocalClientSession(t.Context(), "192.0.2.10:443", nil)
		defer clientSession.Cancel()
		return clientSession.Auth(request)
	}
	accepted := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialClient)
	capped := testingCappedChecks(revocationCheckPathApi, revocationCheckCredentialClient)

	answer.Store(int32(testingRecordUnanswered))
	start := clock.Load()
	if err := authenticate(); err != nil {
		t.Fatalf("the first unanswered check answered %v, want the credential accepted unchecked (decision 3)", err)
	}
	clock.Store(start + int64(RevocationUncheckedCap-time.Second))
	if err := authenticate(); err != nil {
		t.Fatalf("an unanswered check within the cap answered %v, want the credential accepted unchecked", err)
	}
	clock.Store(start + int64(RevocationUncheckedCap))
	// the api's authentication answers the stale check as unavailable, a 503
	err := authenticate()
	if !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("a credential unchecked for %s answered %v, want the retryable unavailable error", RevocationUncheckedCap, err)
	}
	if errors.Is(err, ErrByJwtInactive) || errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("a credential unchecked for the cap was rejected as a credential: %v", err)
	}
	if got := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialClient) - accepted; got != 2 {
		t.Errorf("counted %.0f unchecked acceptances, want the 2 within the cap", got)
	}
	if got := testingCappedChecks(revocationCheckPathApi, revocationCheckCredentialClient) - capped; got != 1 {
		t.Errorf("counted %.0f capped checks, want 1", got)
	}

	// an answered check ends the run, and the next unanswered one starts another
	answer.Store(int32(testingRecordValid))
	clock.Add(int64(time.Second))
	if err := authenticate(); err != nil {
		t.Fatalf("an answered check of a valid credential answered %v", err)
	}
	answer.Store(int32(testingRecordUnanswered))
	clock.Add(int64(time.Second))
	if err := authenticate(); err != nil {
		t.Fatalf("an unanswered check after an answered one answered %v, want a new run accepted unchecked", err)
	}
}

// A transport whose rechecks Redis leaves unanswered is held until its
// credential's run reaches the cap, then closed with the unavailable cause,
// 4002, which its client takes as a failed check and redials. Before, the
// lease held it for as long as Redis did not answer.
func TestConnectLeaseClosesUnavailableOnceItsRechecksWentUncheckedForTheCap(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	credential := testingTaggedClientCredential()
	answer := testingAnswerRevocationRecord(t, credential, nil)
	clock := testingUncheckedRunClock(t)
	ctx := WithStateQuerySource(t.Context(), StateQueryConnectH1)

	closed := make(chan int, 1)
	lease, err := startAuthorizationLeaseWithCheck(ctx, credential, func(code int) { closed <- code }, nil, checkLeaseCredential)
	if err != nil {
		t.Fatalf("a valid credential was not admitted: %v", err)
	}
	defer func() {
		lease.Close()
		<-lease.Testing_Done()
	}()
	type recheck struct {
		at  int64
		err error
	}
	rechecks := make(chan recheck, 16)
	lease.Testing_InterposeRecheck(func(check func(context.Context, *ByJwt) error) func(context.Context, *ByJwt) error {
		return func(ctx context.Context, credential *ByJwt) error {
			at := clock.Load()
			err := check(ctx, credential)
			rechecks <- recheck{at, err}
			return err
		}
	})

	answer.Store(int32(testingRecordUnanswered))
	start := clock.Load()
	lease.Recheck()
	if result := <-rechecks; result.err != nil {
		t.Fatalf("the first unanswered recheck answered %v, want the credential accepted unchecked", result.err)
	}
	// a second recheck after the first: the first's hold is decided
	lease.Recheck()
	<-rechecks
	select {
	case code := <-closed:
		t.Fatalf("the transport closed with %d within the cap", code)
	default:
	}

	// rechecks keep coming less than the cap apart, as the backoff's do
	clock.Store(start + int64(RevocationUncheckedCap-time.Minute))
	lease.Recheck()
	if result := <-rechecks; result.err != nil {
		t.Fatalf("an unanswered recheck within the cap answered %v", result.err)
	}
	clock.Store(start + int64(RevocationUncheckedCap))
	lease.Recheck()
	for {
		result := <-rechecks
		if result.at < start+int64(RevocationUncheckedCap) {
			continue
		}
		if !errors.Is(result.err, ErrRevocationCheckStale) {
			t.Fatalf("a recheck unchecked for %s answered %v, which holds the transport", RevocationUncheckedCap, result.err)
		}
		break
	}
	if code := <-closed; code != AuthorizationUnavailableCloseCode {
		t.Fatalf("the transport closed with %d, want the unavailable cause %d", code, AuthorizationUnavailableCloseCode)
	}
}

// A lease whose rechecks get no answer for another reason, such as an
// unavailable SQL state query, is still held past the cap (owner decision
// 2026-10-11): only revocation checks Redis leaves unanswered are capped.
func TestConnectLeaseStillHoldsThroughAnUnavailableStatePastTheCap(t *testing.T) {
	credential := testingTaggedClientCredential()
	clock := testingUncheckedRunClock(t)
	ctx := WithStateQuerySource(t.Context(), StateQueryConnectH1)
	var unavailable atomic.Bool
	check := func(ctx context.Context, credential *ByJwt) error {
		if unavailable.Load() {
			return errors.Join(ErrAuthUnavailable, errors.New("synthetic state query outage"))
		}
		return nil
	}
	closed := make(chan int, 1)
	lease, err := startAuthorizationLeaseWithCheck(ctx, credential, func(code int) { closed <- code }, nil, check)
	if err != nil {
		t.Fatalf("a valid credential was not admitted: %v", err)
	}
	defer func() {
		lease.Close()
		<-lease.Testing_Done()
	}()
	rechecks := make(chan error, 16)
	lease.Testing_InterposeRecheck(func(check func(context.Context, *ByJwt) error) func(context.Context, *ByJwt) error {
		return func(ctx context.Context, credential *ByJwt) error {
			err := check(ctx, credential)
			rechecks <- err
			return err
		}
	})
	unavailable.Store(true)
	for range 3 {
		lease.Recheck()
		if err := <-rechecks; !errors.Is(err, ErrAuthUnavailable) {
			t.Fatalf("the stand-in answered %v", err)
		}
		clock.Add(int64(RevocationUncheckedCap))
	}
	select {
	case code := <-closed:
		t.Fatalf("a lease held through an unavailable state query closed with %d", code)
	default:
	}
}

// The session marker read that a refresh and every untagged session credential
// make: accepted unchecked within the cap, then answered 503 until it answers.
// Before, the marker was skipped for as long as Redis did not answer.
func TestSessionMarkerUncheckedForTheCapAnswersUnavailable(t *testing.T) {
	credential := testingTaggedSessionCredential()
	marker := testingAnswerSessionMarker(t)
	clock := testingUncheckedRunClock(t)
	ctx := WithStateQuerySource(t.Context(), StateQueryApiRefresh)

	unanswered := errors.Join(ErrAuthUnavailable, ErrSessionStoreUnavailable)
	marker.Store(&unanswered)
	start := clock.Load()
	if unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget); !unchecked || err != nil {
		t.Fatalf("the first unanswered marker read answered unchecked=%v %v, want it skipped (decision 3)", unchecked, err)
	}
	clock.Store(start + int64(RevocationUncheckedCap-time.Second))
	if unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget); !unchecked || err != nil {
		t.Fatalf("an unanswered marker read within the cap answered unchecked=%v %v", unchecked, err)
	}
	clock.Store(start + int64(RevocationUncheckedCap))
	unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget)
	if unchecked || !errors.Is(err, ErrRevocationCheckStale) || !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("a marker unanswered for %s answered unchecked=%v %v, want the retryable unavailable error", RevocationUncheckedCap, unchecked, err)
	}

	var answered error
	marker.Store(&answered)
	if unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget); unchecked || err != nil {
		t.Fatalf("an answered marker read answered unchecked=%v %v", unchecked, err)
	}
	marker.Store(&unanswered)
	clock.Add(int64(time.Second))
	if unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget); !unchecked || err != nil {
		t.Fatalf("an unanswered marker read after an answered one answered unchecked=%v %v, want a new run skipped", unchecked, err)
	}
}

// A run starts at the first unanswered check, continues while unanswered
// checks come less than the cap apart, restarts after a gap of the cap or
// more, ends at an answer, and survives its generation's turnover.
func TestUncheckedRunsStartContinueRestartAndEnd(t *testing.T) {
	const limit = time.Minute
	runs := newUncheckedRuns(2)
	key := newRevocationRefusalKey(testingTaggedClientCredential(), nil)
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	for _, step := range []struct {
		at    time.Duration
		stale bool
	}{
		{0, false},
		{limit / 2, false},
		{limit - time.Nanosecond, false},
		{limit, true},
		{limit + limit/2, true},
		// a gap of the limit since the last unanswered check starts a new run
		{3 * limit, false},
		{3*limit + limit/2, false},
	} {
		if stale := runs.unanswered(key, start.Add(step.at), limit); stale != step.stale {
			t.Errorf("at %s the run reported stale=%v, want %v", step.at, stale, step.stale)
		}
	}

	runs.answered(key)
	if stale := runs.unanswered(key, start.Add(4*limit), limit); stale {
		t.Error("an answered run was still stale")
	}
	runs.unanswered(key, start.Add(4*limit+limit/2), limit)

	// two other credentials turn the generation over; the run moves back
	for range 2 {
		runs.unanswered(newRevocationRefusalKey(testingTaggedClientCredential(), nil), start, limit)
	}
	if stale := runs.unanswered(key, start.Add(5*limit), limit); !stale {
		t.Error("a run lost its start across the generation turnover")
	}
	runs.answered(key)
	runs.forget()
	if got := runs.count.Load(); got != 0 {
		t.Errorf("forgotten runs still count %d", got)
	}
}
