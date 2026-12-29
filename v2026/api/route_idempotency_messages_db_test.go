package api

// The routes that send a message or mint a code (group A of
// routeidempotency/routes.go). A POST whose answer is lost is sent again: by
// the connect transport, with the same bytes and key, or by the app, as a
// retry of the same operation. The server ran every copy. A resent password
// reset mailed a second code and voided the first. A resent sign-in started a
// second session, or mailed an unverified account a second code and voided the
// first. A resent email change mailed two more codes and voided the two the
// user was reading, and a resent disconnect code did the same to its one. A
// resent code-create minted a second bearer code that nobody holds. A resent
// sales lead or feedback was stored twice, and a resent lead or Friends
// application was posted to Slack twice. With an idempotency key every copy
// after the first is answered with the first copy's answer and runs nothing.
//
// No provider of these sends takes an idempotency key, so a send that times
// out after the provider took it cannot be told apart from one that failed.
// Its route answers it 200 with a coded refusal (password-reset when asked
// with result_errors), which the record keeps, so a repeat under the same key
// does not send again (the TimedOut tests).
//
// A different request under a key runs nothing under it, but for a sign-in,
// whose body is part of its record key and so is its own operation (the
// KeyReused test), and a copy that arrives while the first is still sending
// waits for its answer (the CopyInFlight test). What a second operation does,
// under a new key or none, is route_idempotency_messages_together_db_test.go's.
//
// These tests use only the routes and the existing seams (the message sender,
// the test network, the vault), so they also run against a server without the
// key, where they fail. The helpers they share are route_idempotency_db_test.go's.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A message sender that keeps each send. Every send fails with err when it is
// set, as a send that times out does.
type idempotencyMessageTestSender struct {
	err error

	stateLock sync.Mutex
	sends     []*idempotencyMessageTestSend
}

type idempotencyMessageTestSend struct {
	userAuth string
	template controller.Template
}

func (self *idempotencyMessageTestSender) SendAccountMessageTemplate(userAuth string, template controller.Template, sendOpts ...any) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sends = append(self.sends, &idempotencyMessageTestSend{userAuth: userAuth, template: template})
	return self.err
}

func (self *idempotencyMessageTestSender) sent() []*idempotencyMessageTestSend {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*idempotencyMessageTestSend{}, self.sends...)
}

// Makes messages the server's message sender, and returns the restore.
func idempotencyMessageTestSendWith(messages controller.MessageSender) func() {
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(messages)
	return func() {
		controller.SetMessageSender(previous)
	}
}

// The error of a send that ran out of time, as the AWS sender returns it
// (context.DeadlineExceeded): the provider may have taken the message.
var idempotencyMessageTestTimedOut = fmt.Errorf("synthetic send timed out after it was written: %w", context.DeadlineExceeded)

// Requires the resend's answer to be the first answer.
func idempotencyMessageTestSameAnswer(t testing.TB, path string, first *httptest.ResponseRecorder, resent *httptest.ResponseRecorder) {
	t.Helper()
	if resent.Body.String() != first.Body.String() {
		t.Fatalf("%s: the resend was answered %q, not the first answer %q", path, resent.Body.String(), first.Body.String())
	}
}

// Sends a keyed request and its resend with the same key, requires both
// answered 200, and returns them.
func idempotencyMessageTestSendTwice(t testing.TB, fixture *routeAccessDbFixture, path string, authorization string, body any) (lost *httptest.ResponseRecorder, resent *httptest.ResponseRecorder) {
	t.Helper()
	key := server.NewId().String()
	// sent and run; the answer is lost on the way back
	lost = fixture.serveKeyed(fixture.ctx, path, authorization, key, body)
	// the transport's resend: the same bytes and key
	resent = fixture.serveKeyed(fixture.ctx, path, authorization, key, body)
	if lost.Code != http.StatusOK || resent.Code != http.StatusOK {
		t.Fatalf("%s answered %d then %d: %s / %s", path, lost.Code, resent.Code, lost.Body.String(), resent.Body.String())
	}
	return lost, resent
}

