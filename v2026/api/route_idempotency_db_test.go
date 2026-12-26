package api

// A POST whose answer is lost is sent again: by the connect transport, with
// the same bytes and headers, on another route, or by the caller, as a retry
// of the same operation. The server ran every copy: a resend of
// /network/auth-client minted a second client, of /auth/verify-send mailed a
// second code and voided the first, and of /subscription/redeem-balance-code
// answered that the code it had just redeemed was unknown. With an
// idempotency key, every copy after the first is answered with the first
// copy's answer and runs nothing.
//
// These tests use only the routes and the existing seams (the message sender,
// the test network), so they also run against a server without the key, where
// they fail. The one hook they take from the key's record, a call when a copy
// finds its key held (idempotencyTestHold), is a bridge
// (route_idempotency_bridge_test.go).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The header the URnetwork clients send the key in (router.UrIdempotencyKeyHeader),
// named here so the tests build against a server without it.
const idempotencyTestKeyHeader = "X-UR-Idempotency-Key"

// Serves a keyed POST through the real router.
func (self *routeAccessDbFixture) serveKeyed(ctx context.Context, path string, authorization string, key string, body any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, idempotencyTestRequest(ctx, path, authorization, key, body))
	return w
}

// Builds the same POST for a test that observes the first response write.
func idempotencyTestRequest(ctx context.Context, path string, authorization string, key string, body any) *http.Request {
	bodyBytes, err := json.Marshal(body)
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bodyBytes)).WithContext(ctx)
	r.RemoteAddr = "198.51.100.42:4000"
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if key != "" {
		r.Header.Set(idempotencyTestKeyHeader, key)
	}
	return r
}

func idempotencyTestCount(ctx context.Context, sql string, args ...any) int {
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return count
}

// A message sender that counts its sends. The first send waits for release
// when hold is set; a later send runs onLater.
type idempotencyTestSender struct {
	stateLock sync.Mutex
	sendCount int
	hold      bool
	entered   chan struct{}
	release   chan struct{}
	onLater   func()
}

func (self *idempotencyTestSender) SendAccountMessageTemplate(userAuth string, template controller.Template, sendOpts ...any) error {
	sendIndex := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.sendCount += 1
		return self.sendCount
	}()
	if sendIndex == 1 && self.hold {
		close(self.entered)
		<-self.release
	} else if 1 < sendIndex && self.onLater != nil {
		self.onLater()
	}
	return nil
}

func (self *idempotencyTestSender) sends() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sendCount
}

