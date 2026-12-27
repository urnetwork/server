package controller

// The move of a Google Play purchase whose account is gone
// (play_purchase_move_controller.go) against the test database: the window and its
// Pro, what is credited after the move and what is not, and everything that keeps a
// purchase current after its account changed (the webhook, the renewal poll, the
// reconciler, a voided order, the purchase that goes on from it). The endpoint's
// answers are in play_purchase_move_test.go.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type playMoveDbEnv struct {
	*playWebhookTestEnv
	ctx context.Context
	t   testing.TB
}

func newPlayMoveDbEnv(t testing.TB, ctx context.Context) *playMoveDbEnv {
	setPlayTestProcessEnv(t)
	setProCycleTestData(t, 10*model.Tib)
	previousHasCredentials := playReconcileHasCredentials
	playReconcileHasCredentials = func() bool { return true }
	t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })
	return &playMoveDbEnv{playWebhookTestEnv: newPlayWebhookTestEnv(t, playRevokeTestSupporterSkus()), ctx: ctx, t: t}
}

// buy is a monthly purchase of networkId, paid by orderId up to expiryTime.
func (self *playMoveDbEnv) buy(networkId server.Id, purchaseToken string, orderId string, startTime time.Time, expiryTime time.Time) *PlaySubscription {
	sub := playTestSubscription(networkId, "supporter_monthly", startTime, expiryTime)
	sub.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	sub.LineItems[0].LatestSuccessfulOrderId = orderId
	sub.LatestOrderId = orderId
	self.subscriptions[purchaseToken] = sub
	return sub
}

func (self *playMoveDbEnv) args(networkId server.Id, purchaseToken string) *PlaySubscriptionRenewalArgs {
	return &PlaySubscriptionRenewalArgs{
		NetworkId:      networkId,
		PackageName:    self.packageName,
		SubscriptionId: "supporter_monthly",
		PurchaseToken:  purchaseToken,
	}
}

// poll is the scheduled renewal poll of networkId
func (self *playMoveDbEnv) poll(networkId server.Id, purchaseToken string) *PlaySubscriptionRenewalResult {
	self.t.Helper()
	result, err := PlaySubscriptionRenewal(self.args(networkId, purchaseToken), session.Testing_CreateClientSession(self.ctx, nil))
	connect.AssertEqual(self.t, err, nil)
	return result
}

func (self *playMoveDbEnv) notify(purchaseToken string) {
	self.t.Helper()
	_, err := PlayWebhook(self.webhookArgs(self.t, "supporter_monthly", purchaseToken), session.Testing_CreateClientSession(self.ctx, nil))
	connect.AssertEqual(self.t, err, nil)
}

// refund is Google's notification of a voided order
func (self *playMoveDbEnv) refund(purchaseToken string, orderId string) {
	self.t.Helper()
	data, err := json.Marshal(&PlayRtdnMessage{
		Version:     "1.0",
		PackageName: self.packageName,
		VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{
			PurchaseToken: purchaseToken,
			OrderId:       orderId,
			ProductType:   1,
			RefundType:    1,
		},
	})
	connect.AssertEqual(self.t, err, nil)
	_, err = PlayWebhook(
		&PlayWebhookArgs{Message: &PlayWebhookMessage{Data: base64.StdEncoding.EncodeToString(data)}},
		session.Testing_CreateClientSession(self.ctx, nil),
	)
	connect.AssertEqual(self.t, err, nil)
}

func (self *playMoveDbEnv) report(clientSession *session.ClientSession, purchaseToken string) string {
	self.t.Helper()
	result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{
		ProductId:     "supporter_monthly",
		PurchaseToken: purchaseToken,
	}, clientSession)
	connect.AssertEqual(self.t, err, nil)
	return result.Status
}

// plan is what the purchase gives the network now
type playMoveDbPlan struct {
	OpenWindows int
	Pro         bool
	Revenue     model.NanoCents
}

func (self *playMoveDbEnv) plan(networkId server.Id, purchaseToken string) playMoveDbPlan {
	return playMoveDbPlan{
		OpenWindows: playVoidedTestOpenWindows(self.ctx, networkId, purchaseToken),
		Pro:         model.IsProNetworkFresh(self.ctx, networkId),
		Revenue:     appleMoveDbRevenue(self.ctx, networkId),
	}
}