func idempotencyMessageTestDecode(t testing.TB, w *httptest.ResponseRecorder, result any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
		t.Fatalf("%s: %s", err, w.Body.String())
	}
}

// The value of the default registry's counter name with the label, 0 before
// it counts anything.
func idempotencyMessageTestCounter(t testing.TB, name string, labelName string, labelValue string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == labelName && label.GetValue() == labelValue {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// The sales Slack webhook is unset (model sales_webhook.go), so no test posts
// to a real channel. Returns the restore.
func idempotencyMessageTestNoSalesWebhook() func() {
	return server.Vault.PushSimpleResource("sales.yml", []byte("slack_webhook_url: \"\"\n"))
}

type idempotencyMessageTestSendError struct {
	Code string `json:"code"`
}

// A password reset resent with its key mails one code, and the code it mailed
// stays the account's live code. Before the key the resend mailed a second
// code and voided the first.
func TestPasswordResetResentWithKeySendsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		messages := &idempotencyMessageTestSender{}
		defer idempotencyMessageTestSendWith(messages)()
		// as connect asks for it
		body := map[string]any{"user_auth": fixture.userAuth}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/password-reset", "", body)

		sent := messages.sent()
		if len(sent) != 1 {
			t.Fatalf("a resent password reset mailed %d codes, want one", len(sent))
		}
		template, ok := sent[0].template.(*controller.AuthPasswordResetTemplate)
		if !ok {
			t.Fatalf("the password reset mailed %T", sent[0].template)
		}
		if live := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_reset WHERE user_id = $1 AND NOT used`, fixture.userId); live != 1 {
			t.Fatalf("a resent password reset left %d live codes, want one", live)
		}
		if mailed := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_reset WHERE user_id = $1 AND reset_code = $2 AND NOT used`, fixture.userId, template.ResetCode); mailed != 1 {
			t.Fatal("the code the password reset mailed was voided")
		}
		idempotencyMessageTestSameAnswer(t, "/auth/password-reset", lost, resent)
	})
}

// A password reset whose send timed out, which the provider may have taken,
// is answered with the coded refusal, and its resend with the key is answered
// with that refusal and sends nothing. Before the key the resend sent again,
// and its code voided the one the provider may have delivered.
func TestPasswordResetTimedOutSendIsNotSentAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		messages := &idempotencyMessageTestSender{err: idempotencyMessageTestTimedOut}
		defer idempotencyMessageTestSendWith(messages)()
		// as the apps ask for it: a failed send is a coded refusal
		body := map[string]any{"user_auth": fixture.userAuth, "result_errors": true}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/password-reset", "", body)

		var answer struct {
			Error *idempotencyMessageTestSendError `json:"error"`
		}
		idempotencyMessageTestDecode(t, lost, &answer)
		if answer.Error == nil || answer.Error.Code != model.AuthVerifySendErrorCodeSendFailed {
			t.Fatalf("the timed out send was answered %s", lost.Body.String())
		}
		if count := len(messages.sent()); count != 1 {
			t.Fatalf("a resent password reset whose send timed out sent %d times, want once", count)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/password-reset", lost, resent)
	})
}

