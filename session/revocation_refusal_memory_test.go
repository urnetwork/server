package session

// Root cause: decision 3 (revocation_check.go) accepted every credential whose
// revocation check Redis left unanswered, including one a check of the same
// process had just been answered a refusal for. A removed, rotated or revoked
// credential that kept retrying was accepted at the process's unanswered rate,
// and a transport admitted before its session was revoked was held while its
// own rechecks went unanswered, though another check had already found the
// session revoked. An unanswered check now refuses a credential the process
// was answered a refusal for within RevocationRefusalMemorySettings.Ttl.
//
// These tests need neither PostgreSQL nor Redis: the record and session marker
// reads are stand-ins whose answer each test sets, and an unanswered read
// fails at once while the caller still waits, as a pool timeout does.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

type testingRecordAnswer int32

const (
	testingRecordValid testingRecordAnswer = iota
	testingRecordMiss
	testingRecordClientRemoved
	testingRecordSessionRevoked
	testingRecordUnanswered
)

var errTestingRevocationStoreStall = errors.New("synthetic revocation store stall")

// Stands in for the record read of credential, answering what the returned
// value holds: a valid record, a miss, a removed client, a revoked session,
// or no answer.
func testingAnswerRevocationRecord(t *testing.T, credential *ByJwt, parentClientId *server.Id) *atomic.Int32 {
	t.Helper()
	answer := &atomic.Int32{}
	read := readRevocationRecord
	t.Cleanup(func() { readRevocationRecord = read })
	readRevocationRecord = func(ctx context.Context, key string, fields []string) ([]any, error) {
		values := testingValidRevocationRecord(credential, parentClientId, fields)
		switch testingRecordAnswer(answer.Load()) {
		case testingRecordMiss:
			return make([]any, len(fields)), nil
		case testingRecordClientRemoved:
			for i, field := range fields {
				if strings.HasPrefix(field, "c:") {
					values[i] = revocationTombstone
				}
			}
		case testingRecordSessionRevoked:
			for i, field := range fields {
				if strings.HasPrefix(field, "s:") {
					values[i] = revocationTombstone
				}
			}
		case testingRecordUnanswered:
			return nil, errTestingRevocationStoreStall
		}
		return values, nil
	}
	return answer
}

// Stands in for the session marker read, answering err.
func testingAnswerSessionMarker(t *testing.T) *atomic.Pointer[error] {
	t.Helper()
	answer := &atomic.Pointer[error]{}
	answer.Store(new(error))
	check := checkSessionMarker
	t.Cleanup(func() { checkSessionMarker = check })
	checkSessionMarker = func(ctx context.Context, networkId, sessionId server.Id) error {
		return *answer.Load()
	}
	return answer
}

func testingUnansweredRefusals(path string, credential string) float64 {
	return testutil.ToFloat64(sessionCheckUnavailableRefusedCounter.WithLabelValues(path, credential))
}

// A removed client's credential, retried at the api while its record goes
// unanswered, gets the refusal the record answered, through the api's whole
// authentication. Before, each unanswered retry was accepted unchecked.
func TestApiRefusesARemovedClientWhoseRecordGoesUnanswered(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	testingUseByJwtTestKeyring(t)
	credential := testingTaggedClientCredential()
	answer := testingAnswerRevocationRecord(t, credential, nil)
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

	answer.Store(int32(testingRecordClientRemoved))
	if err := authenticate(); !errors.Is(err, ErrByJwtInactive) {
		t.Fatalf("the record's refusal of a removed client answered %v", err)
	}

	accepted := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialClient)
	refused := testingUnansweredRefusals(revocationCheckPathApi, revocationCheckCredentialClient)
	answer.Store(int32(testingRecordUnanswered))
	const retries = 3
	for range retries {
		if err := authenticate(); !errors.Is(err, ErrByJwtInactive) {
			t.Fatalf("a removed client retrying while its record went unanswered got %v, want the refusal the record answered", err)
		}
	}
	if got := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialClient) - accepted; got != 0 {
		t.Errorf("accepted %.0f retries of a refused credential unchecked", got)
	}
	if got := testingUnansweredRefusals(revocationCheckPathApi, revocationCheckCredentialClient) - refused; got != retries {
		t.Errorf("counted %.0f unanswered checks refused from memory, want %d", got, retries)
	}
}

