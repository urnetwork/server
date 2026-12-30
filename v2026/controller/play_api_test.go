package controller

// The Play API client (play_api.go) against a fake OAuth token endpoint and a
// fake Android Publisher API, both served over HTTP, through the reconciler's
// store call (payment_reconcile_retry.go) on a run built without the
// database. The waits are recorded, never slept. Every token and purchase is
// synthetic.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const playApiTestPackageName = "network.ur.playapitest"

// A fake OAuth token endpoint: the first failures requests are answered with
// failureStatus, and every later one with a new access token, "access-<n>"
// for the n-th request.
type playApiTestTokenServer struct {
	failures      int
	failureStatus int

	stateLock sync.Mutex
	requests  int
	server    *httptest.Server
}

func newPlayApiTestTokenServer(t testing.TB, failures int, failureStatus int) *playApiTestTokenServer {
	self := &playApiTestTokenServer{
		failures:      failures,
		failureStatus: failureStatus,
	}
	self.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		self.stateLock.Lock()
		self.requests += 1
		n := self.requests
		self.stateLock.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if r.ParseForm() != nil ||
			r.PostForm.Get("grant_type") != "refresh_token" ||
			r.PostForm.Get("client_id") != "play-api-test-client" ||
			r.PostForm.Get("client_secret") != "play-api-test-secret" ||
			r.PostForm.Get("refresh_token") != "play-api-test-refresh" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request"})
			return
		}
		if n <= self.failures {
			w.WriteHeader(self.failureStatus)
			json.NewEncoder(w).Encode(map[string]any{"error": "synthetic failure"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("access-%d", n),
			"token_type":   "Bearer",
			"expires_in":   3599,
			"scope":        "https://www.googleapis.com/auth/androidpublisher",
		})
	}))
	t.Cleanup(self.server.Close)
	return self
}

func (self *playApiTestTokenServer) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

// A fake Android Publisher API serving purchases.subscriptionsv2.get. A read
// is answered as Google answers it: a 401 without credentials or with a
// refused token, the purchase otherwise. It counts the reads, those without
// credentials, and the connections opened to it.
type playApiTestApi struct {
	stateLock       sync.Mutex
	reads           int
	unauthenticated int
	refusedTokens   map[string]bool
	newConnections  int
	server          *httptest.Server
}

func newPlayApiTestApi(t testing.TB) *playApiTestApi {
	self := &playApiTestApi{
		refusedTokens: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(
		fmt.Sprintf("GET /androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/{token}", playApiTestPackageName),
		func(w http.ResponseWriter, r *http.Request) {
			authorization := r.Header.Get("Authorization")
			self.stateLock.Lock()
			self.reads += 1
			refused := self.refusedTokens[authorization]
			if authorization == "" {
				self.unauthenticated += 1
			}
			self.stateLock.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if authorization == "" || refused || !strings.HasPrefix(authorization, "Bearer access-") {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"code":    401,
					"message": "Request is missing required authentication credential.",
					"status":  "UNAUTHENTICATED",
				}})
				return
			}
			now := time.Now()
			json.NewEncoder(w).Encode(playTestSubscription(server.NewId(), "supporter_monthly", now.Add(-time.Hour), now.Add(24*time.Hour)))
		},
	)
	self.server = httptest.NewUnstartedServer(mux)
	self.server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			self.stateLock.Lock()
			self.newConnections += 1
			self.stateLock.Unlock()
		}
	}
	self.server.Start()
	t.Cleanup(self.server.Close)
	return self
}

func (self *playApiTestApi) refuse(authorization string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusedTokens[authorization] = true
}

func (self *playApiTestApi) counts() (reads int, unauthenticated int, newConnections int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.reads, self.unauthenticated, self.newConnections
}

// Points the Play API client at the fakes, with synthetic credentials, for
// the test.
func playApiTestUse(t testing.TB, tokenServer *playApiTestTokenServer, api *playApiTestApi) {
	previousTokenUrl := playOAuthTokenUrl
	previousBaseUrl := playPublisherApiBaseUrl
	previousClientId := playClientId
	previousClientSecret := playClientSecret
	previousRefreshToken := playRefreshToken
	playOAuthTokenUrl = tokenServer.server.URL + "/o/oauth2/token"
	playPublisherApiBaseUrl = api.server.URL
	playClientId = func() string { return "play-api-test-client" }
	playClientSecret = func() string { return "play-api-test-secret" }
	playRefreshToken = func() string { return "play-api-test-refresh" }
	t.Cleanup(func() {
		playOAuthTokenUrl = previousTokenUrl
		playPublisherApiBaseUrl = previousBaseUrl
		playClientId = previousClientId
		playClientSecret = previousClientSecret
		playRefreshToken = previousRefreshToken
	})
}