// The root cause for a message: a verification code request resent with its
// key, after its answer was lost, mails one code, and the code it mailed is
// the account's live code. Before the key the resend mailed a second code and
// voided the first one.
func TestVerifySendResentWithKeySendsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		sender := &idempotencyTestSender{}
		previous := controller.GetAWSMessageSender()
		controller.SetMessageSender(sender)
		defer controller.SetMessageSender(previous)
		key := server.NewId().String()
		body := map[string]any{"user_auth": fixture.userAuth}

		// sent and run; the answer is lost on the way back
		lost := fixture.serveKeyed(ctx, "/auth/verify-send", "", key, body)
		// the transport's resend: the same bytes and key
		resent := fixture.serveKeyed(ctx, "/auth/verify-send", "", key, body)

		if lost.Code != http.StatusOK || resent.Code != http.StatusOK {
			t.Fatalf("verify-send answered %d then %d: %s / %s", lost.Code, resent.Code, lost.Body.String(), resent.Body.String())
		}
		if resent.Body.String() != lost.Body.String() {
			t.Fatalf("the resend was answered %q, not the first answer %q", resent.Body.String(), lost.Body.String())
		}
		if count := sender.sends(); count != 1 {
			t.Fatalf("a resent verification request mailed %d codes, want one", count)
		}
		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_verify WHERE user_id = $1`, fixture.userId); count != 1 {
			t.Fatalf("a resent verification request created %d codes, want one", count)
		}
	})
}

// A copy that arrives while the first copy is still running, held in its send,
// waits for it and gets its answer: one code is mailed. The first copy is
// released only once the copy found the key held (with the key's record), or
// once the copy itself reached the sender (without it), so the order is fixed
// either way.
func TestVerifySendCopyInFlightSendsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		releaseC := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseC) })
		defer release()
		sender := &idempotencyTestSender{
			hold:    true,
			entered: make(chan struct{}),
			release: releaseC,
			onLater: release,
		}
		previous := controller.GetAWSMessageSender()
		controller.SetMessageSender(sender)
		defer controller.SetMessageSender(previous)
		key := server.NewId().String()
		body := map[string]any{"user_auth": fixture.userAuth}

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- fixture.serveKeyed(ctx, "/auth/verify-send", "", key, body)
		}()
		select {
		case <-sender.entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never reached its send")
		}
		copied := fixture.serveKeyed(idempotencyTestHold(ctx, release), "/auth/verify-send", "", key, body)
		firstAnswer := <-first

		if firstAnswer.Code != http.StatusOK || copied.Code != http.StatusOK {
			t.Fatalf("verify-send answered %d and %d: %s / %s", firstAnswer.Code, copied.Code, firstAnswer.Body.String(), copied.Body.String())
		}
		if copied.Body.String() != firstAnswer.Body.String() {
			t.Fatalf("the copy was answered %q, not the first answer %q", copied.Body.String(), firstAnswer.Body.String())
		}
		if count := sender.sends(); count != 1 {
			t.Fatalf("two copies of one verification request mailed %d codes, want one", count)
		}
	})
}

type idempotencyTestAuthClient struct {
	ByClientJwt string     `json:"by_client_jwt"`
	ClientId    *server.Id `json:"client_id"`
	Error       *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func idempotencyTestAuthClientAnswer(t testing.TB, w *httptest.ResponseRecorder) *idempotencyTestAuthClient {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("auth-client answered %d: %s", w.Code, w.Body.String())
	}
	answer := &idempotencyTestAuthClient{}
	if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
		t.Fatal(err)
	}
	if answer.Error != nil || answer.ClientId == nil || answer.ByClientJwt == "" {
		t.Fatalf("auth-client minted nothing: %s", w.Body.String())
	}
	return answer
}

// The root cause for a mint: a client request resent with its key, after its
// answer was lost, mints one client, and the resend is answered with that
// client and its token. Before the key the resend minted a second client.
func TestAuthClientResentWithKeyMintsOneClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()
		body := map[string]any{"description": "idempotency", "device_spec": "idempotency"}

		lost := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", fixture.root(), key, body))
		resent := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", fixture.root(), key, body))

		if *resent.ClientId != *lost.ClientId || resent.ByClientJwt != lost.ByClientJwt {
			t.Fatal("the resend was not answered with the client its first copy minted")
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a resent client request minted %d clients, want one", after-before)
		}
	})
}

// The key belongs to the caller, not to its token: a retry sent with a renewed
// token of the same network finds the first copy's client.
func TestAuthClientRetriedWithRenewedTokenMintsOneClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()
		body := map[string]any{"description": "idempotency", "device_spec": "idempotency"}
		renewed := "Bearer " + session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false).Testing_Sign()
		if renewed == fixture.root() {
			t.Fatal("the renewed token is the first token")
		}

		lost := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", fixture.root(), key, body))
		retried := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", renewed, key, body))

		if *retried.ClientId != *lost.ClientId {
			t.Fatal("the retry with a renewed token was not answered with the first copy's client")
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a retried client request minted %d clients, want one", after-before)
		}
	})
}

// A replayed answer goes only to a credential that is still valid: after the
// API key that minted a client is removed, a resend with that key and the
// same idempotency key is refused, and is not answered with the minted client.
func TestAuthClientReplayRefusedAfterApiKeyRemoved(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		key := server.NewId().String()
		body := map[string]any{"description": "idempotency", "device_spec": "idempotency"}
		minted := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", fixture.key(), key, body))
		fixture.call(t, http.MethodPost, "/account/api-key/remove", fixture.root(), map[string]any{"id": fixture.apiKeyId}, http.StatusOK, nil)
		replay := fixture.serveKeyed(ctx, "/network/auth-client", fixture.key(), key, body)
		if replay.Code != http.StatusUnauthorized || strings.Contains(replay.Body.String(), minted.ByClientJwt) {
			t.Fatalf("a removed API key's resend was answered %d: %s", replay.Code, replay.Body.String())
		}
	})
}

// Two network sessions of one network that carry different principals and
// roles (as auth codes give an Embed app's users) are different callers: the
// second's request with the first's key and the same body is not answered
// with the client minted for the first, whose token carries the first's
// principal and roles.
func TestAuthClientKeyOfOnePrincipalIsNotReplayedToAnother(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		token := func(principal string, role string) string {
			byJwt := session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false)
			byJwt.Principal = principal
			byJwt.Roles = []string{role}
			return "Bearer " + byJwt.Testing_Sign()
		}
		claims := func(jwt string) map[string]any {
			parts := strings.Split(jwt, ".")
			if len(parts) != 3 {
				t.Fatalf("not a jwt: %q", jwt)
			}
			payload, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]any{}
			if err := json.Unmarshal(payload, &values); err != nil {
				t.Fatal(err)
			}
			return values
		}
		first := token("synthetic-principal-a", "synthetic-role-a")
		second := token("synthetic-principal-b", "synthetic-role-b")
		key := server.NewId().String()
		body := map[string]any{"description": "embedded app", "device_spec": "embed"}

		firstClient := idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", first, key, body))
		secondAnswer := fixture.serveKeyed(ctx, "/network/auth-client", second, key, body)
		secondClient := idempotencyTestAuthClientAnswer(t, secondAnswer)
		if *secondClient.ClientId == *firstClient.ClientId || claims(secondClient.ByClientJwt)["principal"] != "synthetic-principal-b" {
			t.Fatalf("the second principal was answered with the first principal's client (principal %v, roles %v)",
				claims(secondClient.ByClientJwt)["principal"], claims(secondClient.ByClientJwt)["roles"])
		}
	})
}

// A key sent again with a different request is refused, and mints nothing; it
// is never answered with the other request's client.
func TestAuthClientKeyReusedForOtherRequestMintsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()

		idempotencyTestAuthClientAnswer(t, fixture.serveKeyed(ctx, "/network/auth-client", fixture.root(), key, map[string]any{"description": "first", "device_spec": "idempotency"}))
		other := fixture.serveKeyed(ctx, "/network/auth-client", fixture.root(), key, map[string]any{"description": "second", "device_spec": "idempotency"})

		if other.Code != http.StatusUnprocessableEntity {
			t.Fatalf("a key reused for another request was answered %d: %s", other.Code, other.Body.String())
		}
		var refusal struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(other.Body.Bytes(), &refusal); err != nil || refusal.Code != "idempotency_key_reused" {
			t.Fatalf("a key reused for another request was answered %s", other.Body.String())
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a key reused for another request minted %d clients in all, want one", after-before)
		}
	})
}

type idempotencyTestRedeem struct {
	TransferBalance *struct {
		TransferBalanceId server.Id       `json:"transfer_balance_id"`
		BalanceByteCount  model.ByteCount `json:"balance_byte_count"`
	} `json:"transfer_balance"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// The root cause for money: a redeem resent with its key, after its answer
