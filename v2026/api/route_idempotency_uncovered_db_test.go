package api

// The routes no group covered (routeidempotency/routes.go, owner decision
// 12): an email change confirmation, a payout wallet disconnect, a network
// create and a preferences change. A POST whose answer is lost is sent
// again, by the connect transport with the same bytes and key, or by the app
// as a retry of the same operation, and the server ran every copy. A resent confirmation
// that had made the change was answered no_change, "Start again"; a resent
// disconnect that had disconnected the wallet was answered code_expired; a
// resent seedphrase sign-up made a second network, and the phrase of the
// first, the only way into it, was lost with its answer; and a resent
// product-updates address whose confirmation had just gone out was answered
// rate_limited. With an idempotency key every copy after the first is
// answered with the first copy's answer and runs nothing. A copy without a
// key runs as before.
//
// Integrity lives in the model, not the key: the SentTogether tests send two
// copies of one request together, under two keys or none, and require every
// invariant to hold. Two copies of a seedphrase sign-up from an address with
// room for one more used to pass its budget together, and two copies of one
// product-updates address used to record two consents, or answer one of them
// with a server error.
//
// These go through the real router and use only the routes and the existing
// seams (the message sender, the test network), so they also run against the
// server before the change, where they fail. The helpers they share are
// route_idempotency_db_test.go's, route_idempotency_messages_db_test.go's,
// route_idempotency_messages_together_db_test.go's and
// route_idempotency_group_b_db_test.go's.

import (
	"context"
	"fmt"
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

// The codes of an email change, and its new address.
type idempotencyUncoveredTestEmailChange struct {
	newEmail    string
	currentCode string
	newCode     string
}

// The body that confirms the change with both of its codes.
func (self *idempotencyUncoveredTestEmailChange) confirmBoth() map[string]any {
	return map[string]any{"current_code": self.currentCode, "new_code": self.newCode}
}

// Starts a change of the fixture's email sign-in to a new address, without a
// key, and returns it with the codes it mailed.
func idempotencyUncoveredTestStartEmailChange(t testing.TB, fixture *routeAccessDbFixture) *idempotencyUncoveredTestEmailChange {
	t.Helper()
	messages := &idempotencyMessageTestSender{}
	defer idempotencyMessageTestSendWith(messages)()
	change := &idempotencyUncoveredTestEmailChange{
		newEmail: fmt.Sprintf("changed-%s@example.com", server.NewId()),
	}
	var started idempotencyMessageTestEmailChange
	fixture.call(t, http.MethodPost, "/auth/email-change", fixture.root(), map[string]any{"new_email": change.newEmail}, http.StatusOK, &started)
	if started.Error != nil || started.NewEmail != change.newEmail {
		t.Fatalf("the email change did not start (error %+v)", started.Error)
	}
	for _, message := range messages.sent() {
		template, ok := message.template.(*controller.AuthEmailChangeCodeTemplate)
		if !ok {
			t.Fatalf("the email change mailed %T", message.template)
		}
		switch {
		case template.Current && message.userAuth == fixture.userAuth:
			change.currentCode = template.Code
		case !template.Current && message.userAuth == change.newEmail:
			change.newCode = template.Code
		}
	}
	if change.currentCode == "" || change.newCode == "" {
		t.Fatalf("the email change mailed %d messages, not a code to each address", len(messages.sent()))
	}
	return change
}

// The fixture account's email sign-ins at address.
func idempotencyUncoveredTestEmailSignIns(fixture *routeAccessDbFixture, address string) int {
	return idempotencyTestCount(fixture.ctx, `SELECT count(*) FROM network_user_auth_password WHERE user_id = $1 AND user_auth = $2`, fixture.userId, address)
}

// An email change confirmed with both codes and a key, and resent, is
// answered with the confirmation that made the change. Before the key the
// resend found the change ended and was answered no_change, "Start again",
// about a change that was made. A copy without the key runs as before.
func TestEmailChangeConfirmResentWithKeyAnswersTheChange(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		change := idempotencyUncoveredTestStartEmailChange(t, fixture)
		key := server.NewId().String()

		// sent and run; the answer is lost on the way back
		lost := fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), key, change.confirmBoth())
		// the transport's resend: the same bytes and key
		resent := fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), key, change.confirmBoth())

		requireResendAnsweredFirst(t, "/auth/email-change/confirm", lost, resent)
		confirmed := decodeIdempotencyTestAnswer[controller.AuthEmailChangeConfirmResult](t, "/auth/email-change/confirm", lost)
		if !confirmed.Complete || confirmed.Error != nil || confirmed.Email != change.newEmail {
			t.Fatalf("both codes did not make the change: %s", lost.Body.String())
		}
		if idempotencyUncoveredTestEmailSignIns(fixture, change.newEmail) != 1 || idempotencyUncoveredTestEmailSignIns(fixture, fixture.userAuth) != 0 {
			t.Fatal("the email sign-in is not the new address alone")
		}

		// without the key a copy runs, as before: the change ended when it was
		// made, so the copy finds none waiting
		keyless := decodeIdempotencyTestAnswer[controller.AuthEmailChangeConfirmResult](
			t, "/auth/email-change/confirm", fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), "", change.confirmBoth()),
		)
		if keyless.Error == nil || keyless.Error.Code != controller.AuthEmailChangeErrorCodeNoChange {
			t.Fatalf("a copy without the key was answered %+v, not no_change", keyless)
		}
	})
}

