package session

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
)

// A key set url whose answers a test paces: request n waits until the test
// takes its arrival and then releases it, and is answered by answer(n). The
// validator fetches one request at a time, so once the test has taken the
// arrival of request n+1, the validator has acted on answer n.
type jwkTestServer struct {
	server   *httptest.Server
	answer   func(n int) (status int, cacheControl string, body []byte)
	arrivals chan int
	release  chan struct{}
	done     chan struct{}
}

func newJwkTestServer(t *testing.T, answer func(n int) (int, string, []byte)) *jwkTestServer {
	self := &jwkTestServer{
		answer:   answer,
		arrivals: make(chan int),
		release:  make(chan struct{}),
		done:     make(chan struct{}),
	}
	var count atomic.Int64
	self.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(count.Add(1))
		select {
		case self.arrivals <- n:
		case <-self.done:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case <-self.release:
		case <-self.done:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		status, cacheControl, body := self.answer(n)
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}))
	// the handlers end before the server closes
	t.Cleanup(self.server.Close)
	t.Cleanup(func() { close(self.done) })
	return self
}

// Takes the arrival of request n. A validator that never makes it fails the
// test instead of hanging it.
func (self *jwkTestServer) arrive(t *testing.T, n int) {
	t.Helper()
	select {
	case arrived := <-self.arrivals:
		if arrived != n {
			t.Fatalf("request %d arrived, want %d", arrived, n)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("request %d never arrived", n)
	}
}

func (self *jwkTestServer) answerOne() {
	self.release <- struct{}{}
}

func (self *jwkTestServer) url() string {
	return self.server.URL + "/oauth2/v3/certs"
}

func jwkTestKeySetBytes(t *testing.T, key any) []byte {
	t.Helper()
	keySetBytes, err := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{{Key: key, KeyID: "synthetic", Algorithm: "RS256", Use: "sig"}},
	})
	connect.AssertEqual(t, err, nil)
	return keySetBytes
}

// Settings that fetch again at once after each answer.
func jwkTestSettings() *JwkValidatorSettings {
	settings := DefaultJwkValidatorSettings()
	settings.RefreshTimeout = time.Millisecond
	settings.RetryTimeout = time.Millisecond
	return settings
}

func jwkTestAssertKey(t *testing.T, keys []any, key *rsa.PrivateKey) {
	t.Helper()
	if len(keys) != 1 {
		t.Fatalf("%d keys, want the one served", len(keys))
	}
	publicKey, ok := keys[0].(*rsa.PublicKey)
	if !ok || !publicKey.Equal(&key.PublicKey) {
		t.Fatalf("the key held is not the one served")
	}
}

// A refresh answered with an error status keeps the key set held, whatever its
// body parses to. Before, the status was never read: an error answer with a
// JSON body (`{"keys": []}`) replaced the provider's keys with none, and every
// sign-in with the provider failed until a later fetch.
func TestJwkValidatorKeepsItsKeySetWhenARefreshAnswersAnError(t *testing.T) {
	key := testingSsoKey(t)
	keySetBytes := jwkTestKeySetBytes(t, &key.PublicKey)
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		keySetServer := newJwkTestServer(t, func(n int) (int, string, []byte) {
			if n == 1 {
				return http.StatusOK, "no-store", keySetBytes
			}
			return status, "", []byte(`{"keys": []}`)
		})
		ctx, cancel := context.WithCancel(context.Background())
		validator := NewJwkValidatorWithSettings(ctx, "synthetic", keySetServer.url(), jwkTestSettings())

		keySetServer.arrive(t, 1)
		keySetServer.answerOne()
		keySetServer.arrive(t, 2)
		jwkTestAssertKey(t, validator.Keys(), key)
		keySetServer.answerOne()
		// answer 2 was taken
		keySetServer.arrive(t, 3)
		jwkTestAssertKey(t, validator.Keys(), key)
		cancel()
	}
}

// A refresh answered with a key set that verifies nothing (no keys, or a key
// that is not a public key) keeps the key set held. Before, any set that
// parsed replaced the held one.
func TestJwkValidatorKeepsItsKeySetWhenARefreshAnswersNoUsableKey(t *testing.T) {
	key := testingSsoKey(t)
	keySetBytes := jwkTestKeySetBytes(t, &key.PublicKey)
	for _, unusable := range [][]byte{
		[]byte(`{"keys": []}`),
		jwkTestKeySetBytes(t, testingSsoKey(t)),
	} {
		keySetServer := newJwkTestServer(t, func(n int) (int, string, []byte) {
			if n == 1 {
				return http.StatusOK, "no-store", keySetBytes
			}
			return http.StatusOK, "no-store", unusable
		})
		ctx, cancel := context.WithCancel(context.Background())
		validator := NewJwkValidatorWithSettings(ctx, "synthetic", keySetServer.url(), jwkTestSettings())

		keySetServer.arrive(t, 1)
		keySetServer.answerOne()
		keySetServer.arrive(t, 2)
		jwkTestAssertKey(t, validator.Keys(), key)
		keySetServer.answerOne()
		keySetServer.arrive(t, 3)
		jwkTestAssertKey(t, validator.Keys(), key)
		cancel()
	}
}

