package controller

// The Google Play Developer API's client, which every Play path shares.
//
// Until 2026-12-11 every Play API call fetched a new OAuth access token from
// Google, went out through a new HTTP client (a new TCP and TLS connection to
// the token endpoint and another to the API), and, when the token fetch
// failed, went out with no credentials at all, which the API answered with a
// 401 ("Request is missing required authentication credential") that no
// caller retried. A reconciler pass of about a thousand purchase reads made
// about two thousand TLS handshakes and a thousand token requests, so nearly
// every pass carried a failure of its own making: a TLS handshake timeout, a
// reset, a 401 (warp's PaymentReconcileStoreErrors counted them as failing
// runs).
//
// Now:
//   - every call goes out through one client (playApiHttpClient), which keeps
//     its connections to the API and reuses them;
//   - the access token is cached (playTokens) until playTokenRefreshMargin
//     before it expires, and fetched by one caller at a time: callers that
//     find no fresh token wait for the fetch in flight and share its token;
//   - a call with no token is never sent: it fails with a *playApiAuthError,
//     which the reconciler retries once when the token endpoint failed on the
//     way or answered a 5xx (payment_reconcile_retry.go). A 4xx (a wrong or
//     revoked credential) is not transient;
//   - a 401 answer drops the cached token it was sent with, so the next call
//     fetches a fresh one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Google's OAuth token endpoint, which trades the refresh token for an access
// token. Replaceable only by tests, which stand up a fake.
var playOAuthTokenUrl = "https://accounts.google.com/o/oauth2/token"

// How long before its expiry a cached access token is replaced. Google's
// access tokens live an hour, so a token serves about 55 minutes.
const playTokenRefreshMargin = 5 * time.Minute

// The client of every Play API call. It keeps idle connections to the API
// between calls, so a pass of reads makes one connection, not one per read.
var playApiHttpClient = newPlayApiHttpClient()

func newPlayApiHttpClient() *http.Client {
	dialer := server.NewDialer(server.DefaultHttpConnectTimeout)
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: server.DefaultHttpTlsTimeout,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout: server.DefaultHttpTimeout,
	}
}

// The Authorization header of a Play API call: the cached access token
// (playTokens). Replaceable only by tests, which stand up a fake API.
var playAuthorizationFunc = func(ctx context.Context) (string, error) {
	return playTokens.authorization(ctx)
}

var playTokens = &playTokenCache{
	clock: server.NowUtc,
}

// The Play API's access token, cached for the token endpoint and the client
// it came from. stateLock is held across a fetch, so one caller fetches at a
// time and the others wait for its token.
type playTokenCache struct {
	clock func() time.Time

	stateLock sync.Mutex
	tokenUrl  string
	clientId  string
	// "Bearer <access token>", or empty
	bearer string
	expiry time.Time
}

// The Authorization header value of a Play API call: the cached token while
// it is fresh, otherwise a new one from the token endpoint. A failed fetch is
// a *playApiAuthError, unless the cached token has not expired yet: it serves
// until it does.
func (self *playTokenCache) authorization(ctx context.Context) (string, error) {
	tokenUrl := playOAuthTokenUrl
	clientId := playClientId()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.tokenUrl != tokenUrl || self.clientId != clientId {
		self.tokenUrl = tokenUrl
		self.clientId = clientId
		self.bearer = ""
		self.expiry = time.Time{}
	}
	now := self.clock()
	if self.bearer != "" && now.Before(self.expiry.Add(-playTokenRefreshMargin)) {
		return self.bearer, nil
	}
	authorization, expiresIn, err := playFetchToken(ctx, tokenUrl, clientId)
	if err != nil {
		if self.bearer != "" && now.Before(self.expiry) {
			return self.bearer, nil
		}
		return "", newPlayAuthError(err)
	}
	self.bearer = authorization
	self.expiry = now.Add(expiresIn)
	return authorization, nil
}

// Drops the cached token when it is authorization, which the API refused, so
// the next call fetches a fresh one.
func (self *playTokenCache) refused(authorization string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if authorization != "" && self.bearer == authorization {
		self.bearer = ""
		self.expiry = time.Time{}
	}
}

type playTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	// seconds
	ExpiresIn int64 `json:"expires_in"`
}