// A confirmation sent under a key that confirmed one code, with the other
// code, runs nothing and is refused 422: the second code stays unconfirmed,
// and confirms under a key of its own.
func TestEmailChangeConfirmUnderAKeyWithAnotherCodeRunsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		change := idempotencyUncoveredTestStartEmailChange(t, fixture)
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), key, map[string]any{"current_code": change.currentCode})
		other := fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), key, map[string]any{"new_code": change.newCode})

		confirmed := decodeIdempotencyTestAnswer[controller.AuthEmailChangeConfirmResult](t, "/auth/email-change/confirm", first)
		if first.Code != http.StatusOK || !confirmed.CurrentConfirmed || confirmed.NewConfirmed || confirmed.Error != nil {
			t.Fatalf("the current code was not confirmed alone: %d %s", first.Code, first.Body.String())
		}
		if other.Code != http.StatusUnprocessableEntity || !strings.Contains(other.Body.String(), "idempotency_key_reused") {
			t.Fatalf("another code under the key was answered %d %s, not 422", other.Code, other.Body.String())
		}
		var status controller.AuthEmailChangeStatusResult
		fixture.call(t, http.MethodGet, "/auth/email-change", fixture.root(), nil, http.StatusOK, &status)
		if !status.Pending || !status.CurrentConfirmed || status.NewConfirmed {
			t.Fatalf("the refused request ran: the change is %+v", status)
		}

		// the code it carried confirms under a key of its own
		own := decodeIdempotencyTestAnswer[controller.AuthEmailChangeConfirmResult](
			t, "/auth/email-change/confirm", fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), server.NewId().String(), map[string]any{"new_code": change.newCode}),
		)
		if !own.Complete || own.Error != nil {
			t.Fatalf("the new code under its own key was answered %+v", own)
		}
	})
}

