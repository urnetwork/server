package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/pquerna/cachecontrol"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Tunables of a JwkValidator.
type JwkValidatorSettings struct {
	// How long a fetched key set is kept before the next fetch when its
	// response sets no `Cache-Control` expiry, or one already past.
	RefreshTimeout time.Duration
	// The longest a fetched key set is kept before the next fetch, whatever its
	// `Cache-Control` says (Google's says about 6 hours, Microsoft's a day). It
	// bounds how long a key the provider withdrew stays trusted while the
	// provider answers, and leaves most of MaxAge to retry in when it does not.
	// Non-positive keeps the `Cache-Control` expiry.
	RefreshMaxTimeout time.Duration
	// The wait before a failed fetch is tried again.
	RetryTimeout time.Duration
	// How long after its fetch a key set still verifies while every later
	// fetch fails. Past it the set is dropped and verification fails closed
	// until a fetch succeeds: a provider's withdrawn key must not stay trusted
	// for as long as its key set url stays unreachable. A day rides out a long
	// provider or egress outage (17,000 retries) without refusing sign-ins, and
	// is the refresh interval the providers themselves publish at most.
	// Non-positive keeps a set until the next good fetch.
	MaxAge time.Duration
	// How long Keys waits for the first key set before it answers none. A
	// sign-in that comes before the first fetch succeeds waits this long, then
	// fails, rather than holding its request until the provider answers.
	FirstKeySetTimeout time.Duration
	// The largest key set response read. A provider's set is a few kilobytes.
	MaxKeySetByteCount int64
}

func DefaultJwkValidatorSettings() *JwkValidatorSettings {
	return &JwkValidatorSettings{
		RefreshTimeout:     30 * time.Minute,
		RefreshMaxTimeout:  1 * time.Hour,
		RetryTimeout:       5 * time.Second,
		MaxAge:             24 * time.Hour,
		FirstKeySetTimeout: 15 * time.Second,
		MaxKeySetByteCount: 1024 * 1024,
	}
}

// Fetches of a provider's key set that failed and kept the previous set, by
// provider and reason.
var ssoJwkRefreshFailureCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "session",
	Name:      "sso_jwk_refresh_failures_total",
	Help:      "Fetches of an SSO provider's signing key set that failed and kept the set already held, by provider and reason: request (no response or an unreadable or oversized body), status (a non-2xx answer), parse (not a key set), empty (no keys), key (a key that is not a valid public key).",
}, []string{"provider", "reason"})

// Sign-ins whose SSO token was verified against no keys, by provider and
// reason.
var ssoJwkRefusalCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "session",
	Name:      "sso_jwk_refusals_total",
	Help:      "SSO token verifications that had no provider keys and failed closed, by provider and reason: stale (every fetch failed for MaxAge, a day, so the held keys were dropped), unloaded (no key set was fetched yet within the first wait).",
}, []string{"provider", "reason"})

const (
	ssoJwkRefreshFailureRequest = "request"
	ssoJwkRefreshFailureStatus  = "status"
	ssoJwkRefreshFailureParse   = "parse"
	ssoJwkRefreshFailureEmpty   = "empty"
	ssoJwkRefreshFailureKey     = "key"

	ssoJwkRefusalStale    = "stale"
	ssoJwkRefusalUnloaded = "unloaded"
)

func init() {
	for _, provider := range []string{"google", "apple", "microsoft"} {
		for _, reason := range []string{
			ssoJwkRefreshFailureRequest,
			ssoJwkRefreshFailureStatus,
			ssoJwkRefreshFailureParse,
			ssoJwkRefreshFailureEmpty,
			ssoJwkRefreshFailureKey,
		} {
			ssoJwkRefreshFailureCounter.WithLabelValues(provider, reason)
		}
		for _, reason := range []string{ssoJwkRefusalStale, ssoJwkRefusalUnloaded} {
			ssoJwkRefusalCounter.WithLabelValues(provider, reason)
		}
	}
	prometheus.MustRegister(ssoJwkRefreshFailureCounter, ssoJwkRefusalCounter)
}

// A failed key set fetch, with its reason label.
type jwkRefreshError struct {
	reason string
	err    error
}

