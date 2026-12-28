package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The gate answers a limited sign-in 403 sign_in_again before the handler, and
// leaves every other credential to it: a full sign-in, none, an API key, and a
// token whose signature does not hold, which the handler's own authentication
// refuses.
func TestTheLimitedSignInGateRefusesOnlyALimitedSignIn(t *testing.T) {
	defer server.Testing_PushSidecarConfig("")()

	reached := false
	refusals := 0
	route := RefuseLimitedSignIns(NewRoute("POST", "/act", func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}), func(ctx context.Context, byJwt *session.ByJwt) bool {
		refusals += 1
		return true
	})
	if !route.RefusesLimitedSignIns() || NewRoute("POST", "/act", nil).RefusesLimitedSignIns() {
		t.Fatal("a route does not say whether it has the gate")
	}

	full := session.NewByJwt(server.NewId(), server.NewId(), "limited-gate", false, false)
	limited := session.NewByJwt(server.NewId(), server.NewId(), "limited-gate", false, false)
	limited.Limited = true
	limitedToken := limited.Testing_Sign()

	for _, test := range []struct {
		name          string
		authorization string
		refused       bool
	}{
		{"a limited sign-in", "Bearer " + limitedToken, true},
		{"its client", "Bearer " + limited.Client(server.NewId(), server.NewId()).Testing_Sign(), true},
		{"a full sign-in", "Bearer " + full.Testing_Sign(), false},
		{"no credential", "", false},
		{"an API key", "Bearer urn_key", false},
		{"a token whose signature does not hold", "Bearer " + limitedToken[:len(limitedToken)-8] + "AAAAAAAA", false},
	} {
		reached = false
		before := refusals
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest("POST", "/act", nil)
		if test.authorization != "" {
			r.Header.Set("Authorization", test.authorization)
		}
		w := httptest.NewRecorder()
		NewRouter(ctx, []*Route{route}).ServeHTTP(w, r)
		cancel()
		if reached == test.refused || (refusals != before) != test.refused {
			t.Errorf("%s: handler ran = %t, refusals %d", test.name, reached, refusals-before)
		}
		if !test.refused {
			continue
		}
		var body struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusForbidden || body.Code != session.SignInAgainCode || body.Error == "" {
			t.Errorf("%s: status = %d body = %q", test.name, w.Code, w.Body.String())
		}
	}
}
