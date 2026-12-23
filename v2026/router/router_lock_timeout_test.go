// A lock wait its transaction's bound ended (55P03, server.PgLockTimeout) is
// answered 503 with Retry-After: 1 and the fixed busy body (RaiseHttpError)
// on every route, whether the handler's transaction raised it or the handler
// returned it, and every other error keeps the answer it had.
//
// Root cause, 2026-12-12: server.Tx raises a statement's 55P03. A raw
// handler, such as POST /network/provider-egress-health and
// /network/provider-egress-attempt, and a json-wrapped impl that does not
// catch the raise, pass it to the router's recover, which answered every raise
// with a 500. PrivateErrors answered it 503 without a retry hint.
package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The response of one request, by value, so answers compare directly.
type lockTimeoutTestResponse struct {
	code        int
	body        string
	contentType string
	retryAfter  string
}

// The answer to a lock timeout (RaiseHttpError).
var lockTimeoutTestBusy = lockTimeoutTestResponse{
	code:        http.StatusServiceUnavailable,
	body:        "{\"error\":\"Temporarily busy. Retry shortly.\"}\n",
	contentType: "application/json",
	retryAfter:  "1",
}

// The shapes a statement's 55P03 takes out of server.Tx: the statement's own
// error, as a model wraps it, and joined with the cancellation of its
// statement stop.
func lockTimeoutTestErrs() []error {
	lockTimeout := &pgconn.PgError{Severity: "ERROR", Code: pgerrcode.LockNotAvailable, Message: "canceling statement due to lock timeout"}
	return []error{
		lockTimeout,
		fmt.Errorf("select synthetic claim: %w", lockTimeout),
		errors.Join(lockTimeout, context.Canceled),
	}
}

// One route of each way a handler's error reaches the router's answer.
type lockTimeoutTestHandler struct {
	name    string
	private bool
	handler http.HandlerFunc
}

// The handlers that raise err, or return it when raise is false: a raw
// handler (raise only: it writes its own answer to a returned error), and
// the json wrappers with and without PrivateErrors.
func lockTimeoutTestHandlers(err error, raise bool) []lockTimeoutTestHandler {
	fail := func() (string, error) {
		if raise {
			panic(err)
		}
		return "", err
	}
	impl := func(clientSession *session.ClientSession) (string, error) {
		defer clientSession.Cancel()
		return fail()
	}
	inputImpl := func(_ map[string]string, clientSession *session.ClientSession) (string, error) {
		defer clientSession.Cancel()
		return fail()
	}
	handlers := []lockTimeoutTestHandler{
		{name: "wrap", handler: func(w http.ResponseWriter, r *http.Request) { WrapNoAuth(impl, w, r) }},
		{name: "wrap_input", handler: func(w http.ResponseWriter, r *http.Request) { WrapWithInputNoAuth(inputImpl, w, r) }},
		{name: "private", private: true, handler: func(w http.ResponseWriter, r *http.Request) { WrapNoAuth(PrivateErrors(impl), w, r) }},
		{name: "private_input", private: true, handler: func(w http.ResponseWriter, r *http.Request) {
			WrapWithInputNoAuth(PrivateErrorsWithInput(inputImpl), w, r)
		}},
	}
	if raise {
		handlers = append(handlers, lockTimeoutTestHandler{name: "raw", handler: func(http.ResponseWriter, *http.Request) {
			panic(err)
		}})
	}
	return handlers
}

// Serves one request through a router whose only route is handler.
func lockTimeoutTestServe(handler http.HandlerFunc) lockTimeoutTestResponse {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	router := NewRouter(ctx, []*Route{NewRoute("POST", "/synthetic/lock-timeout", handler)})
	request := httptest.NewRequest(http.MethodPost, "/synthetic/lock-timeout", strings.NewReader(`{"name":"synthetic"}`))
	request.RemoteAddr = "192.0.2.10:4500"
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return lockTimeoutTestResponse{
		code:        response.Code,
		body:        response.Body.String(),
		contentType: response.Header().Get("Content-Type"),
		retryAfter:  response.Header().Get("Retry-After"),
	}
}

// A lock timeout raised out of the handler's transaction reached the router's
// recover and was answered 500, or 503 without a retry hint by PrivateErrors.
func TestRouterAnswersARaisedLockTimeoutAsRetryable(t *testing.T) {
	for _, err := range lockTimeoutTestErrs() {
		for _, handler := range lockTimeoutTestHandlers(err, true) {
			if response := lockTimeoutTestServe(handler.handler); response != lockTimeoutTestBusy {
				t.Errorf("%s raised %v: answered %+v, want %+v", handler.name, err, response, lockTimeoutTestBusy)
			}
		}
	}
}

// A lock timeout the handler returns is answered the same way. The json
// wrappers did since 2026-10-25 (RaiseHttpError); PrivateErrors answered it
// 503 without a retry hint.
func TestRouterAnswersAReturnedLockTimeoutAsRetryable(t *testing.T) {
	for _, err := range lockTimeoutTestErrs() {
		for _, handler := range lockTimeoutTestHandlers(err, false) {
			if response := lockTimeoutTestServe(handler.handler); response != lockTimeoutTestBusy {
				t.Errorf("%s returned %v: answered %+v, want %+v", handler.name, err, response, lockTimeoutTestBusy)
			}
		}
	}
}

// Every other error, raised or returned, keeps its answer: the router answers
// any other raise 500 without reading a declared status, the json wrappers
// answer a returned error by its declared status or 500, and PrivateErrors an
// undeclared one with a fixed 503 without a retry hint.
func TestRouterKeepsTheAnswerOfEveryOtherError(t *testing.T) {
	unexpected := lockTimeoutTestResponse{code: http.StatusInternalServerError, body: UnexpectedErrorMessage + "\n", contentType: "text/plain; charset=utf-8"}
	unavailable := lockTimeoutTestResponse{code: http.StatusServiceUnavailable, body: "Service temporarily unavailable.\n", contentType: "text/plain; charset=utf-8"}
	conflict := lockTimeoutTestResponse{code: http.StatusConflict, body: "synthetic conflict\n", contentType: "text/plain; charset=utf-8"}
	uniqueViolation := &pgconn.PgError{Severity: "ERROR", Code: pgerrcode.UniqueViolation, Message: "duplicate key value violates unique constraint"}
	for _, c := range []struct {
		err   error
		raise bool
		// the answer of a raw or json-wrapped route, and of a PrivateErrors one
		want        lockTimeoutTestResponse
		wantPrivate lockTimeoutTestResponse
	}{
		{err: uniqueViolation, raise: true, want: unexpected, wantPrivate: unavailable},
		{err: fmt.Errorf("insert synthetic row: %w", uniqueViolation), raise: true, want: unexpected, wantPrivate: unavailable},
		{err: errors.New("409 synthetic conflict"), raise: true, want: unexpected, wantPrivate: conflict},
		{err: server.DbContextDoneError, raise: true, want: unavailable, wantPrivate: unavailable},
		{err: uniqueViolation, raise: false, want: unexpected, wantPrivate: unavailable},
		{err: errors.New("409 synthetic conflict"), raise: false, want: conflict, wantPrivate: conflict},
	} {
		for _, handler := range lockTimeoutTestHandlers(c.err, c.raise) {
			want := c.want
			if handler.private {
				want = c.wantPrivate
			}
			if response := lockTimeoutTestServe(handler.handler); response != want {
				t.Errorf("%s (raised %v) %v: answered %+v, want %+v", handler.name, c.raise, c.err, response, want)
			}
		}
	}
}