func (self *jwkRefreshError) Error() string {
	return self.reason + ": " + self.err.Error()
}

var ssoJwkKeysOverride atomic.Pointer[[]any]

// ssoJwkKeys returns the keys an sso jwt is verified against: the provider's
// live key set, or the keys a test set with Testing_SetSsoJwkKeys.
func ssoJwkKeys(validator func() *JwkValidator) []any {
	if keys := ssoJwkKeysOverride.Load(); keys != nil {
		return *keys
	}
	return validator().Keys()
}

// Testing_SetSsoJwkKeys verifies Google and Apple jwts against keys instead
// of the live key sets, so a test never fetches them. The returned pop
// restores the previous override.
func Testing_SetSsoJwkKeys(keys []any) func() {
	previous := ssoJwkKeysOverride.Swap(&keys)
	return func() {
		ssoJwkKeysOverride.Store(previous)
	}
}

// Holds a provider's signing key set, refreshed by the `Cache-Control` of its
// response and at least every RefreshMaxTimeout. A fetch replaces the set only
// with a 2xx answer that parses to at least one key, each a valid public key:
// any other answer keeps the set held, and is tried again after RetryTimeout.
// A set every fetch has failed to replace for MaxAge is dropped, and Keys then
// answers none until a fetch succeeds. Safe for concurrent use.
type JwkValidator struct {
	ctx      context.Context
	cancel   context.CancelFunc
	name     string
	jwkUrl   string
	settings *JwkValidatorSettings
	now      func() time.Time

	// closed when the first key set is held
	loaded chan struct{}

	stateLock sync.Mutex
	keySet    *jose.JSONWebKeySet
	// when the held set was fetched
	keySetTime time.Time
	// the held set passed MaxAge, and was dropped
	dropped bool
}

func NewJwkValidator(ctx context.Context, name string, jwkUrl string) *JwkValidator {
	return NewJwkValidatorWithSettings(ctx, name, jwkUrl, DefaultJwkValidatorSettings())
}

func NewJwkValidatorWithSettings(ctx context.Context, name string, jwkUrl string, settings *JwkValidatorSettings) *JwkValidator {
	return newJwkValidator(ctx, name, jwkUrl, settings, time.Now)
}

// now is the clock a key set's age is read on.
func newJwkValidator(ctx context.Context, name string, jwkUrl string, settings *JwkValidatorSettings, now func() time.Time) *JwkValidator {
	cancelCtx, cancel := context.WithCancel(ctx)
	validator := &JwkValidator{
		ctx:      cancelCtx,
		cancel:   cancel,
		name:     name,
		jwkUrl:   jwkUrl,
		settings: settings,
		now:      now,
		loaded:   make(chan struct{}),
	}
	go server.HandleError(validator.refresh, cancel)
	return validator
}

// The public keys of the held set (https://pkg.go.dev/crypto/rsa#PublicKey
// and the like), or none: before the first set is fetched (after waiting up
// to FirstKeySetTimeout for it), once the held set is past MaxAge, or after
// the validator ends. No keys verifies no token.
func (self *JwkValidator) Keys() []any {
	select {
	case <-self.ctx.Done():
		return []any{}
	default:
	}

	select {
	case <-self.loaded:
	default:
		select {
		case <-self.loaded:
		case <-self.ctx.Done():
			return []any{}
		case <-time.After(self.settings.FirstKeySetTimeout):
			ssoJwkRefusalCounter.WithLabelValues(self.name, ssoJwkRefusalUnloaded).Inc()
			return []any{}
		}
	}

	keySet, drop := func() (*jose.JSONWebKeySet, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if self.dropped {
			return nil, false
		}
		if 0 < self.settings.MaxAge && self.settings.MaxAge < self.now().Sub(self.keySetTime) {
			self.keySet = &jose.JSONWebKeySet{}
			self.dropped = true
			return nil, true
		}
		return self.keySet, false
	}()
	if keySet == nil {
		if drop {
			glog.Warningf("[jwk]%s key set dropped: no fetch succeeded for %s; sign-ins fail until one does\n", self.name, self.settings.MaxAge)
		}
		ssoJwkRefusalCounter.WithLabelValues(self.name, ssoJwkRefusalStale).Inc()
		return []any{}
	}

	var keys []any
	for _, key := range keySet.Keys {
		keys = append(keys, key.Key)
	}
	return keys
}