type idempotencyMessageTestLogin struct {
	VerificationRequired *struct {
		UserAuth  string                           `json:"user_auth"`
		SendError *idempotencyMessageTestSendError `json:"send_error"`
	} `json:"verification_required"`
	Network *struct {
		ByJwt *string `json:"by_jwt"`
	} `json:"network"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// The network's live sessions (session_state.go).
func idempotencyMessageTestLiveSessions(ctx context.Context, networkId server.Id) int64 {
	var count int64
	server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		var err error
		count, err = r.ZCard(ctx, session.SessionKey(networkId, "z")).Result()
		return err
	}))
	return count
}

// Marks the fixture's email sign-in unverified, as a sign-up that has not
// entered its code yet.
func idempotencyMessageTestUnverify(fixture *routeAccessDbFixture) {
	server.Tx(fixture.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(fixture.ctx, `UPDATE network_user_auth_password SET verified = false WHERE user_id = $1`, fixture.userId))
	})
}

// A password sign-in resent with its key starts one session, and the resend
// is answered with that session's token. Before the key the resend started a
// second session, against the network's session cap.
func TestLoginWithPasswordResentWithKeyStartsOneSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		// every sign-in starts its own session
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyMessageTestLiveSessions(ctx, fixture.networkId)
		body := map[string]any{"user_auth": fixture.userAuth, "password": "password"}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/login-with-password", "", body)

		var first idempotencyMessageTestLogin
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Network == nil || first.Network.ByJwt == nil {
			t.Fatalf("the sign-in started no session: %s", lost.Body.String())
		}
		if after := idempotencyMessageTestLiveSessions(ctx, fixture.networkId); after != before+1 {
			t.Fatalf("a resent sign-in started %d sessions, want one", after-before)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/login-with-password", lost, resent)
	})
}

// A password sign-in of an account that waits on verification, resent with
// its key, mails one verification code, and the code it mailed stays the
// account's live code. Before the key the resend mailed a second code and
// voided the first.
func TestLoginWithPasswordUnverifiedResentWithKeySendsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		idempotencyMessageTestUnverify(fixture)
		messages := &idempotencyMessageTestSender{}
		defer idempotencyMessageTestSendWith(messages)()
		body := map[string]any{"user_auth": fixture.userAuth, "password": "password"}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/login-with-password", "", body)

		var first idempotencyMessageTestLogin
		idempotencyMessageTestDecode(t, lost, &first)
		if first.VerificationRequired == nil || first.VerificationRequired.SendError != nil {
			t.Fatalf("the sign-in sent no verification code: %s", lost.Body.String())
		}
		sent := messages.sent()
		if len(sent) != 1 {
			t.Fatalf("a resent sign-in mailed %d verification codes, want one", len(sent))
		}
		template, ok := sent[0].template.(*controller.AuthVerifyTemplate)
		if !ok {
			t.Fatalf("the sign-in mailed %T", sent[0].template)
		}
		if live := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_verify WHERE user_id = $1 AND NOT used`, fixture.userId); live != 1 {
			t.Fatalf("a resent sign-in left %d live verification codes, want one", live)
		}
		if mailed := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_verify WHERE user_id = $1 AND verify_code = $2 AND NOT used`, fixture.userId, template.VerifyCode); mailed != 1 {
			t.Fatal("the verification code the sign-in mailed was voided")
		}
		idempotencyMessageTestSameAnswer(t, "/auth/login-with-password", lost, resent)
	})
}

// A sign-in of an unverified account whose verification send timed out is
// answered with the coded send error, and its resend with the key is answered
// with it and sends nothing.
func TestLoginWithPasswordUnverifiedTimedOutSendIsNotSentAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		idempotencyMessageTestUnverify(fixture)
		messages := &idempotencyMessageTestSender{err: idempotencyMessageTestTimedOut}
		defer idempotencyMessageTestSendWith(messages)()
		body := map[string]any{"user_auth": fixture.userAuth, "password": "password"}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/login-with-password", "", body)

		var first idempotencyMessageTestLogin
		idempotencyMessageTestDecode(t, lost, &first)
		if first.VerificationRequired == nil || first.VerificationRequired.SendError == nil || first.VerificationRequired.SendError.Code != model.AuthVerifySendErrorCodeSendFailed {
			t.Fatalf("the timed out send was answered %s", lost.Body.String())
		}
		if count := len(messages.sent()); count != 1 {
			t.Fatalf("a resent sign-in whose send timed out sent %d times, want once", count)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/login-with-password", lost, resent)
	})
}

type idempotencyMessageTestEmailChange struct {
	NewEmail string                           `json:"new_email"`
	Error    *idempotencyMessageTestSendError `json:"error"`
}

// The sign-in method security notices owed to the network.
func idempotencyMessageTestSignInNotices(ctx context.Context, networkId server.Id) int {
	return idempotencyTestCount(ctx, `SELECT count(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`, networkId, model.SecuritySignInTemplateName)
}

// An email change resent with its key mails one pair of codes and owes one
// notice, and the codes it mailed complete the change. Before the key the
// resend mailed a second pair, which voided the first, and owed a second
// notice.
func TestEmailChangeResentWithKeySendsOnePairOfCodes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		messages := &idempotencyMessageTestSender{}
		defer idempotencyMessageTestSendWith(messages)()
		newEmail := fmt.Sprintf("changed-%s@example.com", server.NewId())
		body := map[string]any{"new_email": newEmail}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/email-change", fixture.root(), body)

		var first idempotencyMessageTestEmailChange
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error != nil || first.NewEmail != newEmail {
			t.Fatalf("the email change did not start: %s", lost.Body.String())
		}
		sent := messages.sent()
		if len(sent) != 2 {
			t.Fatalf("a resent email change mailed %d codes, want one to each address", len(sent))
		}
		if notices := idempotencyMessageTestSignInNotices(ctx, fixture.networkId); notices != 1 {
			t.Fatalf("a resent email change owed %d notices, want one", notices)
		}
		// the codes the first copy mailed, one to each address, are the
		// change's codes
		confirm := map[string]any{}
		for _, message := range sent {
			template, ok := message.template.(*controller.AuthEmailChangeCodeTemplate)
			if !ok {
				t.Fatalf("the email change mailed %T", message.template)
			}
			switch {
			case template.Current && message.userAuth == fixture.userAuth:
				confirm["current_code"] = template.Code
			case !template.Current && message.userAuth == newEmail:
				confirm["new_code"] = template.Code
			default:
				t.Fatalf("the email change mailed its code for the current email %t to another address", template.Current)
			}
		}
		var confirmed struct {
			Complete bool                             `json:"complete"`
			Error    *idempotencyMessageTestSendError `json:"error"`
		}
		fixture.call(t, http.MethodPost, "/auth/email-change/confirm", fixture.root(), confirm, http.StatusOK, &confirmed)
		if !confirmed.Complete || confirmed.Error != nil {
			t.Fatalf("the codes the email change mailed did not complete it (error %+v)", confirmed.Error)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/email-change", lost, resent)
	})
}

// An email change whose first code send timed out is answered with the coded
// refusal, and its resend with the key is answered with it, sends nothing and
// owes no second notice.
func TestEmailChangeTimedOutSendIsNotSentAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		messages := &idempotencyMessageTestSender{err: idempotencyMessageTestTimedOut}
		defer idempotencyMessageTestSendWith(messages)()
		body := map[string]any{"new_email": fmt.Sprintf("changed-%s@example.com", server.NewId())}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/email-change", fixture.root(), body)

		var first idempotencyMessageTestEmailChange
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error == nil || first.Error.Code != controller.AuthEmailChangeErrorCodeSendFailed {
			t.Fatalf("the timed out send was answered %s", lost.Body.String())
		}
		if count := len(messages.sent()); count != 1 {
			t.Fatalf("a resent email change whose send timed out sent %d times, want once", count)
		}
		if notices := idempotencyMessageTestSignInNotices(ctx, fixture.networkId); notices != 1 {
			t.Fatalf("a resent email change owed %d notices, want one", notices)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/email-change", lost, resent)
	})
}

// Connects a payout wallet to the network without a consent, which the owner
// may disconnect with an emailed code.
func idempotencyMessageTestConnectWallet(t testing.TB, fixture *routeAccessDbFixture) {
	t.Helper()
	var coldkey [32]byte
	if _, err := rand.Read(coldkey[:]); err != nil {
		t.Fatal(err)
	}
	address, err := ss58.Encode(coldkey, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	model.SetStWalletOriginal(fixture.ctx, fixture.networkId, nil, address, coldkey, nil, nil)
}

type idempotencyMessageTestDisconnectCode struct {
	SentTo []string                         `json:"sent_to"`
	Error  *idempotencyMessageTestSendError `json:"error"`
}

// A payout wallet disconnect code resent with its key mails one code, and the
// code it mailed disconnects the wallet. Before the key the resend mailed a
// second code, which voided the first.
func TestWalletDisconnectCodeResentWithKeySendsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := newRouteAccessDbFixture(t, t.Context())
		idempotencyMessageTestConnectWallet(t, fixture)
		messages := &idempotencyMessageTestSender{}
		defer idempotencyMessageTestSendWith(messages)()

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/sn/wallet/disconnect-code", fixture.root(), map[string]any{})

		var first idempotencyMessageTestDisconnectCode
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error != nil || len(first.SentTo) != 1 {
			t.Fatalf("the disconnect code was not sent: %s", lost.Body.String())
		}
		sent := messages.sent()
		if len(sent) != 1 {
			t.Fatalf("a resent disconnect code mailed %d codes, want one", len(sent))
		}
		template, ok := sent[0].template.(*controller.WalletDisconnectCodeTemplate)
		if !ok {
			t.Fatalf("the disconnect code mailed %T", sent[0].template)
		}
		var disconnected struct {
			Disconnected bool                             `json:"disconnected"`
			Error        *idempotencyMessageTestSendError `json:"error"`
		}
		fixture.call(t, http.MethodPost, "/sn/wallet/disconnect", fixture.root(), map[string]any{"code": template.Code}, http.StatusOK, &disconnected)
		if !disconnected.Disconnected {
			t.Fatalf("the code the disconnect code mailed did not disconnect the wallet (error %+v)", disconnected.Error)
		}
		idempotencyMessageTestSameAnswer(t, "/sn/wallet/disconnect-code", lost, resent)
	})
}

// A disconnect code whose send timed out is answered with the coded refusal,
// and its resend with the key is answered with it and sends nothing.
func TestWalletDisconnectCodeTimedOutSendIsNotSentAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fixture := newRouteAccessDbFixture(t, t.Context())
		idempotencyMessageTestConnectWallet(t, fixture)
		messages := &idempotencyMessageTestSender{err: idempotencyMessageTestTimedOut}
		defer idempotencyMessageTestSendWith(messages)()

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/sn/wallet/disconnect-code", fixture.root(), map[string]any{})

		var first idempotencyMessageTestDisconnectCode
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error == nil || first.Error.Code != controller.SnWalletDisconnectErrorCodeSendFailed {
			t.Fatalf("the timed out send was answered %s", lost.Body.String())
		}
		if count := len(messages.sent()); count != 1 {
			t.Fatalf("a resent disconnect code whose send timed out sent %d times, want once", count)
		}
		idempotencyMessageTestSameAnswer(t, "/sn/wallet/disconnect-code", lost, resent)
	})
}

// An auth code request resent with its key mints one code, and the resend is
// answered with it. Before the key the resend minted a second bearer code,
// live and held by nobody.
func TestAuthCodeCreateResentWithKeyMintsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM auth_code WHERE network_id = $1`, fixture.networkId)
		body := map[string]any{"uses": 1, "duration_minutes": 5}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/auth/code-create", fixture.root(), body)

		var first model.AuthCodeCreateResult
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error != nil || first.AuthCode == "" {
			t.Fatalf("the code create minted nothing: %s", lost.Body.String())
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM auth_code WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a resent code create minted %d codes, want one", after-before)
		}
		idempotencyMessageTestSameAnswer(t, "/auth/code-create", lost, resent)
	})
}