// was lost, is answered with the redeem, the data its first copy credited.
// The code was always consumed once; before the key the resend ran the redeem
// again and answered that the code was unknown, so the app told its user a
// redeemed code was invalid.
func TestRedeemBalanceCodeResentWithKeyAnswersTheRedeem(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		code, err := model.CreateBalanceCode(ctx, model.ByteCount(1024*1024*1024), 30*24*time.Hour, 0, "idempotency-"+server.NewId().String(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM transfer_balance WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()
		body := map[string]any{"secret": code.Secret}

		answers := []*idempotencyTestRedeem{}
		for range 2 {
			w := fixture.serveKeyed(ctx, "/subscription/redeem-balance-code", fixture.root(), key, body)
			if w.Code != http.StatusOK {
				t.Fatalf("redeem answered %d: %s", w.Code, w.Body.String())
			}
			answer := &idempotencyTestRedeem{}
			if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
				t.Fatal(err)
			}
			answers = append(answers, answer)
		}

		if answers[0].TransferBalance == nil {
			t.Fatal("the first redeem credited nothing")
		}
		if answers[1].TransferBalance == nil || answers[1].TransferBalance.TransferBalanceId != answers[0].TransferBalance.TransferBalanceId {
			t.Fatalf("the resend was not answered with the redeem (error %+v)", answers[1].Error)
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM transfer_balance WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a resent redeem credited %d balances, want one", after-before)
		}
	})
}
