package model

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

// What a mint raises in its transaction is the route's error where the router
// has an answer for it: a session refusal as it is, and a session store that
// did not answer, under either of its names, as session.ErrAuthUnavailable.
// The unavailable store continued to the router, which answered 500. The
// result a transaction set before it raised is dropped, and any other panic
// continues.
func TestRecoverSessionRefusalReturnsAnUnavailableStore(t *testing.T) {
	raise := func(raised any) (result *AuthCodeCreateResult, err error, continued any) {
		defer func() { continued = recover() }()
		result, err = func() (result *AuthCodeCreateResult, returnErr error) {
			defer recoverSessionRefusal(&result, &returnErr)
			result = &AuthCodeCreateResult{AuthCode: "rolled back"}
			panic(raised)
		}()
		return
	}

	for _, raised := range []error{
		errors.Join(session.ErrAuthUnavailable, session.ErrSessionStoreUnavailable),
		errors.Join(session.ErrAuthUnavailable, errors.New("synthetic")),
		fmt.Errorf("mint: %w", session.ErrSessionStoreUnavailable),
	} {
		result, err, continued := raise(raised)
		if continued != nil || err != session.ErrAuthUnavailable || result != nil {
			t.Errorf("%q raised: result %+v, error %v, continued %v", raised, result, err, continued)
		}
	}

	refusal := &session.SessionError{Code: "session_limit_reached", Status: http.StatusConflict}
	if result, err, continued := raise(refusal); continued != nil || err != error(refusal) || result != nil {
		t.Errorf("a refusal raised: result %+v, error %v, continued %v", result, err, continued)
	}

	for _, raised := range []any{errors.New("synthetic"), "synthetic"} {
		if _, _, continued := raise(raised); continued != raised {
			t.Errorf("%v raised continued as %v", raised, continued)
		}
	}
}