type idempotencyMessageTestFormAnswer struct {
	RequestId *server.Id `json:"request_id"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// A contact-sales lead resent with its key is stored, and posted to sales,
// once. Before the key the resend stored and posted a second lead.
func TestContactSalesResentWithKeyStoresOneLead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer idempotencyMessageTestNoSalesWebhook()()
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		email := fmt.Sprintf("lead-%s@example.com", server.NewId())
		body := map[string]any{
			"name":                           "Synthetic Lead",
			"email":                          email,
			"company":                        "Synthetic Company",
			"monthly_active_users":           5000,
			"monthly_data_budget_byte_count": 10_000_000_000_000,
			"message":                        "A synthetic use case.",
		}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/services/contact-sales", "", body)

		var first idempotencyMessageTestFormAnswer
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error != nil || first.RequestId == nil {
			t.Fatalf("the lead was refused: %s", lost.Body.String())
		}
		// each stored lead is posted once, after it is stored
		if leads := idempotencyTestCount(ctx, `SELECT count(*) FROM services_lead WHERE email = $1`, email); leads != 1 {
			t.Fatalf("a resent lead was stored %d times, want once", leads)
		}
		idempotencyMessageTestSameAnswer(t, "/services/contact-sales", lost, resent)
	})
}

// A Friends of the Network application resent with its key is posted to the
// team once. Before the key the resend posted it again. The application is
// not stored, so its run is counted by the route's accepted counter, which
// each run that posts counts once.
func TestFriendsApplyResentWithKeyPostsOneApplication(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer idempotencyMessageTestNoSalesWebhook()()
		fixture := newRouteAccessDbFixture(t, t.Context())
		before := idempotencyMessageTestCounter(t, "urnetwork_friends_apply_total", "result", "accepted")
		body := map[string]any{
			"name":            "Synthetic Volunteer",
			"email":           fmt.Sprintf("volunteer-%s@example.com", server.NewId()),
			"country_code":    "DE",
			"connection_type": "wifi",
			"consent":         true,
		}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/friends/apply", "", body)

		var first idempotencyMessageTestFormAnswer
		idempotencyMessageTestDecode(t, lost, &first)
		if first.Error != nil || first.RequestId == nil {
			t.Fatalf("the application was refused: %s", lost.Body.String())
		}
		if after := idempotencyMessageTestCounter(t, "urnetwork_friends_apply_total", "result", "accepted"); after != before+1 {
			t.Fatalf("a resent application was posted %v times, want once", after-before)
		}
		idempotencyMessageTestSameAnswer(t, "/friends/apply", lost, resent)
	})
}

// A feedback resent with its key is stored once, and the resend is answered
// with its id, which the app's log upload then names. Before the key the
// resend stored a second feedback, and the logs went to it.
func TestFeedbackResentWithKeyStoresOneFeedback(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM account_feedback WHERE network_id = $1`, fixture.networkId)
		body := map[string]any{
			"uses":       map[string]any{"personal": true},
			"needs":      map[string]any{"private": true, "other": "synthetic"},
			"star_count": 5,
		}

		lost, resent := idempotencyMessageTestSendTwice(t, fixture, "/feedback/send-feedback", fixture.root(), body)

		var first struct {
			FeedbackId *server.Id `json:"feedback_id"`
		}
		idempotencyMessageTestDecode(t, lost, &first)
		if first.FeedbackId == nil {
			t.Fatalf("the feedback was not stored: %s", lost.Body.String())
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM account_feedback WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Fatalf("a resent feedback was stored %d times, want once", after-before)
		}
		idempotencyMessageTestSameAnswer(t, "/feedback/send-feedback", lost, resent)
	})
}