// Two copies of one confirmation with both codes sent together, under two
// keys or none, are two operations: the change is made once, and each copy is
// answered that it is complete. Each waits at the account's row, where the
// change is made, until both do; the one that waited then finds the change
// made, and makes no second one (model.completeEmailChange).
func TestEmailChangeConfirmsSentTogetherMakeTheChangeOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				change := idempotencyUncoveredTestStartEmailChange(t, fixture)
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/auth/email-change/confirm", fixture.root(), key, change.confirmBoth())
					})
				}
				idempotencyMessageTestRunTogether(t, ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network_user WHERE user_id = $1 FOR UPDATE`, fixture.userId))
				}, requests)

				for _, answer := range answers {
					confirmed := decodeIdempotencyTestAnswer[controller.AuthEmailChangeConfirmResult](t, "/auth/email-change/confirm", answer)
					if answer.Code != http.StatusOK || !confirmed.Complete || confirmed.Error != nil || confirmed.Email != change.newEmail {
						t.Fatalf("keyed %t: a copy was answered %d %s", keyed, answer.Code, answer.Body.String())
					}
				}
				if idempotencyUncoveredTestEmailSignIns(fixture, change.newEmail) != 1 || idempotencyUncoveredTestEmailSignIns(fixture, fixture.userAuth) != 0 {
					t.Fatalf("keyed %t: the email sign-in is not the new address alone", keyed)
				}
				var status controller.AuthEmailChangeStatusResult
				fixture.call(t, http.MethodGet, "/auth/email-change", fixture.root(), nil, http.StatusOK, &status)
				if status.Pending {
					t.Fatalf("keyed %t: a change is still waiting after it was made", keyed)
				}
			}()
		}
	})
}

// Asks for the payout wallet disconnect code, without a key, and returns the
// code it mailed.
func idempotencyUncoveredTestDisconnectCode(t testing.TB, fixture *routeAccessDbFixture) string {
	t.Helper()
	messages := &idempotencyMessageTestSender{}
	defer idempotencyMessageTestSendWith(messages)()
	var sent idempotencyMessageTestDisconnectCode
	fixture.call(t, http.MethodPost, "/sn/wallet/disconnect-code", fixture.root(), map[string]any{}, http.StatusOK, &sent)
	if sent.Error != nil || len(messages.sent()) != 1 {
		t.Fatalf("the disconnect code was not sent (error %+v, %d sends)", sent.Error, len(messages.sent()))
	}
	template, ok := messages.sent()[0].template.(*controller.WalletDisconnectCodeTemplate)
	if !ok {
		t.Fatalf("the disconnect code mailed %T", messages.sent()[0].template)
	}
	return template.Code
}

// The payout wallet notices owed to the fixture's network.
func idempotencyUncoveredTestWalletNotices(fixture *routeAccessDbFixture) int {
	return idempotencyTestCount(fixture.ctx, `SELECT count(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`, fixture.networkId, model.SecurityPayoutWalletTemplateName)
}

// A payout wallet disconnect sent with its code and a key, and resent, is
// answered with the disconnect. Before the key the resend found the code used
// up and was answered code_expired, "Ask for a new one", about a wallet that
// was gone. A copy without the key runs as before.
func TestWalletDisconnectResentWithKeyAnswersTheDisconnect(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		idempotencyMessageTestConnectWallet(t, fixture)
		body := map[string]any{"code": idempotencyUncoveredTestDisconnectCode(t, fixture)}
		key := server.NewId().String()

		lost := fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), key, body)

		requireResendAnsweredFirst(t, "/sn/wallet/disconnect", lost, resent)
		disconnected := decodeIdempotencyTestAnswer[controller.SnWalletDisconnectResult](t, "/sn/wallet/disconnect", lost)
		if !disconnected.Disconnected || disconnected.Error != nil {
			t.Fatalf("the code did not disconnect the wallet: %s", lost.Body.String())
		}
		if model.HasDisconnectableStWallet(ctx, fixture.networkId) {
			t.Fatal("the network still has the wallet it disconnected")
		}
		if notices := idempotencyUncoveredTestWalletNotices(fixture); notices != 1 {
			t.Fatalf("a resent disconnect owed %d payout wallet notices, want one", notices)
		}

		// without the key a copy runs, as before: the disconnect used the code up
		keyless := decodeIdempotencyTestAnswer[controller.SnWalletDisconnectResult](
			t, "/sn/wallet/disconnect", fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), "", body),
		)
		if keyless.Disconnected || keyless.Error == nil || keyless.Error.Code != controller.SnWalletDisconnectErrorCodeCodeExpired {
			t.Fatalf("a copy without the key was answered %+v, not code_expired", keyless)
		}
	})
}

// Two copies of one disconnect sent together, under two keys or none, are two
// operations: the code is used up once, by the copy that disconnects the
// wallet, and the other is answered code_expired. No database lock orders
// them: the code's compare-and-delete in Redis decides
// (model.DisconnectStWallets), whatever order they run in.
func TestWalletDisconnectsSentTogetherDisconnectOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				idempotencyMessageTestConnectWallet(t, fixture)
				body := map[string]any{"code": idempotencyUncoveredTestDisconnectCode(t, fixture)}
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), key, body)
					})
				}
				idempotencyMessageTestRunAtOnce(t, requests)

				disconnectedCount := 0
				for _, answer := range answers {
					result := decodeIdempotencyTestAnswer[controller.SnWalletDisconnectResult](t, "/sn/wallet/disconnect", answer)
					switch {
					case answer.Code != http.StatusOK:
						t.Fatalf("keyed %t: a copy was answered %d %s", keyed, answer.Code, answer.Body.String())
					case result.Disconnected && result.Error == nil:
						disconnectedCount += 1
					case result.Error != nil && result.Error.Code == controller.SnWalletDisconnectErrorCodeCodeExpired:
					default:
						t.Fatalf("keyed %t: a copy was answered %s", keyed, answer.Body.String())
					}
				}
				if disconnectedCount != 1 {
					t.Fatalf("keyed %t: two copies of one code disconnected %d times, want once", keyed, disconnectedCount)
				}
				if model.HasDisconnectableStWallet(ctx, fixture.networkId) {
					t.Fatalf("keyed %t: the network still has the wallet", keyed)
				}
				if notices := idempotencyUncoveredTestWalletNotices(fixture); notices != 1 {
					t.Fatalf("keyed %t: two copies owed %d payout wallet notices, want one", keyed, notices)
				}
			}()
		}
	})
}

// Makes the database refuse every write of op (INSERT, UPDATE or DELETE) to
// table, as a failing database does: the statement raises, and the request
// that made it fails with a server error. Returns the fault's removal.
func idempotencyUncoveredTestFailWrites(ctx context.Context, op string, table string) func() {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE OR REPLACE FUNCTION synthetic_uncovered_fail_write() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'synthetic write fault';
			END;
			$$
		`))
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
			`CREATE TRIGGER synthetic_uncovered_fail_write BEFORE %s ON %s FOR EACH ROW EXECUTE FUNCTION synthetic_uncovered_fail_write()`,
			op,
			table,
		)))
	})
	return func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`DROP TRIGGER synthetic_uncovered_fail_write ON %s`, table)))
		})
	}
}