// Trades the refresh token for an access token at tokenUrl: the Authorization
// header value and how long it lives. A token with no lifetime is used once.
// https://developers.google.com/android-publisher/authorization
func playFetchToken(ctx context.Context, tokenUrl string, clientId string) (string, time.Duration, error) {
	form := url.Values{}
	form.Add("grant_type", "refresh_token")
	form.Add("client_id", clientId)
	form.Add("client_secret", playClientSecret())
	form.Add("refresh_token", playRefreshToken())

	result, err := server.HttpPostForm(
		ctx,
		tokenUrl,
		form,
		server.NoCustomHeaders,
		server.HttpResponseRequireStatusOk(server.ResponseJsonObject[*playTokenResponse]),
	)
	if err != nil {
		return "", 0, err
	}
	if result == nil || !strings.EqualFold(result.TokenType, "Bearer") || result.AccessToken == "" {
		return "", 0, errors.New("the token endpoint answered with no bearer token")
	}
	return "Bearer " + result.AccessToken, max(time.Duration(result.ExpiresIn)*time.Second, 0), nil
}

// A Play API call that was not sent, because no access token could be had.
// transient when the token endpoint failed on the way or answered a 5xx: the
// call's one retry may find it answering (paymentReconcileRetryable). It does
// not unwrap to the token endpoint's answer, so a caller that reads the API's
// status (a 410 gone) never reads the token endpoint's for it.
type playApiAuthError struct {
	cause     error
	transient bool
}

func newPlayAuthError(cause error) *playApiAuthError {
	transient := false
	var statusErr *server.HttpStatusError
	var urlErr *url.Error
	if errors.As(cause, &statusErr) {
		transient = http.StatusInternalServerError <= statusErr.StatusCode && statusErr.StatusCode <= 599
	} else if errors.As(cause, &urlErr) {
		transient = true
	}
	return &playApiAuthError{
		cause:     cause,
		transient: transient,
	}
}

func (self *playApiAuthError) Error() string {
	return fmt.Sprintf("play api authorization failed, the call was not sent: %s", self.cause)
}

// One Play API GET of apiUrl through the shared client with the cached token,
// its answer required to be a 2xx (else a *server.HttpStatusError). A call
// with no token is never sent: it fails with a *playApiAuthError. A 401 answer
// drops the token it was sent with.
func playApiGet[R any](ctx context.Context, apiUrl string, responseCallback server.ResponseCallback[R]) (R, error) {
	var empty R
	authorization, err := playAuthorizationFunc(ctx)
	if err != nil {
		return empty, err
	}
	result, err := server.HttpGetWithClient(
		ctx,
		playApiHttpClient,
		apiUrl,
		func(header http.Header) {
			header.Set("Authorization", authorization)
		},
		server.HttpResponseRequireStatusOk(responseCallback),
	)
	playApiRefused(authorization, err)
	return result, err
}

// One Play API POST of requestBody as JSON, as playApiGet.
func playApiPost[R any](ctx context.Context, apiUrl string, requestBody any, responseCallback server.ResponseCallback[R]) (R, error) {
	var empty R
	authorization, err := playAuthorizationFunc(ctx)
	if err != nil {
		return empty, err
	}
	result, err := server.HttpPostWithClient(
		ctx,
		playApiHttpClient,
		apiUrl,
		requestBody,
		func(header http.Header) {
			header.Set("Authorization", authorization)
		},
		server.HttpResponseRequireStatusOk(responseCallback),
	)
	playApiRefused(authorization, err)
	return result, err
}

func playApiRefused(authorization string, err error) {
	var statusErr *server.HttpStatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
		playTokens.refused(authorization)
	}
}

// The raw body of a Play API answer.
func playApiRawBody(response *http.Response, responseBodyBytes []byte) ([]byte, error) {
	return responseBodyBytes, nil
}

// The URL of one subscription purchase (purchases.subscriptionsv2) of
// packageName. The package name and the token are escaped into the path.
func playSubscriptionUrl(packageName string, purchaseToken string) string {
	return fmt.Sprintf(
		"%s/androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/%s",
		playPublisherApiBaseUrl,
		url.PathEscape(packageName),
		url.PathEscape(purchaseToken),
	)
}

// Reads one subscription purchase (purchases.subscriptionsv2.get) of
// packageName.
func playGetSubscription(ctx context.Context, packageName string, purchaseToken string) (*PlaySubscription, error) {
	return playApiGet(
		ctx,
		playSubscriptionUrl(packageName, purchaseToken),
		server.ResponseJsonObject[*PlaySubscription],
	)
}