// A key set that no fetch has replaced for MaxAge is dropped: Keys answers none,
// so every token fails verification, and each refusal is counted. A fetch that
// succeeds again restores the keys. Before, a failing fetch kept the last set
// with no limit, so a key the provider had withdrawn stayed trusted for as long
// as the key set url stayed unreachable.
func TestJwkValidatorDropsItsKeySetPastMaxAge(t *testing.T) {
	key := testingSsoKey(t)
	keySetBytes := jwkTestKeySetBytes(t, &key.PublicKey)
	var failing atomic.Bool
	keySetServer := newJwkTestServer(t, func(n int) (int, string, []byte) {
		if failing.Load() {
			return http.StatusServiceUnavailable, "", nil
		}
		return http.StatusOK, "no-store", keySetBytes
	})
	var nowUnixMilli atomic.Int64
	nowUnixMilli.Store(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli())
	now := func() time.Time {
		return time.UnixMilli(nowUnixMilli.Load())
	}
	advance := func(d time.Duration) {
		nowUnixMilli.Add(d.Milliseconds())
	}
	settings := jwkTestSettings()
	settings.MaxAge = 24 * time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	name := "synthetic-max-age"
	validator := newJwkValidator(ctx, name, keySetServer.url(), settings, now)
	refusals := func() float64 {
		return testutil.ToFloat64(ssoJwkRefusalCounter.WithLabelValues(name, ssoJwkRefusalStale))
	}

	keySetServer.arrive(t, 1)
	keySetServer.answerOne()
	keySetServer.arrive(t, 2)
	failing.Store(true)
	keySetServer.answerOne()
	// answer 2 failed and kept the set
	keySetServer.arrive(t, 3)

	advance(24*time.Hour - time.Second)
	jwkTestAssertKey(t, validator.Keys(), key)
	connect.AssertEqual(t, refusals(), float64(0))

	advance(2 * time.Second)
	connect.AssertEqual(t, len(validator.Keys()), 0)
	connect.AssertEqual(t, len(validator.Keys()), 0)
	connect.AssertEqual(t, refusals(), float64(2))

	// a fetch that succeeds restores the keys
	failing.Store(false)
	keySetServer.answerOne()
	keySetServer.arrive(t, 4)
	jwkTestAssertKey(t, validator.Keys(), key)
	connect.AssertEqual(t, refusals(), float64(2))
}

// The refresh wait is capped by RefreshMaxTimeout whatever the answer's
// `Cache-Control` says, so a provider that caches its set for a day (as
// Microsoft does) is fetched again well inside MaxAge.
func TestJwkValidatorRefetchesWithinRefreshMaxTimeout(t *testing.T) {
	key := testingSsoKey(t)
	keySetBytes := jwkTestKeySetBytes(t, &key.PublicKey)
	keySetServer := newJwkTestServer(t, func(n int) (int, string, []byte) {
		return http.StatusOK, "public, max-age=86400", keySetBytes
	})
	settings := jwkTestSettings()
	settings.RefreshMaxTimeout = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	validator := NewJwkValidatorWithSettings(ctx, "synthetic", keySetServer.url(), settings)

	keySetServer.arrive(t, 1)
	keySetServer.answerOne()
	keySetServer.arrive(t, 2)
	jwkTestAssertKey(t, validator.Keys(), key)
}

// Before the first key set is fetched, Keys waits FirstKeySetTimeout and then
// answers none, counted. Before, it waited for the first set with no limit, so
// a sign-in held its request for as long as the provider was unreachable.
func TestJwkValidatorAnswersNoKeysWhenNoKeySetLoads(t *testing.T) {
	keySetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer keySetServer.Close()
	settings := jwkTestSettings()
	settings.RetryTimeout = time.Hour
	settings.FirstKeySetTimeout = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	name := "synthetic-unloaded"
	validator := NewJwkValidatorWithSettings(ctx, name, keySetServer.URL, settings)

	keys := make(chan []any, 1)
	go func() {
		keys <- validator.Keys()
	}()
	select {
	case k := <-keys:
		connect.AssertEqual(t, len(k), 0)
	case <-time.After(30 * time.Second):
		t.Fatal("Keys waited for a key set that never loads")
	}
	connect.AssertEqual(t, testutil.ToFloat64(ssoJwkRefusalCounter.WithLabelValues(name, ssoJwkRefusalUnloaded)), float64(1))
}