// A disconnect whose transaction fails, a server error, leaves its code to
// try again, and the retry with the code disconnects the wallet. The code
// used to be used up before the transaction, so the retry was answered
// code_expired, "Ask for a new one", and the wallet stayed connected.
func TestWalletDisconnectFailedInItsTransactionLeavesTheCodeToTryAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		idempotencyMessageTestConnectWallet(t, fixture)
		body := map[string]any{"code": idempotencyUncoveredTestDisconnectCode(t, fixture)}

		failed := func() *httptest.ResponseRecorder {
			// the wallet's removal fails in the disconnect's transaction
			defer idempotencyUncoveredTestFailWrites(ctx, "DELETE", "st_wallet")()
			return fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), "", body)
		}()
		if failed.Code < http.StatusInternalServerError {
			t.Fatalf("the disconnect whose transaction failed was answered %d %s", failed.Code, failed.Body.String())
		}
		if !model.HasDisconnectableStWallet(ctx, fixture.networkId) {
			t.Fatal("the disconnect whose transaction failed removed the wallet")
		}

		retry := fixture.serveKeyed(ctx, "/sn/wallet/disconnect", fixture.root(), "", body)
		retried := decodeIdempotencyTestAnswer[controller.SnWalletDisconnectResult](t, "/sn/wallet/disconnect", retry)
		if !retried.Disconnected || retried.Error != nil {
			t.Fatalf("the code was not left to try again: the retry was answered %d %s", retry.Code, retry.Body.String())
		}
		if model.HasDisconnectableStWallet(ctx, fixture.networkId) {
			t.Fatal("the retry did not remove the wallet")
		}
		if notices := idempotencyUncoveredTestWalletNotices(fixture); notices != 1 {
			t.Fatalf("a failed disconnect and its retry owed %d payout wallet notices, want one", notices)
		}
	})
}

// The networks there are.
func idempotencyUncoveredTestNetworks(ctx context.Context) int {
	return idempotencyTestCount(ctx, `SELECT count(*) FROM network`)
}

// A seedphrase sign-up: no sign-in method, so the server draws the network's
// name and makes its phrase.
func idempotencyUncoveredTestSeedphraseSignUp() map[string]any {
	return map[string]any{"terms": true}
}

// The created network of a 200 answer, with its token and phrase.
func idempotencyUncoveredTestCreated(t testing.TB, w *httptest.ResponseRecorder) *model.NetworkCreateResult {
	t.Helper()
	created := decodeIdempotencyTestAnswer[model.NetworkCreateResult](t, "/auth/network-create", w)
	if w.Code != http.StatusOK || created.Error != nil || created.Network == nil || created.Network.ByJwt == nil || created.Seedphrase == nil {
		t.Fatalf("the seedphrase sign-up made no network: %d %s", w.Code, w.Body.String())
	}
	return created
}

// A seedphrase sign-up resent with its key makes one network, and the resend
// is answered with it; the phrase in that answer signs in to it. Before the
// key the resend made a second network, and the phrase of the first, which
// nothing shows again, was lost with its answer. A copy without the key runs
// as before: a second sign-up.
func TestNetworkCreateSeedphraseResentWithKeyMakesOneNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyUncoveredTestNetworks(ctx)
		key := server.NewId().String()

		lost := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())
		resent := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())

		requireResendAnsweredFirst(t, "/auth/network-create", lost, resent)
		created := idempotencyUncoveredTestCreated(t, lost)
		if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
			t.Fatalf("a resent seedphrase sign-up made %d networks, want one", after-before)
		}
		login := fixture.seedphraseLogin(t, *created.Seedphrase)
		if login == nil {
			t.Fatal("the phrase in the answer does not sign in")
		}
		byJwt, err := session.ParseByJwt(ctx, login.ByJwt)
		if err != nil || byJwt.NetworkId != created.Network.NetworkId {
			t.Fatalf("the phrase in the answer signs in to another network (%v)", err)
		}

		// without the key a copy runs, as before: a second sign-up, with its
		// own network and phrase
		keyless := idempotencyUncoveredTestCreated(t, fixture.serveKeyed(ctx, "/auth/network-create", "", "", idempotencyUncoveredTestSeedphraseSignUp()))
		if keyless.Network.NetworkId == created.Network.NetworkId || *keyless.Seedphrase == *created.Seedphrase {
			t.Fatal("a copy without the key was answered with the keyed sign-up's network")
		}
		if after := idempotencyUncoveredTestNetworks(ctx); after != before+2 {
			t.Fatalf("a copy without the key made %d networks, want one more", after-before-1)
		}
	})
}

// A seedphrase sign-up resent with its key after Redis lost every record it
// held is answered with the first answer, kept in Postgres: one network, and
// the phrase in the answer signs in to it. In Redis, a record a failover lost
// let the resend run again and make a second network, and the first, with its
// phrase, was left to nobody.
func TestNetworkCreateKeyOutlivesALostRedisRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyUncoveredTestNetworks(ctx)
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())
		idempotencyDecisionTestLoseRedisRecords(ctx)
		resent := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())

		created := idempotencyUncoveredTestCreated(t, first)
		if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
			t.Errorf("a sign-up resent after Redis lost its records made %d networks, want one", after-before)
		}
		requireResendAnsweredFirst(t, "/auth/network-create", first, resent)
		login := fixture.seedphraseLogin(t, *created.Seedphrase)
		if login == nil {
			t.Fatal("the phrase in the first answer does not sign in")
		}
		byJwt, err := session.ParseByJwt(ctx, login.ByJwt)
		if err != nil || byJwt.NetworkId != created.Network.NetworkId {
			t.Fatalf("the phrase in the first answer signs in to another network (%v)", err)
		}
	})
}