// A group A route, with two different requests of it and a count of what a
// run of it does.
type idempotencyMessageTestRoute struct {
	path string
	// the route takes the fixture's network credential
	authorized bool
	// readies the fixture for the route, nil for none
	setup func(t testing.TB, fixture *routeAccessDbFixture)
	// two different requests
	bodies func(fixture *routeAccessDbFixture) (first map[string]any, other map[string]any)
	// what the runs so far did: their sends, sessions, codes, leads,
	// applications or feedbacks
	effects func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64
}

func idempotencyMessageTestRoutes() []*idempotencyMessageTestRoute {
	sends := func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
		return float64(len(messages.sent()))
	}
	return []*idempotencyMessageTestRoute{
		{
			path: "/auth/password-reset",
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				return map[string]any{"user_auth": fixture.userAuth, "result_errors": true},
					map[string]any{"user_auth": fixture.userAuth}
			},
			effects: sends,
		},
		{
			path: "/auth/login-with-password",
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				return map[string]any{"user_auth": fixture.userAuth, "password": "password"},
					map[string]any{"user_auth": fixture.userAuth, "password": "synthetic-wrong-password"}
			},
			effects: func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
				return float64(idempotencyMessageTestLiveSessions(fixture.ctx, fixture.networkId))
			},
		},
		{
			path:       "/auth/email-change",
			authorized: true,
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				return map[string]any{"new_email": fmt.Sprintf("changed-%s@example.com", server.NewId())},
					map[string]any{"new_email": fmt.Sprintf("other-%s@example.com", server.NewId())}
			},
			effects: sends,
		},
		{
			path:       "/sn/wallet/disconnect-code",
			authorized: true,
			setup:      idempotencyMessageTestConnectWallet,
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				return map[string]any{}, map[string]any{"synthetic": "other"}
			},
			effects: sends,
		},
		{
			path:       "/auth/code-create",
			authorized: true,
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				return map[string]any{"uses": 1, "duration_minutes": 5}, map[string]any{"uses": 2, "duration_minutes": 5}
			},
			effects: func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
				return float64(idempotencyTestCount(fixture.ctx, `SELECT count(*) FROM auth_code WHERE network_id = $1`, fixture.networkId))
			},
		},
		{
			path: "/services/contact-sales",
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				lead := func(message string) map[string]any {
					return map[string]any{
						"name":                           "Synthetic Lead",
						"email":                          fmt.Sprintf("lead-%s@example.com", fixture.networkId),
						"company":                        "Synthetic Company",
						"monthly_active_users":           5000,
						"monthly_data_budget_byte_count": 10_000_000_000_000,
						"message":                        message,
					}
				}
				return lead("A synthetic use case."), lead("Another synthetic use case.")
			},
			effects: func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
				return float64(idempotencyTestCount(fixture.ctx, `SELECT count(*) FROM services_lead WHERE email = $1`, fmt.Sprintf("lead-%s@example.com", fixture.networkId)))
			},
		},
		{
			path: "/friends/apply",
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				application := func(name string) map[string]any {
					return map[string]any{
						"name":            name,
						"email":           fmt.Sprintf("volunteer-%s@example.com", fixture.networkId),
						"country_code":    "DE",
						"connection_type": "wifi",
						"consent":         true,
					}
				}
				return application("Synthetic Volunteer"), application("Another Synthetic Volunteer")
			},
			effects: func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
				return idempotencyMessageTestCounter(t, "urnetwork_friends_apply_total", "result", "accepted")
			},
		},
		{
			path:       "/feedback/send-feedback",
			authorized: true,
			bodies: func(fixture *routeAccessDbFixture) (map[string]any, map[string]any) {
				feedback := func(starCount int) map[string]any {
					return map[string]any{
						"uses":       map[string]any{"personal": true},
						"needs":      map[string]any{"private": true},
						"star_count": starCount,
					}
				}
				return feedback(5), feedback(4)
			},
			effects: func(t testing.TB, fixture *routeAccessDbFixture, messages *idempotencyMessageTestSender) float64 {
				return float64(idempotencyTestCount(fixture.ctx, `SELECT count(*) FROM account_feedback WHERE network_id = $1`, fixture.networkId))
			},
		},
	}
}