// A transport admitted before its session was revoked, whose recheck Redis
// leaves unanswered after another transport of the same credential was refused
// for the revocation, is retired as revoked. Before, the unanswered recheck
// accepted the credential and held the lease.
func TestConnectLeaseRetiresARevokedSessionWhoseRecheckGoesUnanswered(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	credential := testingTaggedClientCredential()
	sessionId := server.NewId()
	credential.SessionId = &sessionId
	answer := testingAnswerRevocationRecord(t, credential, nil)
	ctx := WithStateQuerySource(t.Context(), StateQueryConnectH1)

	closed := make(chan int, 1)
	lease, err := startAuthorizationLeaseWithCheck(ctx, credential, func(code int) { closed <- code }, nil, checkLeaseCredential)
	if err != nil {
		t.Fatalf("a valid credential was not admitted: %v", err)
	}
	defer lease.Close()
	rechecks := make(chan error, 4)
	lease.Testing_InterposeRecheck(func(check func(context.Context, *ByJwt) error) func(context.Context, *ByJwt) error {
		return func(ctx context.Context, credential *ByJwt) error {
			err := check(ctx, credential)
			rechecks <- err
			return err
		}
	})

	// a second transport of the credential: Redis answers the revocation
	answer.Store(int32(testingRecordSessionRevoked))
	if err := ValidateByJwtState(ctx, credential, true); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the record's revocation answered %v", err)
	}

	// the first transport's recheck: Redis does not answer
	answer.Store(int32(testingRecordUnanswered))
	lease.Recheck()
	select {
	case err := <-rechecks:
		if !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("the unanswered recheck of a session found revoked answered %v, which holds the transport", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the recheck did not run")
	}
	select {
	case code := <-closed:
		if code != AuthorizationRevokedCloseCode {
			t.Fatalf("the transport closed with %d, want the revoked cause %d", code, AuthorizationRevokedCloseCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transport of a revoked session was kept")
	}
}

// A session the marker found revoked, behind a record miss, is refused when
// its record later goes unanswered: the session's revocation covers every
// credential of the session. Before, the unanswered record accepted it.
func TestUnansweredRecordRefusesASessionItsMarkerFoundRevoked(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	credential := testingTaggedSessionCredential()
	answer := testingAnswerRevocationRecord(t, credential, nil)
	marker := testingAnswerSessionMarker(t)
	ctx := WithStateQuerySource(t.Context(), StateQueryApiOther)

	answer.Store(int32(testingRecordMiss))
	revoked := ErrSessionRevoked
	marker.Store(&revoked)
	if err := ValidateByJwtState(ctx, credential, false); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the marker's revocation answered %v", err)
	}

	accepted := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialSession)
	answer.Store(int32(testingRecordUnanswered))
	if err := ValidateByJwtState(ctx, credential, false); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("a revoked session whose record went unanswered got %v, want its revocation", err)
	}
	if got := testingUncheckedAcceptances(revocationCheckPathApi, revocationCheckCredentialSession) - accepted; got != 0 {
		t.Errorf("accepted a revoked session %.0f times unchecked", got)
	}
}