// One purchase read of the reconciler: a store call of the run, spent first.
func playApiTestRead(run *paymentReconcileRun, purchaseToken string) (*PlaySubscription, error) {
	store := model.SubscriptionMarketGoogle
	if !run.spend(store) {
		return nil, errors.New("the leg's budget is spent")
	}
	return paymentReconcileStoreCall(run, store, func() (*PlaySubscription, error) {
		return playGetSubscription(run.clientSession.Ctx, playApiTestPackageName, purchaseToken)
	})
}

// The reported shape (warp's PaymentReconcileStoreErrors for google, 17 failing
// runs a day): Google's token endpoint fails one request with a 503, and the
// API answers a read sent without credentials with a 401. Three purchase
// reads of a run:
//   - none fails: the read whose token fetch failed is not sent, and its one
//     retry fetches a token and reads;
//   - the token endpoint sees two requests in all, the failed one and one
//     more, not one per read;
//   - the API sees no read without credentials, and one connection for all
//     three reads.
//
// Before, every read fetched its own token and opened its own connection,
// and the read whose token fetch failed went out with no credentials: a 401,
// never retried, so the run counted a store error.
func TestPlayApiReadsShareOneTokenAndOneConnection(t *testing.T) {
	tokenServer := newPlayApiTestTokenServer(t, 1, http.StatusServiceUnavailable)
	api := newPlayApiTestApi(t)
	playApiTestUse(t, tokenServer, api)
	waits := []time.Duration{}
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), model.SubscriptionMarketGoogle, 10, &waits)

	for _, purchaseToken := range []string{"purchase-a", "purchase-b", "purchase-c"} {
		sub, err := playApiTestRead(run, purchaseToken)
		if err != nil {
			t.Errorf("%s: %v, want the purchase", purchaseToken, err)
			continue
		}
		connect.AssertEqual(t, sub.SubscriptionState, "SUBSCRIPTION_STATE_ACTIVE")
	}
	reads, unauthenticated, newConnections := api.counts()
	if unauthenticated != 0 {
		t.Errorf("the API got %d reads without credentials, want none", unauthenticated)
	}
	if tokenServer.requestCount() != 2 {
		t.Errorf("the token endpoint got %d requests for 3 reads, want 2 (the failed one and one token for all)", tokenServer.requestCount())
	}
	if newConnections != 1 {
		t.Errorf("3 reads opened %d connections to the API, want 1", newConnections)
	}
	connect.AssertEqual(t, reads, 3)
	connect.AssertEqual(t, len(waits), 1)
}

// A read with no token is never sent: when the token endpoint fails every
// request with a 503, the API sees no read, and the call fails after its one
// retry with an error the reconciler counts as transient. A 400 from the
// token endpoint (a wrong or revoked credential) is not transient: one token
// request, no retry, and still no read without credentials.
func TestPlayApiNeverSendsAReadWithoutCredentials(t *testing.T) {
	for _, c := range []struct {
		status        int
		tokenRequests int
		waits         int
	}{
		{status: http.StatusServiceUnavailable, tokenRequests: 2, waits: 1},
		{status: http.StatusBadRequest, tokenRequests: 1, waits: 0},
	} {
		tokenServer := newPlayApiTestTokenServer(t, 100, c.status)
		api := newPlayApiTestApi(t)
		playApiTestUse(t, tokenServer, api)
		waits := []time.Duration{}
		run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), model.SubscriptionMarketGoogle, 10, &waits)

		_, err := playApiTestRead(run, "purchase-a")
		if err == nil {
			t.Errorf("token endpoint %d: the read succeeded, want its failure", c.status)
		}
		reads, unauthenticated, _ := api.counts()
		if reads != 0 || unauthenticated != 0 {
			t.Errorf("token endpoint %d: the API got %d reads (%d without credentials), want none", c.status, reads, unauthenticated)
		}
		if tokenServer.requestCount() != c.tokenRequests || len(waits) != c.waits {
			t.Errorf("token endpoint %d: %d token requests and %d waits, want %d and %d", c.status, tokenServer.requestCount(), len(waits), c.tokenRequests, c.waits)
		}
		if retryable := paymentReconcileRetryable(model.SubscriptionMarketGoogle, err); retryable != (c.status == http.StatusServiceUnavailable) {
			t.Errorf("token endpoint %d: the read's error retryable %t", c.status, retryable)
		}
		var statusErr *server.HttpStatusError
		if errors.As(err, &statusErr) {
			t.Errorf("token endpoint %d: the read's error reads as the API's answer %d", c.status, statusErr.StatusCode)
		}
	}
}