// A key sent again with a different request runs nothing under it: it is
// refused 422 idempotency_key_reused, and never answered with the first
// request's answer. A sign-in, whose body holds the password, folds its body
// into its record key instead (routeidempotency Entry.SecretBody): a different
// body under the key is its own operation, which meets the route's own checks
// (here a wrong password, which starts nothing), and is never answered with
// the first sign-in's session.
func TestMessageRouteKeyReusedForOtherRequestRunsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer idempotencyMessageTestNoSalesWebhook()()
		for _, route := range idempotencyMessageTestRoutes() {
			func() {
				fixture := newRouteAccessDbFixture(t, t.Context())
				if route.setup != nil {
					route.setup(t, fixture)
				}
				messages := &idempotencyMessageTestSender{}
				defer idempotencyMessageTestSendWith(messages)()
				authorization := ""
				if route.authorized {
					authorization = fixture.root()
				}
				first, other := route.bodies(fixture)
				key := server.NewId().String()

				before := route.effects(t, fixture, messages)
				firstAnswer := fixture.serveKeyed(fixture.ctx, route.path, authorization, key, first)
				if firstAnswer.Code != http.StatusOK {
					t.Fatalf("%s: the first request answered %d %s", route.path, firstAnswer.Code, firstAnswer.Body.String())
				}
				ran := route.effects(t, fixture, messages)
				if ran == before {
					t.Fatalf("%s: the first request did nothing: %s", route.path, firstAnswer.Body.String())
				}
				otherAnswer := fixture.serveKeyed(fixture.ctx, route.path, authorization, key, other)

				if after := route.effects(t, fixture, messages); after != ran {
					t.Fatalf("%s: a key reused for another request ran it: %v, then %v", route.path, ran-before, after-before)
				}
				if otherAnswer.Body.String() == firstAnswer.Body.String() {
					t.Fatalf("%s: a key reused for another request was answered with the first request's answer", route.path)
				}
				if route.path == "/auth/login-with-password" {
					var result idempotencyMessageTestLogin
					idempotencyMessageTestDecode(t, otherAnswer, &result)
					if otherAnswer.Code != http.StatusOK || result.Network != nil || result.Error == nil {
						t.Fatalf("%s: the other sign-in under the key was answered %d %s, want its own refusal", route.path, otherAnswer.Code, otherAnswer.Body.String())
					}
					return
				}
				var refusal struct {
					Code string `json:"code"`
				}
				if otherAnswer.Code != http.StatusUnprocessableEntity || json.Unmarshal(otherAnswer.Body.Bytes(), &refusal) != nil || refusal.Code != "idempotency_key_reused" {
					t.Fatalf("%s: a key reused for another request was answered %d %s", route.path, otherAnswer.Code, otherAnswer.Body.String())
				}
			}()
		}
	})
}