func (self *JwkValidator) refresh() {
	defer self.cancel()

	parseKeySet := func() (returnKeySet *jose.JSONWebKeySet, returnExpireTime time.Time, returnErr error) {
		fail := func(reason string, err error) {
			returnErr = &jwkRefreshError{reason: reason, err: err}
		}

		req, err := http.NewRequest(
			"GET",
			self.jwkUrl,
			nil,
		)
		if err != nil {
			fail(ssoJwkRefreshFailureRequest, err)
			return
		}

		header := req.Header
		header.Add("Content-Type", "application/json")

		client := server.DefaultHttpClient()

		res, err := client.Do(req)
		if err != nil {
			fail(ssoJwkRefreshFailureRequest, err)
			return
		}
		defer res.Body.Close()

		// an error answer is never a key set, whatever its body parses to
		if res.StatusCode < 200 || 300 <= res.StatusCode {
			fail(ssoJwkRefreshFailureStatus, fmt.Errorf("status %d", res.StatusCode))
			return
		}

		responseBodyBytes, err := io.ReadAll(io.LimitReader(res.Body, self.settings.MaxKeySetByteCount+1))
		if err != nil {
			fail(ssoJwkRefreshFailureRequest, err)
			return
		}
		if self.settings.MaxKeySetByteCount < int64(len(responseBodyBytes)) {
			fail(ssoJwkRefreshFailureRequest, fmt.Errorf("key set over %d bytes", self.settings.MaxKeySetByteCount))
			return
		}

		var keySet jose.JSONWebKeySet
		err = json.Unmarshal(responseBodyBytes, &keySet)
		if err != nil {
			fail(ssoJwkRefreshFailureParse, err)
			return
		}
		// a set that verifies nothing never replaces one that does
		if len(keySet.Keys) == 0 {
			fail(ssoJwkRefreshFailureEmpty, errors.New("no keys"))
			return
		}
		for _, key := range keySet.Keys {
			if !key.Valid() || !key.IsPublic() {
				fail(ssoJwkRefreshFailureKey, fmt.Errorf("key %q is not a valid public key", key.KeyID))
				return
			}
		}
		returnKeySet = &keySet

		// look at the `Cache-Control` header to find the expiration time
		reasons, expireTime, _ := cachecontrol.CachableResponse(req, res, cachecontrol.Options{})
		if 0 < len(reasons) {
			returnExpireTime = time.Now().Add(self.settings.RefreshTimeout)
		} else {
			returnExpireTime = expireTime
		}

		return
	}

	for {
		select {
		case <-self.ctx.Done():
			return
		default:
		}

		keySet, expireTime, err := parseKeySet()

		var timeout time.Duration
		if err != nil {
			reason := ssoJwkRefreshFailureRequest
			var refreshErr *jwkRefreshError
			if errors.As(err, &refreshErr) {
				reason = refreshErr.reason
			}
			ssoJwkRefreshFailureCounter.WithLabelValues(self.name, reason).Inc()
			glog.Infof("[jwk]%s refresh failed, keeping the key set held: %s\n", self.name, err)
			// retry
			timeout = self.settings.RetryTimeout
		} else {
			first := func() bool {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()

				first := self.keySet == nil
				self.keySet = keySet
				self.keySetTime = self.now()
				self.dropped = false
				return first
			}()
			if first {
				close(self.loaded)
			}
			glog.Infof("[jwk]%s updated\n", self.name)

			timeout = expireTime.Sub(time.Now())
			if timeout <= 0 {
				timeout = self.settings.RefreshTimeout
			}
			if 0 < self.settings.RefreshMaxTimeout {
				timeout = min(timeout, self.settings.RefreshMaxTimeout)
			}
		}
		glog.Infof("[jwk]%s refresh in %.2fh\n", self.name, (float64(timeout) / float64(time.Hour)))
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(timeout):
		}
	}
}