// gone is an account nobody can open any more: deleted, or a guest whose phone is lost.
// before runs while it is still there. A deletion turns off the renewal of the Play
// purchases it knows, and leaves what is paid.
func (self *playMoveDbEnv) gone(deleted bool, purchaseToken string, before func(networkId server.Id)) server.Id {
	self.t.Helper()
	networkId, _ := appleMoveDbGuest(self.ctx, server.NowUtc())
	before(networkId)
	if deleted {
		removal := model.RemoveNetworkWithStoreSnapshot(self.ctx, networkId, nil, &model.RemoveNetworkStoreSnapshot{
			PlayPurchaseTokens: []string{purchaseToken},
		})
		connect.AssertEqual(self.t, removal.Outcome, model.RemoveNetworkRemoved)
		self.subscriptions[purchaseToken].SubscriptionState = "SUBSCRIPTION_STATE_CANCELED"
	}
	return networkId
}

// what supporter_monthly's one charge records
var playMoveDbCharge = model.UsdToNanoCents(5.0 * (1 - 0.3))

// A purchase that was credited to a deleted account, or to a guest whose phone is
// lost, is restored from another one. Its window moves with no
// second revenue, and from then on everything that names the old account reaches the
// new one: the next charge's webhook, the poll that was scheduled for the old account,
// and the reconciler.
func TestPlayRestoreMovesAGoneAccountsPurchaseDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)

		for _, deleted := range []bool{true, false} {
			purchaseToken := "play-move-" + server.NewId().String()
			orderId := "GPA.0000-0000-0000-" + server.NewId().String()
			goneNetworkId := env.gone(deleted, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, orderId, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
			})

			clientSession, networkId := verifyTestSession(ctx, t, map[bool]string{true: "playmovedeleted", false: "playmoveguest"}[deleted])
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, goneNetworkId), false)
			connect.AssertEqual(
				t,
				countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketGoogle, model.PaymentReconcileActionSubscriptionMoved, purchaseToken),
				1,
			)

			// once
			otherSession, otherNetworkId := verifyTestSession(ctx, t, map[bool]string{true: "playmoveotherone", false: "playmoveothertwo"}[deleted])
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, env.report(otherSession, purchaseToken), VerifyPurchaseStatusWrongNetwork)
			connect.AssertEqual(t, env.plan(otherNetworkId, purchaseToken), playMoveDbPlan{})
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})

			// the poll of the old account finds nothing to credit
			connect.AssertEqual(t, env.poll(goneNetworkId, purchaseToken).Renewed, false)
			env.reconcile()
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})

			// the next charge, which still names the old account
			env.buy(goneNetworkId, purchaseToken, orderId+"..0", now.Add(-20*24*time.Hour), now.Add(40*24*time.Hour))
			env.notify(purchaseToken)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken).Revenue, playMoveDbCharge)
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
			// and the one after it, found by the old account's poll
			env.buy(goneNetworkId, purchaseToken, orderId+"..1", now.Add(-20*24*time.Hour), now.Add(70*24*time.Hour))
			connect.AssertEqual(t, env.poll(goneNetworkId, purchaseToken).Renewed, true)
			env.notify(purchaseToken)
			env.reconcile()
			connect.AssertEqual(t, env.plan(networkId, purchaseToken).Revenue, 2*playMoveDbCharge)
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, goneNetworkId), false)

			// a refund ends the window where it is now
			env.refund(purchaseToken, orderId+"..1")
			connect.AssertEqual(t, env.plan(networkId, purchaseToken).Pro, false)
			connect.AssertEqual(t, env.poll(goneNetworkId, purchaseToken).Renewed, false)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken).Pro, false)
		}
	})
}

// reconcile runs the Google reconciliation, which finds nothing to repair.
func (self *playMoveDbEnv) reconcile() {
	self.t.Helper()
	result, err := RunPaymentReconciliationWithOptions(
		reconcileTestSession(self.t, self.ctx),
		&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}},
	)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, result.Errors, 0)
	connect.AssertEqual(self.t, result.Credited, 0)
}