// A seedphrase sign-up whose work after its network committed fails, in the
// model or in the controller, is answered with the network all the same, its
// phrase and its token, and its resend with the key gets that answer: one
// network, which the phrase signs in to. The failure answered a server error,
// which gave the key back, and the resend made a second network.
func TestNetworkCreateFailedAfterItsNetworkCommittedAnswersTheNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		for _, c := range []struct {
			// a write the sign-up makes after its network committed
			table string
			step  string
		}{
			{table: "audit_network_event", step: "the model's audit"},
			{table: "transfer_balance", step: "the controller's grant of the day's free data"},
		} {
			before := idempotencyUncoveredTestNetworks(ctx)
			key := server.NewId().String()

			first := func() *httptest.ResponseRecorder {
				defer idempotencyUncoveredTestFailWrites(ctx, "INSERT", c.table)()
				return fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())
			}()
			resent := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())

			if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
				t.Errorf("%s failed after the network committed, and the sign-up and its resend made %d networks, want one", c.step, after-before)
			}
			if first.Code != http.StatusOK {
				t.Fatalf("%s failed after the network committed, and the sign-up was answered %d %s", c.step, first.Code, first.Body.String())
			}
			created := idempotencyUncoveredTestCreated(t, first)
			requireResendAnsweredFirst(t, "/auth/network-create", first, resent)
			login := fixture.seedphraseLogin(t, *created.Seedphrase)
			if login == nil {
				t.Fatalf("%s failed: the phrase in the answer does not sign in", c.step)
			}
			if byJwt, err := session.ParseByJwt(ctx, login.ByJwt); err != nil || byJwt.NetworkId != created.Network.NetworkId {
				t.Fatalf("%s failed: the phrase in the answer signs in to another network (%v)", c.step, err)
			}
		}
	})
}

// Serves request with every insert into table paused in the database
// (idempotencyMessageTestPauseInserts) until the request waits there, runs
// whilePaused, then lets the insert go on, and returns the request's answer.
// A wait is bounded by the main pool's lock bound (server.PgLockTimeout), so
// the insert goes on as soon as whilePaused returns.
func idempotencyUncoveredTestPausedAtInsert(t testing.TB, ctx context.Context, table string, whilePaused func(), request func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	defer idempotencyMessageTestPauseInserts(t, ctx, table)()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := server.AcquireMaintenanceDbConn(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	holdTx, err := conn.Begin(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan *httptest.ResponseRecorder, 1)
	var worker sync.WaitGroup
	defer func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		_ = holdTx.Rollback(cleanupCtx)
		worker.Wait()
	}()
	idempotencyMessageTestHoldInserts(ctx)(holdTx)
	var holderPid int32
	server.Raise(holdTx.QueryRow(waitCtx, `SELECT pg_backend_pid()`).Scan(&holderPid))

	worker.Add(1)
	go func() {
		defer worker.Done()
		var answer *httptest.ResponseRecorder
		defer func() {
			answered <- answer
		}()
		server.HandleError(func() {
			answer = request()
		})
	}()
	for {
		var waitingCount int
		server.Raise(holdTx.QueryRow(
			waitCtx,
			`SELECT count(*) FROM pg_locks WHERE NOT granted AND $1::int = ANY(pg_blocking_pids(pid))`,
			holderPid,
		).Scan(&waitingCount))
		if waitingCount == 1 {
			break
		}
		select {
		case answer := <-answered:
			if answer == nil {
				t.Fatalf("the request failed before it met its insert into %s", table)
			}
			t.Fatalf("the request was answered %d %s before it met its insert into %s", answer.Code, answer.Body.String(), table)
		case <-waitCtx.Done():
			t.Fatalf("the request never met its insert into %s: %v", table, waitCtx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	whilePaused()
	server.Raise(holdTx.Rollback(waitCtx))
	answer := <-answered
	if answer == nil {
		t.Fatalf("the request failed after it met its insert into %s", table)
	}
	return answer
}

// A seedphrase sign-up whose client leaves once its network committed, as a
// transport that resent the sign-up on another route leaves the first, still
// finishes: its work after the commit runs on a context of its own, so it is
// answered with the network, its phrase and its token, and the resend with
// its key gets that answer. That work ran on the request's context, so the
// client's leaving failed it, the answer was a server error, which gave the
// key back, and the resend made a second network.
func TestNetworkCreateWhoseClientLeftAfterItsCommitFinishesTheSignUp(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyUncoveredTestNetworks(ctx)
		key := server.NewId().String()
		requestCtx, leave := context.WithCancel(ctx)
		defer leave()

		// the sign-up's first write after its network committed, the audit,
		// waits until the client left
		first := idempotencyUncoveredTestPausedAtInsert(t, ctx, "audit_network_event", leave, func() *httptest.ResponseRecorder {
			return fixture.serveKeyed(requestCtx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())
		})
		resent := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())

		if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
			t.Errorf("a sign-up whose client left after the commit, and its resend, made %d networks, want one", after-before)
		}
		// a handler that wrote nothing leaves the recorder's 200 and no body
		if first.Code != http.StatusOK || first.Body.Len() == 0 {
			t.Fatalf("a sign-up whose client left after the commit was answered %d %q", first.Code, first.Body.String())
		}
		created := idempotencyUncoveredTestCreated(t, first)
		requireResendAnsweredFirst(t, "/auth/network-create", first, resent)
		if audits := idempotencyTestCount(ctx, `SELECT count(*) FROM audit_network_event WHERE network_id = $1 AND event_type = $2`, created.Network.NetworkId, model.AuditEventTypeNetworkCreated); audits != 1 {
			t.Errorf("the audit of a sign-up whose client left was written %d times, want once", audits)
		}
		login := fixture.seedphraseLogin(t, *created.Seedphrase)
		if login == nil {
			t.Fatal("the phrase in the answer does not sign in")
		}
		if byJwt, err := session.ParseByJwt(ctx, login.ByJwt); err != nil || byJwt.NetworkId != created.Network.NetworkId {
			t.Fatalf("the phrase in the answer signs in to another network (%v)", err)
		}
	})
}

