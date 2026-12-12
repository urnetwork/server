package controller

// The Play API's access token cache (play_api.go) against a fake OAuth token
// endpoint, on an injected clock. Every token is synthetic.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A fake OAuth token endpoint whose answers the test switches: a new access
// token "access-<n>" for the n-th request, or a failure status. With hold
// set, each answer waits until hold is closed.
type playTokenCacheTestEndpoint struct {
	hold chan struct{}

	stateLock     sync.Mutex
	requests      int
	failureStatus int
	server        *httptest.Server
}

func newPlayTokenCacheTestEndpoint(t testing.TB, hold chan struct{}) *playTokenCacheTestEndpoint {
	self := &playTokenCacheTestEndpoint{
		hold: hold,
	}
	self.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if self.hold != nil {
			<-self.hold
		}
		self.stateLock.Lock()
		self.requests += 1
		n := self.requests
		failureStatus := self.failureStatus
		self.stateLock.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if failureStatus != 0 {
			w.WriteHeader(failureStatus)
			json.NewEncoder(w).Encode(map[string]any{"error": "synthetic failure"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("access-%d", n),
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(self.server.Close)

	previousTokenUrl := playOAuthTokenUrl
	previousClientId := playClientId
	previousClientSecret := playClientSecret
	previousRefreshToken := playRefreshToken
	playOAuthTokenUrl = self.server.URL
	playClientId = func() string { return "play-token-cache-test-client" }
	playClientSecret = func() string { return "play-token-cache-test-secret" }
	playRefreshToken = func() string { return "play-token-cache-test-refresh" }
	t.Cleanup(func() {
		playOAuthTokenUrl = previousTokenUrl
		playClientId = previousClientId
		playClientSecret = previousClientSecret
		playRefreshToken = previousRefreshToken
	})
	return self
}

func (self *playTokenCacheTestEndpoint) setFailureStatus(status int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failureStatus = status
}

func (self *playTokenCacheTestEndpoint) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

// A token serves until playTokenRefreshMargin (5 minutes) before it expires,
// and is replaced then. A replacement that fails leaves the token serving
// until it expires; past its expiry the failure is the call's, transient for
// a 5xx, and the next fetch that succeeds serves again.
func TestPlayTokenCacheRefreshesBeforeExpiry(t *testing.T) {
	ctx := context.Background()
	endpoint := newPlayTokenCacheTestEndpoint(t, nil)
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	now := start
	cache := &playTokenCache{
		clock: func() time.Time { return now },
	}
	authorization := func() string {
		value, err := cache.authorization(ctx)
		if err != nil {
			t.Fatalf("at %s: %v, want a token", now.Sub(start), err)
		}
		return value
	}

	connect.AssertEqual(t, authorization(), "Bearer access-1")
	now = start.Add(54*time.Minute + 59*time.Second)
	connect.AssertEqual(t, authorization(), "Bearer access-1")
	connect.AssertEqual(t, endpoint.requestCount(), 1)

	// within the margin: replaced
	now = start.Add(55 * time.Minute)
	connect.AssertEqual(t, authorization(), "Bearer access-2")
	connect.AssertEqual(t, endpoint.requestCount(), 2)

	// a failed replacement leaves the unexpired token serving
	endpoint.setFailureStatus(http.StatusServiceUnavailable)
	now = start.Add(55*time.Minute + 56*time.Minute)
	connect.AssertEqual(t, authorization(), "Bearer access-2")
	connect.AssertEqual(t, endpoint.requestCount(), 3)

	// expired, and the endpoint still failing: the call's failure
	now = start.Add(55*time.Minute + time.Hour)
	_, err := cache.authorization(ctx)
	var authErr *playApiAuthError
	if !errors.As(err, &authErr) || !authErr.transient {
		t.Fatalf("expired with the endpoint failing: %v, want a transient authorization failure", err)
	}

	endpoint.setFailureStatus(0)
	connect.AssertEqual(t, authorization(), "Bearer access-5")
	connect.AssertEqual(t, endpoint.requestCount(), 5)
}

// A token the API refused is dropped, so the next call fetches another; a
// refusal of a token no longer cached drops nothing.
func TestPlayTokenCacheDropsARefusedToken(t *testing.T) {
	ctx := context.Background()
	endpoint := newPlayTokenCacheTestEndpoint(t, nil)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cache := &playTokenCache{
		clock: func() time.Time { return now },
	}

	first, err := cache.authorization(ctx)
	connect.AssertEqual(t, err, nil)
	cache.refused(first)
	second, err := cache.authorization(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, second, "Bearer access-2")

	cache.refused(first)
	third, err := cache.authorization(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, third, second)
	connect.AssertEqual(t, endpoint.requestCount(), 2)
}

// Callers that find no fresh token while a fetch is in flight wait for it and
// share its token: eight concurrent callers, one token request.
func TestPlayTokenCacheFetchesOnceForConcurrentCallers(t *testing.T) {
	ctx := context.Background()
	hold := make(chan struct{})
	endpoint := newPlayTokenCacheTestEndpoint(t, hold)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cache := &playTokenCache{
		clock: func() time.Time { return now },
	}

	callers := 8
	results := make(chan string, callers)
	var started sync.WaitGroup
	started.Add(callers)
	for range callers {
		go func() {
			started.Done()
			value, err := cache.authorization(ctx)
			if err != nil {
				value = err.Error()
			}
			results <- value
		}()
	}
	started.Wait()
	close(hold)
	for range callers {
		connect.AssertEqual(t, <-results, "Bearer access-1")
	}
	connect.AssertEqual(t, endpoint.requestCount(), 1)
}