// A token the API refuses (a 401 with credentials) is dropped: the call's one
// retry fetches a fresh token and reads, and later reads use the fresh one.
func TestPlayApiRefusedTokenIsFetchedAgain(t *testing.T) {
	tokenServer := newPlayApiTestTokenServer(t, 0, 0)
	api := newPlayApiTestApi(t)
	playApiTestUse(t, tokenServer, api)
	api.refuse("Bearer access-1")
	waits := []time.Duration{}
	run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), model.SubscriptionMarketGoogle, 10, &waits)

	for _, purchaseToken := range []string{"purchase-a", "purchase-b"} {
		if _, err := playApiTestRead(run, purchaseToken); err != nil {
			t.Errorf("%s: %v, want the purchase", purchaseToken, err)
		}
	}
	reads, _, _ := api.counts()
	connect.AssertEqual(t, reads, 3)
	connect.AssertEqual(t, tokenServer.requestCount(), 2)
	connect.AssertEqual(t, len(waits), 1)
}

// A store call's transport failure is transient when nothing reached the
// store (the name did not resolve, the connection was not made, the TLS
// handshake timed out), whatever the call, and when a GET's connection was
// reset or closed before its answer. A POST's reset is not, and neither is an
// error that is not the HTTP client's (a database's dial failure).
func TestPaymentReconcileRetryableTransportErrors(t *testing.T) {
	apiUrl := "https://androidpublisher.googleapis.com"
	dnsErr := &net.DNSError{Err: "i/o timeout", Name: "androidpublisher.googleapis.com", IsTimeout: true}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	resetErr := &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	handshakeErr := playApiTestHandshakeTimeout(t)
	for _, c := range []struct {
		name      string
		err       error
		retryable bool
	}{
		{name: "get dns", err: &url.Error{Op: "Get", URL: apiUrl, Err: dnsErr}, retryable: true},
		{name: "post dns", err: &url.Error{Op: "Post", URL: apiUrl, Err: dnsErr}, retryable: true},
		{name: "get dial", err: &url.Error{Op: "Get", URL: apiUrl, Err: dialErr}, retryable: true},
		{name: "post dial", err: &url.Error{Op: "Post", URL: apiUrl, Err: dialErr}, retryable: true},
		{name: "get tls handshake timeout", err: handshakeErr, retryable: true},
		{name: "post tls handshake timeout", err: &url.Error{Op: "Post", URL: apiUrl, Err: handshakeErr.Err}, retryable: true},
		{name: "get reset", err: &url.Error{Op: "Get", URL: apiUrl, Err: resetErr}, retryable: true},
		{name: "get eof", err: &url.Error{Op: "Get", URL: apiUrl, Err: io.EOF}, retryable: true},
		{name: "get wrapped reset", err: fmt.Errorf("get Google Play subscription: %w", &url.Error{Op: "Get", URL: apiUrl, Err: resetErr}), retryable: true},
		{name: "post reset", err: &url.Error{Op: "Post", URL: apiUrl, Err: resetErr}, retryable: false},
		{name: "get timeout awaiting the answer", err: &url.Error{Op: "Get", URL: apiUrl, Err: context.DeadlineExceeded}, retryable: false},
		{name: "database dial", err: fmt.Errorf("failed to connect: %w", dialErr), retryable: false},
		{name: "text only", err: errors.New("dial tcp: lookup api.stripe.com: i/o timeout"), retryable: false},
	} {
		for _, store := range []string{model.SubscriptionMarketGoogle, model.SubscriptionMarketApple, model.SubscriptionMarketStripe} {
			if got := paymentReconcileRetryable(store, c.err); got != c.retryable {
				t.Errorf("%s %s (%v): retryable %t, want %t", store, c.name, c.err, got, c.retryable)
			}
		}
	}
}

// A real TLS handshake timeout of net/http, whose error has no exported type:
// a TLS GET to a listener that accepts and never answers.
func playApiTestHandshakeTimeout(t testing.TB) *url.Error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		// held open and never answered, then closed with the listener
		if conn, err := listener.Accept(); err == nil {
			accepted <- conn
		}
		close(accepted)
	}()
	t.Cleanup(func() {
		listener.Close()
		for conn := range accepted {
			conn.Close()
		}
	})
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			TLSHandshakeTimeout: 50 * time.Millisecond,
		},
	}
	_, err = client.Get("https://" + listener.Addr().String() + "/")
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || !strings.Contains(err.Error(), "TLS handshake timeout") {
		t.Fatalf("got %v, want a TLS handshake timeout", err)
	}
	return urlErr
}