// The body of a sign-up is part of its record key: another body under the
// key is a sign-up of its own, which runs and is never answered with the
// first's network and phrase, and the first body under the key is still
// answered with the first's.
func TestNetworkCreateUnderAKeyWithAnotherBodyIsItsOwnSignUp(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyUncoveredTestNetworks(ctx)
		key := server.NewId().String()
		other := idempotencyUncoveredTestSeedphraseSignUp()
		other["product_updates"] = false

		first := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())
		another := fixture.serveKeyed(ctx, "/auth/network-create", "", key, other)
		again := fixture.serveKeyed(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp())

		firstCreated := idempotencyUncoveredTestCreated(t, first)
		anotherCreated := idempotencyUncoveredTestCreated(t, another)
		if anotherCreated.Network.NetworkId == firstCreated.Network.NetworkId || another.Header().Get("Idempotent-Replayed") != "" {
			t.Fatalf("another body under the key was answered with the first sign-up's network: %s", another.Body.String())
		}
		requireResendAnsweredFirst(t, "/auth/network-create", first, again)
		if again.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatal("the first body under the key was not answered from the record")
		}
		if after := idempotencyUncoveredTestNetworks(ctx); after != before+2 {
			t.Fatalf("two bodies under one key made %d networks, want two", after-before)
		}
	})
}

// An email sign-up's copy that arrives while the first copy is still running,
// held in its verification code's send, waits for it and gets its answer: one
// network, one code mailed. The first copy is released once the copy found
// the key held (with the key's record), or once the copy returned (without
// it, refused because the first copy took the name), so the order is fixed
// either way.
func TestNetworkCreateCopyInFlightMakesOneNetwork(t *testing.T) {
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
		defer idempotencyMessageTestSendWith(sender)()
		before := idempotencyUncoveredTestNetworks(ctx)
		key := server.NewId().String()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[:16]
		body := map[string]any{
			"user_name":          "synthetic",
			"user_auth":          fmt.Sprintf("signup-%s@example.com", suffix),
			"password":           "synthetic-password-" + suffix,
			"network_name":       "signup-" + suffix,
			"terms":              true,
			"verify_use_numeric": true,
		}

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			first <- fixture.serveKeyed(ctx, "/auth/network-create", "", key, body)
		}()
		select {
		case <-sender.entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never reached its verification send")
		}
		copied := fixture.serveKeyed(idempotencyTestHold(ctx, release), "/auth/network-create", "", key, body)
		release()
		firstAnswer := <-first

		requireResendAnsweredFirst(t, "/auth/network-create", firstAnswer, copied)
		created := decodeIdempotencyTestAnswer[model.NetworkCreateResult](t, "/auth/network-create", firstAnswer)
		if created.Error != nil || created.Network == nil || created.VerificationRequired == nil {
			t.Fatalf("the email sign-up made no network waiting on its verification: %s", firstAnswer.Body.String())
		}
		if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
			t.Fatalf("two copies of one sign-up made %d networks, want one", after-before)
		}
		if count := sender.sends(); count != 1 {
			t.Fatalf("two copies of one sign-up mailed %d codes, want one", count)
		}
	})
}