// The session marker read that ValidateByJwtState's untagged branch,
// ValidateByJwtStateForParent and ValidateByJwtStateInTx (a refresh) make
// first: unanswered after the marker answered the session revoked, it refuses
// rather than skipping the marker. Before, it reported the marker unchecked.
func TestUnansweredSessionMarkerRefusesASessionItFoundRevoked(t *testing.T) {
	credential := testingTaggedSessionCredential()
	marker := testingAnswerSessionMarker(t)
	ctx := WithStateQuerySource(t.Context(), StateQueryApiRefresh)

	revoked := ErrSessionRevoked
	marker.Store(&revoked)
	if _, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the marker's revocation answered %v", err)
	}

	unanswered := errors.Join(ErrAuthUnavailable, ErrSessionStoreUnavailable)
	marker.Store(&unanswered)
	unchecked, err := validateSessionAuthority(ctx, credential, RevocationCheckBudget)
	if unchecked || !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("an unanswered marker of a session found revoked answered unchecked=%v %v, want its revocation", unchecked, err)
	}

	// another session of the network is not refused by it
	other := testingTaggedSessionCredential()
	other.NetworkId = credential.NetworkId
	if unchecked, err := validateSessionAuthority(ctx, other, RevocationCheckBudget); !unchecked || err != nil {
		t.Fatalf("an unanswered marker of another session answered unchecked=%v %v, want it skipped (decision 3)", unchecked, err)
	}
}

// Decision 3 still holds for what was never refused: a credential the process
// was not answered a refusal for, another credential of a removed client's
// network, and a refusal answered longer ago than RevocationRefusalMemorySettings.Ttl
// are accepted unchecked.
func TestUnansweredRecordStillAcceptsWhatWasNeverRefused(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	ctx := WithStateQuerySource(t.Context(), StateQueryConnectH1)
	removed := testingTaggedClientCredential()
	sibling := removed.Client(server.NewId(), server.NewId())
	sibling.RootClientId = sibling.ClientId
	answer := testingAnswerRevocationRecord(t, removed, nil)

	answer.Store(int32(testingRecordClientRemoved))
	if err := ValidateByJwtState(ctx, removed, true); !errors.Is(err, ErrByJwtInactive) {
		t.Fatalf("the record's refusal answered %v", err)
	}
	answer.Store(int32(testingRecordUnanswered))
	if err := ValidateByJwtState(ctx, sibling, true); err != nil {
		t.Fatalf("a never-refused credential of the same network got %v while its record went unanswered, want it accepted unchecked", err)
	}
	if err := ValidateByJwtState(ctx, testingTaggedClientCredential(), true); err != nil {
		t.Fatalf("an unrelated credential got %v while its record went unanswered, want it accepted unchecked", err)
	}
}

// A refusal is served for RevocationRefusalMemorySettings.Ttl after the check that
// answered it and no longer; serving it does not extend it, and only an
// answered refusal starts it again. Only definitive refusals are remembered.
func TestAnsweredRefusalIsServedNoLongerThanItsTtl(t *testing.T) {
	memory := newRevocationRefusalMemory(4, DefaultRevocationRefusalMemorySettings().Ttl)
	key := newRevocationRefusalKey(testingTaggedClientCredential(), nil)
	answered := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	memory.remember(key, ErrByJwtInactive, answered)

	for _, at := range []time.Duration{0, DefaultRevocationRefusalMemorySettings().Ttl / 2, DefaultRevocationRefusalMemorySettings().Ttl - time.Nanosecond} {
		if err := memory.refusal(key, answered.Add(at)); !errors.Is(err, ErrByJwtInactive) {
			t.Errorf("%s after the answer the refusal was %v", at, err)
		}
	}
	if err := memory.refusal(key, answered.Add(DefaultRevocationRefusalMemorySettings().Ttl)); err != nil {
		t.Errorf("the refusal was served %s after its answer: %v", DefaultRevocationRefusalMemorySettings().Ttl, err)
	}

	memory.remember(key, ErrSessionRevoked, answered.Add(time.Hour))
	if err := memory.refusal(key, answered.Add(time.Hour+DefaultRevocationRefusalMemorySettings().Ttl-time.Nanosecond)); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("a refusal answered again was not served: %v", err)
	}

	for _, err := range []error{nil, ErrAuthUnavailable, errors.Join(ErrAuthUnavailable, ErrSessionStoreUnavailable), errors.Join(ErrByJwtInactive, ErrAuthUnavailable), errors.New("unexpected")} {
		other := newRevocationRefusalKey(testingTaggedClientCredential(), nil)
		memory.remember(other, err, answered)
		if got := memory.refusal(other, answered); got != nil {
			t.Errorf("remembered %v as a refusal: served %v", err, got)
		}
	}
}