// A copy of a message request that arrives while the first copy is still
// running, held in its first send, waits for it and gets its answer: its
// codes are mailed once. The first copy is released once the copy found the
// key held (with the key's record), or once the copy itself reached the
// sender (without it), so the order is fixed either way.
func TestMessageRouteCopyInFlightSendsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range []struct {
			path       string
			authorized bool
			unverified bool
			setup      func(t testing.TB, fixture *routeAccessDbFixture)
			// the sends of one run
			sendCount int
		}{
			{path: "/auth/password-reset", sendCount: 1},
			{path: "/auth/login-with-password", unverified: true, sendCount: 1},
			{path: "/auth/email-change", authorized: true, sendCount: 2},
			{path: "/sn/wallet/disconnect-code", authorized: true, setup: idempotencyMessageTestConnectWallet, sendCount: 1},
		} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				if c.setup != nil {
					c.setup(t, fixture)
				}
				if c.unverified {
					idempotencyMessageTestUnverify(fixture)
				}
				body := map[string]any{}
				authorization := ""
				switch c.path {
				case "/auth/password-reset":
					body = map[string]any{"user_auth": fixture.userAuth, "result_errors": true}
				case "/auth/login-with-password":
					body = map[string]any{"user_auth": fixture.userAuth, "password": "password"}
				case "/auth/email-change":
					body = map[string]any{"new_email": fmt.Sprintf("changed-%s@example.com", server.NewId())}
				}
				if c.authorized {
					authorization = fixture.root()
				}
				releaseC := make(chan struct{})
				release := sync.OnceFunc(func() { close(releaseC) })
				defer release()
				sender := &idempotencyTestSender{
					hold:    true,
					entered: make(chan struct{}),
					release: releaseC,
					onLater: release,
				}
				defer idempotencyMessageTestSendWith(sender)()
				key := server.NewId().String()

				first := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					first <- fixture.serveKeyed(ctx, c.path, authorization, key, body)
				}()
				select {
				case <-sender.entered:
				case <-time.After(time.Minute):
					t.Fatalf("%s: the first copy never reached its send", c.path)
				}
				copied := fixture.serveKeyed(idempotencyTestHold(ctx, release), c.path, authorization, key, body)
				firstAnswer := <-first

				if firstAnswer.Code != http.StatusOK || copied.Code != http.StatusOK {
					t.Fatalf("%s answered %d and %d: %s / %s", c.path, firstAnswer.Code, copied.Code, firstAnswer.Body.String(), copied.Body.String())
				}
				idempotencyMessageTestSameAnswer(t, c.path, firstAnswer, copied)
				if count := sender.sends(); count != c.sendCount {
					t.Fatalf("%s: two copies of one request mailed %d codes, want %d", c.path, count, c.sendCount)
				}
			}()
		}
	})
}