// The sign-ups an address bucket made today, in its budget
// (server.CheckNetworkCreateIpRateLimit).
func idempotencyUncoveredTestSignUpAttempts(t testing.TB, ctx context.Context, remoteAddr string) int {
	t.Helper()
	client, err := server.NewRateLimitClient(remoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	clientIpHash := client.IpHash()
	return idempotencyTestCount(ctx, `SELECT count(*) FROM network_create_attempt WHERE client_address_hash = $1`, clientIpHash[:])
}

// Two copies of one seedphrase sign-up sent together, under two keys or none,
// from an address bucket with room for one more sign-up today, are two
// operations: one makes a network, and the budget refuses the other, 429. Each
// waits at its record of the sign-up, after it counted the day's, until both
// do. Both copies used to count before either recorded, so both passed, and
// the bucket made six sign-ups of its day's five.
func TestNetworkCreatesSentTogetherKeepTheAddressBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		for _, c := range []struct {
			keyed bool
			// a documentation address, one bucket per case
			remoteAddr string
		}{
			{keyed: true, remoteAddr: "203.0.113.9:41001"},
			{keyed: false, remoteAddr: "198.51.100.20:41003"},
		} {
			// the bucket's day spent but for one sign-up, as sign-ups before
			// these spent it
			primingSession := session.NewLocalClientSession(ctx, c.remoteAddr, nil)
			for i := 0; i < model.NetworkCreateDailyLimit-1; i += 1 {
				if err := model.CheckNetworkCreateRateLimit(ctx, primingSession); err != nil {
					t.Fatalf("keyed %t: priming sign-up %d was refused: %v", c.keyed, i+1, err)
				}
			}
			primingSession.Cancel()
			before := idempotencyUncoveredTestNetworks(ctx)
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(c.keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyedFrom(ctx, "/auth/network-create", "", key, idempotencyUncoveredTestSeedphraseSignUp(), c.remoteAddr, "")
				})
			}
			idempotencyMessageTestRunTogetherAtInsert(t, ctx, "network_create_attempt", requests)

			createdCount, refusedCount := 0, 0
			for _, answer := range answers {
				switch answer.Code {
				case http.StatusOK:
					idempotencyUncoveredTestCreated(t, answer)
					createdCount += 1
				case http.StatusTooManyRequests:
					refusedCount += 1
				default:
					t.Fatalf("keyed %t: a copy was answered %d %s", c.keyed, answer.Code, answer.Body.String())
				}
			}
			if createdCount != 1 || refusedCount != 1 {
				t.Fatalf("keyed %t: two copies sent together with room for one made %d networks, and %d were refused", c.keyed, createdCount, refusedCount)
			}
			if after := idempotencyUncoveredTestNetworks(ctx); after != before+1 {
				t.Fatalf("keyed %t: two copies sent together made %d networks, want one", c.keyed, after-before)
			}
			if attempts := idempotencyUncoveredTestSignUpAttempts(t, ctx, c.remoteAddr); attempts != model.NetworkCreateDailyLimit {
				t.Fatalf("keyed %t: the bucket recorded %d sign-ups of its day's %d", c.keyed, attempts, model.NetworkCreateDailyLimit)
			}
		}
	})
}