// Google refunds the order and leaves the purchase ACTIVE, so nothing in its answer
// says so, before or after its account is gone. The restore opens nothing: the period
// was paid back. The plan moves all the same, and its next charge is the new account's.
func TestPlayRestoreAfterARefundOpensNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)

		for _, gone := range []struct {
			name          string
			deleted       bool
			refundedAfter bool
		}{
			{"playrefunddeleted", true, false},
			{"playrefundguest", false, false},
			{"playrefundafterdeleted", true, true},
			{"playrefundafterguest", false, true},
		} {
			purchaseToken := "play-refunded-" + server.NewId().String()
			orderId := "GPA.0000-0000-0000-" + server.NewId().String()
			goneNetworkId := env.gone(gone.deleted, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, orderId, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
				if !gone.refundedAfter {
					env.refund(purchaseToken, orderId)
					connect.AssertEqual(t, env.plan(networkId, purchaseToken).Pro, false)
				}
			})
			if gone.refundedAfter {
				env.refund(purchaseToken, orderId)
			}

			clientSession, networkId := verifyTestSession(ctx, t, gone.name)
			for range 2 {
				connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusAlreadyCredited)
				env.notify(purchaseToken)
				env.reconcile()
				connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{})
				// and nothing is left open that a later path could find
				connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
			}

			env.buy(goneNetworkId, purchaseToken, orderId+"..0", now.Add(-20*24*time.Hour), now.Add(40*24*time.Hour))
			env.notify(purchaseToken)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true, Revenue: playMoveDbCharge})
		}
	})
}

// A plan moved to an account that is deleted in turn, and its order is refunded after
// that. The next account to restore it gets nothing of the refunded period.
func TestPlayRestoreAfterARefundOfAMovedPlanOpensNothingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		purchaseToken := "play-moved-refunded"
		orderId := "GPA.0000-0000-0000-90001"
		env.gone(true, purchaseToken, func(networkId server.Id) {
			env.buy(networkId, purchaseToken, orderId, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
			connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
		})
		movedNetworkId := env.gone(true, purchaseToken, func(networkId server.Id) {
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})
		})
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, movedNetworkId, purchaseToken), 1)
		env.refund(purchaseToken, orderId)

		clientSession, networkId := verifyTestSession(ctx, t, "playmovedrefundedlast")
		connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{})
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, movedNetworkId, purchaseToken), 0)
	})
}

// A poll was running for the deleted account while its plan moved: the poll the move
// scheduled merges into it, and it finds its account deleted. The new account gets a
// poll all the same, and the poll of a plan that didn't move ends.
func TestPlayPollThatRanDuringAMoveGoesOnForTheNewAccountDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		for _, moved := range []bool{true, false} {
			purchaseToken := "play-poll-" + server.NewId().String()
			goneNetworkId := env.gone(true, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, "GPA.0000-0000-0000-"+server.NewId().String(), now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
			})
			args := env.args(goneNetworkId, purchaseToken)
			wantNetworkId, wantPolls := goneNetworkId, 0
			if moved {
				clientSession, networkId := verifyTestSession(ctx, t, "playpollmoved")
				connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
				wantNetworkId, wantPolls = networkId, 1
			}
			server.Tx(ctx, func(tx server.PgTx) {
				// the running poll holds the purchase's one task until its post
				server.RaisePgResult(tx.Exec(
					ctx,
					`DELETE FROM pending_task WHERE run_once_key = $1`,
					playRenewalPollRunOnce(purchaseToken).String(),
				))
				server.Raise(PlaySubscriptionRenewalPost(
					args,
					&PlaySubscriptionRenewalResult{NetworkDeleted: true},
					session.Testing_CreateClientSession(ctx, nil),
					tx,
				))
			})
			polls, _ := countScheduledPlayRenewals(t, ctx, purchaseToken)
			connect.AssertEqual(t, polls, wantPolls)
			connect.AssertEqual(t, args.NetworkId, wantNetworkId)
		}
	})
}

