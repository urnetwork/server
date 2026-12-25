package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/session"
)

type optionalAuthTestArgs struct {
	Sort string `json:"sort"`
}

type optionalAuthTestResult struct {
	Sort     string `json:"sort"`
	SignedIn bool   `json:"signed_in"`
}

// WrapWithInputOptionalAuth serves a signed-out request like WrapWithInputNoAuth
// (the impl sees a session with no jwt and the decoded body), and refuses a
// present-but-invalid bearer token like WrapWithInputRequireAuth, so a stale
// token surfaces as a 401 instead of a silently signed-out page.
func TestWrapWithInputOptionalAuth(t *testing.T) {
	impl := func(args *optionalAuthTestArgs, clientSession *session.ClientSession) (*optionalAuthTestResult, error) {
		return &optionalAuthTestResult{
			Sort:     args.Sort,
			SignedIn: clientSession.ByJwt != nil,
		}, nil
	}

	// signed out: the impl runs with no jwt
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"sort":"blocks"}`))
	req.RemoteAddr = "127.0.0.1:52344"
	WrapWithInputOptionalAuth(impl, w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("signed out: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if body := strings.TrimSpace(w.Body.String()); body != `{"sort":"blocks","signed_in":false}` {
		t.Fatalf("signed out: body %q", body)
	}

	// a bearer token that does not parse is a 401, and the impl never runs
	called := false
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/", strings.NewReader(`{"sort":"blocks"}`))
	req.RemoteAddr = "127.0.0.1:52344"
	req.Header.Set("Authorization", "Bearer not.a.jwt")
	WrapWithInputOptionalAuth(
		func(args *optionalAuthTestArgs, clientSession *session.ClientSession) (*optionalAuthTestResult, error) {
			called = true
			return impl(args, clientSession)
		},
		w,
		req,
	)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: status %d, want 401: %s", w.Code, w.Body.String())
	}
	if called {
		t.Fatal("bad token: the impl ran")
	}
}

// WrapWithInputOptionalAuthWhen reads the credential only of a request whose
// input wants the caller. Any other request is served signed out, as by
// WrapWithInputNoAuth, even with a bearer token that does not parse; a request
// that wants the caller is served signed out without a token, and refuses a
// token that does not verify with a 401, as WrapWithInputOptionalAuth does. An
// API key of the wrong length is refused before any lookup, so the test needs
// no keyring or store.
func TestWrapWithInputOptionalAuthWhen(t *testing.T) {
	wantsCaller := func(args *optionalAuthTestArgs) bool {
		return args.Sort == "mine"
	}
	calls := 0
	impl := func(args *optionalAuthTestArgs, clientSession *session.ClientSession) (*optionalAuthTestResult, error) {
		calls += 1
		return &optionalAuthTestResult{
			Sort:     args.Sort,
			SignedIn: clientSession.ByJwt != nil,
		}, nil
	}
	serve := func(body string, authorization string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:52344"
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		WrapWithInputOptionalAuthWhen(wantsCaller, impl, w, req)
		return w
	}

	// an input that does not want the caller: the token is never read
	w := serve(`{"sort":"blocks"}`, "Bearer urn_not-a-key")
	if w.Code != http.StatusOK {
		t.Fatalf("no caller wanted: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if body := strings.TrimSpace(w.Body.String()); body != `{"sort":"blocks","signed_in":false}` {
		t.Fatalf("no caller wanted: body %q", body)
	}

	// an input that wants the caller, without a token: served signed out
	w = serve(`{"sort":"mine"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("caller wanted, no token: status %d, want 200: %s", w.Code, w.Body.String())
	}
	if body := strings.TrimSpace(w.Body.String()); body != `{"sort":"mine","signed_in":false}` {
		t.Fatalf("caller wanted, no token: body %q", body)
	}

	// an input that wants the caller, with a token that does not verify: a
	// 401, and the impl never runs
	w = serve(`{"sort":"mine"}`, "Bearer urn_not-a-key")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("caller wanted, bad token: status %d, want 401: %s", w.Code, w.Body.String())
	}
	if calls != 2 {
		t.Fatalf("the impl ran %d times, want 2", calls)
	}
}