// A network whose admin signs in with no email, as a seedphrase or a wallet
// network does, so its product updates tick asks for an address. Returns its
// id, its admin and its token.
func idempotencyUncoveredTestNetworkWithoutEmailLogin(t testing.TB, ctx context.Context) (server.Id, server.Id, string) {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("noemail%s", strings.ReplaceAll(networkId.String(), "-", "")[:12])
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = NULL WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_sso WHERE user_id = $1`, userId))
	})
	if model.NetworkHasEmailLogin(ctx, networkId) {
		t.Fatal("the network still has an email login")
	}
	return networkId, userId, "Bearer " + session.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign()
}

// The settings screen's change: the tick on with an address and its consent.
func idempotencyUncoveredTestProductUpdatesEmail(email string) map[string]any {
	return map[string]any{
		"product_updates":       true,
		"product_updates_email": email,
		"consent": map[string]any{
			"text_version": "product_updates_email_1",
			"platform":     "android",
			"app_version":  "2026.12.12-1",
			"locale":       "en-US",
			"surface":      "settings",
		},
	}
}

// The consents of the address the network recorded, live or ended.
func idempotencyUncoveredTestConsents(ctx context.Context, networkId server.Id, email string) int {
	return idempotencyTestCount(ctx, `SELECT count(*) FROM network_product_updates_email WHERE network_id = $1 AND lower(email) = lower($2)`, networkId, email)
}

// A product updates address set with a key, and resent after its
// confirmation went out, is answered with the first answer: the consent is
// recorded and its confirmation mailed once. Before the key the resend was
// answered rate_limited, as if the address had been asked for too often. A
// copy without the key runs as before, and is answered rate_limited.
func TestPreferencesSetResentWithKeyAnswersTheFirst(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		messages := &idempotencyMessageTestSender{}
		defer idempotencyMessageTestSendWith(messages)()
		networkId, userId, authorization := idempotencyUncoveredTestNetworkWithoutEmailLogin(t, ctx)
		email := fmt.Sprintf("reader-%s@example.com", server.NewId())
		body := idempotencyUncoveredTestProductUpdatesEmail(email)
		key := server.NewId().String()

		lost := fixture.serveKeyed(ctx, "/preferences/set-preferences", authorization, key, body)
		// the confirmation goes out, as the task the change scheduled sends it
		consent := model.GetLatestProductUpdatesEmail(ctx, networkId)
		if consent == nil || !strings.EqualFold(consent.Email, email) {
			t.Fatalf("the change recorded no consent of the address: %s", lost.Body.String())
		}
		taskSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
		sendResult, err := controller.SendProductUpdatesEmailConfirmation(&controller.SendProductUpdatesEmailConfirmationArgs{ConsentId: consent.ConsentId}, taskSession)
		if err != nil || sendResult.Outcome != "sent" {
			t.Fatalf("the confirmation was not sent: %+v %v", sendResult, err)
		}
		resent := fixture.serveKeyed(ctx, "/preferences/set-preferences", authorization, key, body)

		requireResendAnsweredFirst(t, "/preferences/set-preferences", lost, resent)
		set := decodeIdempotencyTestAnswer[model.AccountPreferencesSetResult](t, "/preferences/set-preferences", lost)
		if set.Error != nil || set.Preferences == nil || !set.Preferences.ProductUpdates {
			t.Fatalf("the change was refused: %s", lost.Body.String())
		}
		if consents := idempotencyUncoveredTestConsents(ctx, networkId, email); consents != 1 {
			t.Fatalf("a resent change recorded %d consents of the address, want one", consents)
		}
		if count := len(messages.sent()); count != 1 {
			t.Fatalf("a resent change mailed %d confirmations, want one", count)
		}

		// without the key a copy runs, as before: the address waits for the
		// confirmation that just went out, and another is refused for a minute
		keyless := decodeIdempotencyTestAnswer[model.AccountPreferencesSetResult](
			t, "/preferences/set-preferences", fixture.serveKeyed(ctx, "/preferences/set-preferences", authorization, "", body),
		)
		if keyless.Error == nil || keyless.Error.Code != "rate_limited" {
			t.Fatalf("a copy without the key was answered %+v, not rate_limited", keyless)
		}
		if consents := idempotencyUncoveredTestConsents(ctx, networkId, email); consents != 1 {
			t.Fatalf("a copy without the key recorded %d consents of the address, want one", consents)
		}
	})
}

// Two copies of one product updates address sent together, under two keys or
// none, are two operations: the first records the address's consent, and the
// second finds it waiting and has its confirmation mailed again, as a second
// operation does. Each waits at its record of the consent, or behind the
// other, until both do. Both copies used to read the consents before either
// recorded one: for a first address the second copy's record then met the
// first's and was answered with a server error, and over another address
// waiting it recorded a second consent of the address, which replaced the
// first and voided its confirmation link.
func TestPreferencesSetsSentTogetherRecordOneConsent(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		defer idempotencyMessageTestSendWith(&idempotencyMessageTestSender{})()
		for _, c := range []struct {
			keyed bool
			// another address waits for its confirmation
			replacing bool
		}{
			{keyed: true, replacing: false},
			{keyed: false, replacing: false},
			{keyed: true, replacing: true},
			{keyed: false, replacing: true},
		} {
			networkId, _, authorization := idempotencyUncoveredTestNetworkWithoutEmailLogin(t, ctx)
			if c.replacing {
				var set model.AccountPreferencesSetResult
				fixture.call(t, http.MethodPost, "/preferences/set-preferences", authorization, idempotencyUncoveredTestProductUpdatesEmail(fmt.Sprintf("earlier-%s@example.com", server.NewId())), http.StatusOK, &set)
				if set.Error != nil {
					t.Fatalf("keyed %t: the earlier address was refused: %+v", c.keyed, set.Error)
				}
			}
			email := fmt.Sprintf("reader-%s@example.com", server.NewId())
			body := idempotencyUncoveredTestProductUpdatesEmail(email)
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(c.keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyed(ctx, "/preferences/set-preferences", authorization, key, body)
				})
			}
			idempotencyMessageTestRunTogetherAtInsert(t, ctx, "network_product_updates_email", requests)

			for _, answer := range answers {
				if answer.Code != http.StatusOK {
					t.Fatalf("keyed %t, replacing %t: a copy was answered %d %s", c.keyed, c.replacing, answer.Code, answer.Body.String())
				}
				set := decodeIdempotencyTestAnswer[model.AccountPreferencesSetResult](t, "/preferences/set-preferences", answer)
				if set.Error != nil && set.Error.Code != "rate_limited" {
					t.Fatalf("keyed %t, replacing %t: a copy was answered %s", c.keyed, c.replacing, answer.Body.String())
				}
			}
			if consents := idempotencyUncoveredTestConsents(ctx, networkId, email); consents != 1 {
				t.Fatalf("keyed %t, replacing %t: two copies recorded %d consents of the address, want one", c.keyed, c.replacing, consents)
			}
			live := model.GetLatestProductUpdatesEmail(ctx, networkId)
			if live == nil || !live.Live() || !strings.EqualFold(live.Email, email) {
				t.Fatalf("keyed %t, replacing %t: the address is not the live consent: %+v", c.keyed, c.replacing, live)
			}
			if lives := idempotencyTestCount(ctx, `SELECT count(*) FROM network_product_updates_email WHERE network_id = $1 AND end_time IS NULL`, networkId); lives != 1 {
				t.Fatalf("keyed %t, replacing %t: %d live consents, want one", c.keyed, c.replacing, lives)
			}
		}
	})
}
