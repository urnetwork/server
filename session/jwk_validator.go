package session

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/pquerna/cachecontrol"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// Tunables of a JwkValidator.
type JwkValidatorSettings struct {
	// How long a fetched key set is kept before the next fetch when its
	// response sets no `Cache-Control` expiry, or one already past.
	RefreshTimeout time.Duration
	// The wait before a failed fetch is tried again.
	RetryTimeout time.Duration
}

func DefaultJwkValidatorSettings() *JwkValidatorSettings {
	return &JwkValidatorSettings{
		RefreshTimeout: 30 * time.Minute,
		RetryTimeout:   5 * time.Second,
	}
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

// actively refreshed based on the `Cache-Control` of the JWK response
type JwkValidator struct {
	ctx      context.Context
	cancel   context.CancelFunc
	name     string
	jwkUrl   string
	settings *JwkValidatorSettings

	stateLock  *sync.Mutex
	keySetCond *sync.Cond
	keySet     *jose.JSONWebKeySet
}

func NewJwkValidator(ctx context.Context, name string, jwkUrl string) *JwkValidator {
	return NewJwkValidatorWithSettings(ctx, name, jwkUrl, DefaultJwkValidatorSettings())
}

func NewJwkValidatorWithSettings(ctx context.Context, name string, jwkUrl string, settings *JwkValidatorSettings) *JwkValidator {
	cancelCtx, cancel := context.WithCancel(ctx)

	stateLock := &sync.Mutex{}
	keySetCond := sync.NewCond(stateLock)
	validator := &JwkValidator{
		ctx:        cancelCtx,
		cancel:     cancel,
		name:       name,
		jwkUrl:     jwkUrl,
		settings:   settings,
		stateLock:  stateLock,
		keySetCond: keySetCond,
		keySet:     nil,
	}
	go server.HandleError(validator.refresh, cancel)
	return validator
}

// type https://pkg.go.dev/crypto/rsa#PrivateKey.Public
func (self *JwkValidator) Keys() []any {
	// RsaPublicKeys iterate Keys in JSONWebKeySet
	// key.Key

	select {
	case <-self.ctx.Done():
		return []any{}
	default:
	}

	keySet := func() *jose.JSONWebKeySet {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		for self.keySet == nil {
			self.keySetCond.Wait()
		}
		return self.keySet
	}()

	var keys []any
	for _, key := range keySet.Keys {
		keys = append(keys, key.Key)
	}
	return keys
}

func (self *JwkValidator) refresh() {
	defer self.cancel()

	parseKeySet := func() (returnKeySet *jose.JSONWebKeySet, returnExpireTime time.Time, returnErr error) {
		req, err := http.NewRequest(
			"GET",
			self.jwkUrl,
			nil,
		)
		if err != nil {
			returnErr = err
			return
		}

		header := req.Header
		header.Add("Content-Type", "application/json")

		client := server.DefaultHttpClient()

		res, err := client.Do(req)
		if err != nil {
			returnErr = err
			return
		}
		defer res.Body.Close()

		responseBodyBytes, err := io.ReadAll(res.Body)
		if err != nil {
			returnErr = err
			return
		}

		var keySet jose.JSONWebKeySet
		err = json.Unmarshal(responseBodyBytes, &keySet)
		if err != nil {
			returnErr = err
			return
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
			// retry
			timeout = self.settings.RetryTimeout
		} else {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()

				self.keySet = keySet
				self.keySetCond.Broadcast()
			}()
			glog.Infof("[jwk]%s updated\n", self.name)

			timeout = expireTime.Sub(time.Now())
			if timeout <= 0 {
				timeout = self.settings.RefreshTimeout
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
