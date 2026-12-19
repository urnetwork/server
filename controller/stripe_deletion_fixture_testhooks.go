//go:build sidecar_pending && sidecar_testhooks

package controller

import (
	"net/http"
	"net/http/httptest"
)

// Testing_UseStripeDeletionFixture serves raw subscription requests in the
// private API test process. Run serially and restore before the next test.
func Testing_UseStripeDeletionFixture(handler http.Handler) func() {
	fixture := httptest.NewServer(handler)
	previousBaseUrl, previousToken := stripeApiBaseUrl, stripeApiTokenFunc
	stripeApiBaseUrl = fixture.URL
	stripeApiTokenFunc = func() string { return "synthetic-deletion-test-token" }
	return func() {
		stripeApiBaseUrl, stripeApiTokenFunc = previousBaseUrl, previousToken
		fixture.Close()
	}
}