// A purchase from before a renewal kept its paid end, credited on an account that is
// gone. An open window tells how far it is paid, and moves. One that has ended tells
// nothing: a refund can have cut it short, so the period Google names now may be the
// one that was credited, and a payment is not credited twice. A hold that is still open
// beside it pays for nothing and tells nothing either. In each case the next charge is
// credited once.
func TestPlayRestoreOfAPurchaseCreditedBeforePaidEndsWereKeptDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)

		for _, credit := range []struct {
			name  string
			ended bool
			held  bool
		}{
			{"playbeforeopen", false, false},
			{"playbeforeended", true, false},
			{"playbeforeheld", true, true},
		} {
			ended := credit.ended
			purchaseToken := "play-before-" + server.NewId().String()
			orderId := "GPA.0000-0000-0000-" + server.NewId().String()
			goneNetworkId := env.gone(false, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, orderId, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE subscription_renewal SET paid_end_time = NULL WHERE network_id = $1`,
						networkId,
					))
				})
				if ended {
					ended := model.EndReconciledEntitlementForPurchaseToken(ctx, model.SubscriptionMarketGoogle, purchaseToken, now.Add(-time.Hour))
					connect.AssertEqual(t, ended, []server.Id{networkId})
				}
				connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), !ended)
				if credit.held {
					server.Raise(model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
						NetworkId:          networkId,
						SubscriptionType:   model.SubscriptionTypeSupporter,
						StartTime:          now.Add(-time.Hour),
						EndTime:            now.Add(24 * time.Hour),
						PurchaseToken:      purchaseToken,
						SubscriptionMarket: model.SubscriptionMarketGoogle,
					}))
				}
			})

			clientSession, networkId := verifyTestSession(ctx, t, credit.name)
			want := playMoveDbPlan{OpenWindows: 1, Pro: true}
			wantStatus := VerifyPurchaseStatusCredited
			if ended {
				want = playMoveDbPlan{}
				wantStatus = VerifyPurchaseStatusAlreadyCredited
			}
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), wantStatus)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), want)
			// nobody can tell whether it was credited: support is told, once
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusAlreadyCredited)
			records := countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketGoogle, model.PaymentReconcileActionCreditUnfulfillable, purchaseToken)
			connect.AssertEqual(t, records, map[bool]int{true: 1, false: 0}[ended])
			env.notify(purchaseToken)
			env.reconcile()
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), want)

			env.buy(goneNetworkId, purchaseToken, orderId+"..0", now.Add(-20*24*time.Hour), now.Add(40*24*time.Hour))
			for range 2 {
				env.notify(purchaseToken)
				connect.AssertEqual(t, env.plan(networkId, purchaseToken).Revenue, playMoveDbCharge)
				connect.AssertEqual(t, env.plan(networkId, purchaseToken).Pro, true)
			}
		}
	})
}

// A purchase that Google charged and that never reached its account, as when the
// account was deleted before the notification came. The restore credits it, once.
func TestPlayRestoreCreditsAnUncreditedPurchaseOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		purchaseToken := "play-uncredited-" + server.NewId().String()
		env.gone(true, purchaseToken, func(networkId server.Id) {
			env.buy(networkId, purchaseToken, "GPA.0000-0000-0000-50001", now.Add(-time.Hour), now.Add(30*24*time.Hour))
		})

		clientSession, networkId := verifyTestSession(ctx, t, "playuncredited")
		for _, status := range []string{VerifyPurchaseStatusCredited, VerifyPurchaseStatusAlreadyCredited} {
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), status)
			env.notify(purchaseToken)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true, Revenue: playMoveDbCharge})
		}
	})
}

// Someone else's token: the account it names can be reached, or was never one of ours,
// or gets a sign-in while the restore waits for it. The purchase stays where it is.
func TestPlayRestoreKeepsAnotherAccountsPurchaseDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		clientSession, networkId := verifyTestSession(ctx, t, "playnotyours")
		kept := func(name string, purchaseToken string, status string) {
			t.Helper()
			if status != VerifyPurchaseStatusWrongNetwork {
				t.Errorf("%s: answered %s, want wrong_network", name, status)
			}
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{})
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, model.GetPlayPurchaseMoveInTx(tx, ctx, purchaseToken) == nil, true)
			})
		}

		_, liveNetworkId := verifyTestSession(ctx, t, "playliveowner")
		env.buy(liveNetworkId, "play-live", "GPA.0000-0000-0000-60001", now.Add(-time.Hour), now.Add(30*24*time.Hour))
		connect.AssertEqual(t, env.poll(liveNetworkId, "play-live").Renewed, true)
		kept("an account with a sign-in", "play-live", env.report(clientSession, "play-live"))
		connect.AssertEqual(t, env.plan(liveNetworkId, "play-live").Pro, true)

		unknownNetworkId := server.NewId()
		env.buy(unknownNetworkId, "play-unknown", "GPA.0000-0000-0000-60002", now.Add(-time.Hour), now.Add(30*24*time.Hour))
		kept("a network that was never deleted", "play-unknown", env.report(clientSession, "play-unknown"))

		// a sign-in that is being added holds the guest's locks. The restore waits for
		// it, and then finds it.
		guestNetworkId, guestUserId := appleMoveDbGuest(ctx, now)
		env.buy(guestNetworkId, "play-signing-in", "GPA.0000-0000-0000-60003", now.Add(-time.Hour), now.Add(30*24*time.Hour))
		connect.AssertEqual(t, env.poll(guestNetworkId, "play-signing-in").Renewed, true)
		reported := make(chan error, 1)
		var status string
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network_user WHERE user_id = $1 FOR UPDATE`, guestUserId))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_user_auth_password (user_id, user_auth, auth_type, password_hash, password_salt, verified)
					VALUES ($1, 'signing-in@fixture.example', 'email', '\x00', '\x00', true)
				`,
				guestUserId,
			))
			go func() {
				result, err := VerifyPlayPurchase(&VerifyPlayPurchaseArgs{PurchaseToken: "play-signing-in"}, clientSession)
				if err == nil {
					status = result.Status
				}
				reported <- err
			}()
			select {
			case err := <-reported:
				t.Errorf("answered (%v) while the sign-in was being added", err)
				reported <- err
			case <-time.After(time.Second):
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		connect.AssertEqual(t, <-reported, nil)
		kept("a guest that got a sign-in", "play-signing-in", status)
		connect.AssertEqual(t, env.plan(guestNetworkId, "play-signing-in").Pro, true)
	})
}

// Support keeps a refunded plan's window with a goodwill marker, and the plan then
// moves, also from a deleted account. The days were given to the person, for this plan:
// window and marker go with it, and the old account keeps neither.
func TestPlayRestoreMovesAGoodwillWindowOnceDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)

		for _, goodwill := range []struct {
			name           string
			deleted        bool
			refundedBefore bool
			refundedAfter  bool
		}{
			{"playgoodwillbefore", false, true, false},
			{"playgoodwillafter", false, false, false},
			{"playgoodwilldeletedbefore", true, true, false},
			{"playgoodwilldeletedafter", true, false, true},
		} {
			purchaseToken := "play-goodwill-" + server.NewId().String()
			orderId := "GPA.0000-0000-0000-" + server.NewId().String()
			goneNetworkId := env.gone(goodwill.deleted, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, orderId, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
				playGoodwillTestMark(t, ctx, networkId, purchaseToken, orderId, playGoodwillTestWindowEnd(t, ctx, networkId, purchaseToken))
				if goodwill.refundedBefore {
					env.refund(purchaseToken, orderId)
					connect.AssertEqual(t, env.plan(networkId, purchaseToken).Pro, true)
				}
			})
			if goodwill.refundedAfter {
				env.refund(purchaseToken, orderId)
			}

			clientSession, networkId := verifyTestSession(ctx, t, goodwill.name)
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, goneNetworkId), false)

			// the marker holds against a refund where the plan is now
			env.refund(purchaseToken, orderId)
			connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
		}
	})
}

// A credit read the purchase before it moved and reaches its lock after. It would open
// the window on the old account again. Its retry follows the move.
func TestPlayCreditForAnAccountThePurchaseLeftIsRefusedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		purchaseToken := "play-late-credit"
		goneNetworkId := env.gone(false, purchaseToken, func(networkId server.Id) {
			env.buy(networkId, purchaseToken, "GPA.0000-0000-0000-80001", now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
			connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
		})
		clientSession, networkId := verifyTestSession(ctx, t, "playlatecredit")
		connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)

		sub := env.buy(goneNetworkId, purchaseToken, "GPA.0000-0000-0000-80001..0", now.Add(-20*24*time.Hour), now.Add(40*24*time.Hour))
		err := playHoldRowsCatch(func() (err error) {
			server.Tx(ctx, func(tx server.PgTx) {
				_, err = playCreditSubscriptionInTx(
					tx,
					session.Testing_CreateClientSession(ctx, nil),
					env.args(goneNetworkId, purchaseToken),
					sub,
					playSkusFunc()["supporter_monthly"],
					now.Add(-20*24*time.Hour),
					now.Add(40*24*time.Hour),
				)
			}, server.TxReadCommitted, server.OptNoRetry())
			return err
		})
		connect.AssertEqual(t, errors.Is(err, model.ErrPlayPurchaseMoved), true)
		connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, purchaseToken), 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, goneNetworkId), false)

		connect.AssertEqual(t, env.poll(goneNetworkId, purchaseToken).Renewed, true)
		connect.AssertEqual(t, env.plan(networkId, purchaseToken).Revenue, playMoveDbCharge)
	})
}

// A plan change or a new sign-up in the Play Store goes on under a new token that names
// the account the first one was bought for. It stays with the account the plan moved to.
func TestPlayPurchaseAfterAMovedOneFollowsItDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		firstToken := "play-first-" + server.NewId().String()
		goneNetworkId := env.gone(false, firstToken, func(networkId server.Id) {
			env.buy(networkId, firstToken, "GPA.0000-0000-0000-90001", now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour))
			connect.AssertEqual(t, env.poll(networkId, firstToken).Renewed, true)
		})
		clientSession, networkId := verifyTestSession(ctx, t, "playfollows")
		connect.AssertEqual(t, env.report(clientSession, firstToken), VerifyPurchaseStatusCredited)

		revenue := model.NanoCents(0)
		linkedToken := firstToken
		for i, orderId := range []string{"GPA.0000-0000-0000-90002", "GPA.0000-0000-0000-90003"} {
			nextToken := "play-next-" + server.NewId().String()
			sub := env.buy(goneNetworkId, nextToken, orderId, now.Add(-time.Minute), now.Add(time.Duration(40+30*i)*24*time.Hour))
			sub.LinkedPurchaseToken = linkedToken
			env.notify(nextToken)
			revenue += playMoveDbCharge
			connect.AssertEqual(t, env.plan(networkId, nextToken), playMoveDbPlan{OpenWindows: 1, Pro: true, Revenue: revenue})
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, goneNetworkId, nextToken), 0)
			linkedToken = nextToken
		}

		// one bought on another account is that account's
		otherSession, otherNetworkId := verifyTestSession(ctx, t, "playfollowsother")
		sub := env.buy(otherNetworkId, "play-elsewhere", "GPA.0000-0000-0000-90004", now.Add(-time.Minute), now.Add(30*24*time.Hour))
		sub.LinkedPurchaseToken = linkedToken
		connect.AssertEqual(t, env.report(otherSession, "play-elsewhere"), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, env.plan(otherNetworkId, "play-elsewhere").Pro, true)
	})
}

// A purchase that no account identifiers name moves by its binding, and is found by it
// afterwards.
func TestPlayRestoreMovesABoundPurchaseDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		purchaseToken := "play-bound-" + server.NewId().String()
		unlinked := func(orderId string, expiryTime time.Time) {
			env.buy(server.Id{}, purchaseToken, orderId, now.Add(-20*24*time.Hour), expiryTime).ExternalAccountIdentifiers = nil
		}
		goneNetworkId := env.gone(false, purchaseToken, func(networkId server.Id) {
			unlinked("GPA.0000-0000-0000-95001", now.Add(10*24*time.Hour))
			guestSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
			connect.AssertEqual(t, env.report(guestSession, purchaseToken), VerifyPurchaseStatusCredited)
		})

		clientSession, networkId := verifyTestSession(ctx, t, "playbound")
		connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, env.plan(networkId, purchaseToken), playMoveDbPlan{OpenWindows: 1, Pro: true})
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, goneNetworkId), false)

		unlinked("GPA.0000-0000-0000-95001..0", now.Add(40*24*time.Hour))
		env.notify(purchaseToken)
		connect.AssertEqual(t, env.plan(networkId, purchaseToken).Revenue, playMoveDbCharge)
	})
}

// The rest of a charged period that moves was paid for: a plan bought later starts after
// it, and beside a coin year it is added after the coin year, once, also when the plan
// moves again. The next charge adds its own days, and a refund takes the moved ones
// back.
func TestPlayMovedPlanBesidePaidDaysAddsThemDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		start, expiry := now.Add(-20*runningPlanTestDay), now.Add(10*runningPlanTestDay)
		coinEnd := now.Add(200 * runningPlanTestDay)

		for _, test := range []struct {
			name       string
			movedTwice bool
			refunded   bool
		}{
			{"playmovedoverlap", false, false},
			{"playmovedoverlaptwice", true, false},
			{"playmovedoverlaprefund", false, true},
		} {
			purchaseToken := "play-moved-overlap-" + server.NewId().String()
			orderId := "GPA.0000-0000-0000-" + server.NewId().String()
			firstNetworkId := env.gone(true, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, orderId, start, expiry)
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
			})
			if test.movedTwice {
				env.gone(true, purchaseToken, func(networkId server.Id) {
					clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
					connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
					requirePaidUntil(t, ctx, test.name+": the moved plan alone", networkId, expiry)
				})
			}

			clientSession, networkId := verifyTestSession(ctx, t, test.name)
			runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))
			from := server.NowUtc()
			for _, status := range []string{VerifyPurchaseStatusCredited, VerifyPurchaseStatusAlreadyCredited} {
				connect.AssertEqual(t, env.report(clientSession, purchaseToken), status)
				requirePaidRestAfter(t, ctx, test.name, networkId, coinEnd, expiry, from)
			}
			if test.refunded {
				env.refund(purchaseToken, orderId)
				requirePaidUntil(t, ctx, test.name+": refunded", networkId, coinEnd)
				continue
			}
			env.buy(firstNetworkId, purchaseToken, orderId+"..0", start, expiry.Add(30*runningPlanTestDay))
			env.notify(purchaseToken)
			requirePaidRestAfter(t, ctx, test.name+": the next charge", networkId, coinEnd.Add(30*runningPlanTestDay), expiry, from)
		}
	})
}

// A free trial that moves was paid for by nobody: a plan bought later starts at once, and
// a coin year beside it gets no days.
func TestPlayMovedTrialIsNotPaidForDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayMoveDbEnv(t, ctx)
		now := server.NowUtc().Truncate(time.Second)
		coinEnd := now.Add(200 * runningPlanTestDay)

		for _, coinYear := range []bool{false, true} {
			purchaseToken := "play-moved-trial-" + server.NewId().String()
			env.gone(true, purchaseToken, func(networkId server.Id) {
				env.buy(networkId, purchaseToken, "GPA.0000-0000-0000-"+server.NewId().String(), now.Add(-4*runningPlanTestDay), now.Add(10*runningPlanTestDay))
				connect.AssertEqual(t, env.poll(networkId, purchaseToken).Renewed, true)
			})
			clientSession, networkId := verifyTestSession(ctx, t, map[bool]string{false: "playmovedtrial", true: "playmovedtrialcoin"}[coinYear])
			if coinYear {
				runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketMonero, now.Add(-10*runningPlanTestDay), coinEnd, manualPaymentGracePeriod, model.UsdToNanoCents(40))
			}
			connect.AssertEqual(t, env.report(clientSession, purchaseToken), VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, playVoidedTestOpenWindows(ctx, networkId, purchaseToken), 1)
			if coinYear {
				requirePaidUntil(t, ctx, "a moved trial beside a coin year", networkId, coinEnd)
			} else if end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc()); end != nil {
				t.Fatalf("a moved trial counts as paid to %s", end)
			}
		}
	})
}
