package handlers

// find-providers2's `exit_class` over http, through the handlers the api
// serves (NetworkFindProviders2, and NetworkFindProviders2WithOwners, which the
// api registers when it owns the appearance counter and the strict handover
// control). None of these requests reaches a store: a refusal is decided
// before discovery runs.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The find-providers2 handlers the api can serve, unowned: no appearance
// counter, and a strict handover control that overrides nothing.
func findProviders2RouteHandlers() []http.HandlerFunc {
	return []http.HandlerFunc{
		NetworkFindProviders2,
		NetworkFindProviders2WithOwners(nil, nil),
	}
}

func findProviders2RouteRequest(body string, authorization string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/network/find-providers2", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	return request
}

// A caller that is not on UR Pro and asks for the residential lock is refused
// the way auth-client refuses a Pro feature: HTTP 200, `error.upgrade_required`
// with a message, and no providers. The gate used to return a plain error,
// which the router answers with a bare 500 ("Error. Please email
// support@ur.io for help.").
func TestFindProviders2RouteRefusesExitClassWithoutProAsUpgradeRequired(t *testing.T) {
	for _, handler := range findProviders2RouteHandlers() {
		recorder := httptest.NewRecorder()
		handler(recorder, findProviders2RouteRequest(
			`{"specs": [{"best_available": true}], "count": 1, "exit_class": "residential"}`,
			"",
		))

		connect.AssertEqual(t, recorder.Code, http.StatusOK)
		var result struct {
			Providers []json.RawMessage `json:"providers"`
			Error     *struct {
				UpgradeRequired bool   `json:"upgrade_required"`
				Message         string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			t.Fatalf("the refusal is not the json result: %s (%q)", err, recorder.Body.String())
		}
		if result.Error == nil {
			t.Fatalf("no error in %q", recorder.Body.String())
		}
		connect.AssertEqual(t, result.Error.UpgradeRequired, true)
		connect.AssertEqual(t, result.Error.Message, "Residential-only exits are a UR Pro feature. Upgrade to UR Pro to use exit_class.")
		// an empty list, never null, so a client can read it as it reads any answer
		connect.AssertEqual(t, result.Providers != nil, true)
		connect.AssertEqual(t, len(result.Providers), 0)
	}
}

// An exit_class the server cannot enforce is refused with a 400 that names the
// accepted value, before the Pro gate, as auth-client refuses it before its
// Pro check. It used to be a bare 500.
func TestFindProviders2RouteRefusesAnUnknownExitClassWith400(t *testing.T) {
	for _, handler := range findProviders2RouteHandlers() {
		recorder := httptest.NewRecorder()
		handler(recorder, findProviders2RouteRequest(
			`{"specs": [{"best_available": true}], "count": 1, "exit_class": "datacenter"}`,
			"",
		))

		connect.AssertEqual(t, recorder.Code, http.StatusBadRequest)
		connect.AssertEqual(t, strings.TrimSpace(recorder.Body.String()), `exit_class must be "residential".`)
	}
}

// A request with exit_class is answered for the caller its Authorization header
// names, so a network on UR Pro can use the lock over http. The route used to
// read no credential at all, so every caller, a Pro one included, was refused.
// A credential that does not verify is a 401, as on every route that
// authenticates, and is never answered as a signed-out caller. An API key of
// the wrong length is refused before any lookup.
func TestFindProviders2RouteAuthenticatesAnExitClassRequest(t *testing.T) {
	for _, handler := range findProviders2RouteHandlers() {
		recorder := httptest.NewRecorder()
		handler(recorder, findProviders2RouteRequest(
			`{"specs": [{"best_available": true}], "count": 1, "exit_class": "residential"}`,
			"Bearer urn_not-a-key",
		))

		connect.AssertEqual(t, recorder.Code, http.StatusUnauthorized)
	}
}
