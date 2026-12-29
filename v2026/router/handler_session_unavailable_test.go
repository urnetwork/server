package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

// An authentication or session store that did not answer is a 503 with a retry
// hint and the fixed body, whichever of its two names the error carries and
// however it was wrapped. The answer had no hint, and an error with the
// store's name alone was a 500. A session refusal keeps its own status, and
// any other error stays a 500 without a hint.
func TestRaiseHttpErrorAnswersAnUnavailableSessionStoreAsRetryable(t *testing.T) {
	for _, err := range []error{
		session.ErrAuthUnavailable,
		session.ErrSessionStoreUnavailable,
		errors.Join(session.ErrAuthUnavailable, session.ErrSessionStoreUnavailable),
		fmt.Errorf("[impl]%w", fmt.Errorf("mint: %w", session.ErrSessionStoreUnavailable)),
	} {
		w := httptest.NewRecorder()
		if !DeclaresHttpStatus(err) || !RaiseHttpError(err, w) {
			t.Errorf("%v: not answered as a declared status", err)
		}
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
			t.Errorf("%v: answered %d with Retry-After %q, want 503 and 1", err, w.Code, w.Header().Get("Retry-After"))
		}
		if body := w.Body.String(); body != "{\"error\":\"Authentication temporarily unavailable.\"}\n" {
			t.Errorf("%v: body %q", err, body)
		}
	}

	for _, c := range []struct {
		err    error
		status int
	}{
		{&session.SessionError{Code: "session_limit_reached", Status: http.StatusConflict}, http.StatusConflict},
		{errors.New("synthetic"), http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		RaiseHttpError(c.err, w)
		if w.Code != c.status || w.Header().Get("Retry-After") != "" {
			t.Errorf("%v: answered %d with Retry-After %q, want %d without one", c.err, w.Code, w.Header().Get("Retry-After"), c.status)
		}
	}
}

// The same outage raised out of a handler's transaction, by any kind of
// handler, is answered as a returned one: the router's recover answered 500,
// and PrivateErrors an error with the store's name alone 503 without a hint.
func TestRouterAnswersARaisedUnavailableSessionStoreAsRetryable(t *testing.T) {
	want := lockTimeoutTestResponse{
		code:        http.StatusServiceUnavailable,
		body:        "{\"error\":\"Authentication temporarily unavailable.\"}\n",
		contentType: "application/json",
		retryAfter:  "1",
	}
	for _, err := range []error{
		errors.Join(session.ErrSessionStoreUnavailable, context.DeadlineExceeded),
		fmt.Errorf("deactivate: %w", session.ErrSessionStoreUnavailable),
	} {
		for _, handler := range lockTimeoutTestHandlers(err, true) {
			if response := lockTimeoutTestServe(handler.handler); response != want {
				t.Errorf("%s raised %q: answered %+v, want %+v", handler.name, err, response, want)
			}
		}
	}
}
