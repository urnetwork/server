//go:build sidecar_pending

package model

// A payment ends a downgrade's grace in its own transaction (owner decision of 2026-12-08: the gates leave no
// fail-open window): the transaction that writes the balance making a network pro or team clears its grace, both
// columns and the warnings, as the hourly pass would at its next run, so GetNetworkAclHeads, the contract gate's heads,
// lists the network again from the payment's commit; a payment that rolls back clears nothing; and a grace that has
// moved to its deletion stays as it is, its deletion stopping at the tier and the pass clearing it at its next run, as
// before (storage-grace-delete, storage-grace-team). Under -tags sidecar_pending through .stack/server-test.sh, since
// network_quota_state is MG2's.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The head's version a grace's network keeps in these tests.
const testGraceHeadVersion = 7

// Whether GetNetworkAclHeads lists the network.
func testingAclHeadListed(t testing.TB, ctx context.Context, networkId server.Id) bool {
	t.Helper()
	heads, err := GetNetworkAclHeads(ctx)
	connect.AssertEqual(t, err, nil)
	_, listed := heads[networkId]
	return listed
}

// The row as text, every column the pass and the deletion read, for comparing two reads.
func testingGraceRowText(row downgradeGraceRow) string {
	text := fmt.Sprintf("exists %t stored %d kind %q", row.exists, row.storedByteCount, row.kind)
	if row.endTime != nil {
		text += " end " + row.endTime.Format(time.RFC3339Nano)
	}
	if row.warnedLeadDays != nil {
		text += fmt.Sprintf(" warned %d", *row.warnedLeadDays)
	}
	if row.warnedTime != nil {
		text += " at " + row.warnedTime.Format(time.RFC3339Nano)
	}
	return text
}

// Gives the network the head row api's frozen log leaves standing through a grace.
func testingGraceHead(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	chain := sha256.Sum256(append([]byte("grace head "), networkId.Bytes()...))
	advanced, err := AdvanceNetworkAclHead(ctx, networkId, testGraceHeadVersion, chain[:], false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, advanced, true)
}

// A Team network whose last period's grant, its one-day billing grace included, ended an hour ago, and which keeps a
// hosted store. Answers its fall.
func testingFallenTeamNetwork(t testing.TB, ctx context.Context) (server.Id, time.Time) {
	t.Helper()
	networkId := testingCreateTeamNetwork(t, ctx)
	periodEnd := server.NowUtc().Add(-time.Hour).Add(-ProGrantGrace)
	testingAddTeamGrant(t, ctx, networkId, periodEnd.AddDate(0, -1, 0), periodEnd)
	testingGraceHostedLog(t, ctx, networkId)
	connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 4096), nil)
	downgradeTime, fromTier, ok := NetworkDowngradeTime(ctx, networkId)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, fromTier, NetworkTierTeam)
	return networkId, downgradeTime
}

// One way a network pays again: its write in the payment's transaction at now.
type testingGracePayment struct {
	name string
	// the network falls from Team, else from Pro
	team bool
	// the payment's transaction's options
	txOptions []any
	pay       func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time)
}

// The writers every payment path reaches: a balance that makes a network pro or team in its window.
func testingGracePayments() []*testingGracePayment {
	return []*testingGracePayment{
		{
			// Stripe's, the App Store's and Play's periods, a coin's, Gamma's and Solana's credits, a reconcile's marker
			// and an Apple subscription's move write it
			name: "a subscription's Pro balance (AddTransferBalanceInTx)",
			pay: func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
				AddTransferBalanceInTx(ctx, tx, &TransferBalance{
					NetworkId:             networkId,
					StartTime:             now.Add(-time.Minute),
					EndTime:               now.Add(30 * testGraceDay),
					StartBalanceByteCount: Gib,
					BalanceByteCount:      Gib,
					NetRevenue:            UsdToNanoCents(5),
					Pro:                   true,
				})
			},
		},
		{
			name: "x402's Pro month (AddProTransferBalanceInTx)",
			pay: func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
				server.Raise(AddProTransferBalanceInTx(tx, ctx, networkId, Gib, now.Add(-time.Minute), now.Add(30*testGraceDay)))
			},
		},
		{
			name: "the Pro grant (AddGrantTransferBalanceInTx)",
			pay: func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
				server.Raise(AddGrantTransferBalanceInTx(tx, ctx, networkId, GrantKindPro, Gib, now.Add(-time.Minute), now.Add(30*testGraceDay)))
			},
		},
		{
			// every credit path's renewal, granted its cycle in the same transaction
			name:      "a renewal and its Pro cycle grant (GrantProCycleInTx)",
			txOptions: []any{server.TxReadCommitted},
			pay: func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
				paidEndTime := now.Add(30 * testGraceDay)
				server.Raise(AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
					NetworkId:          networkId,
					SubscriptionType:   SubscriptionTypeSupporter,
					StartTime:          now.Add(-time.Minute),
					EndTime:            paidEndTime.Add(ProGrantGrace),
					NetRevenue:         UsdToNanoCents(5),
					SubscriptionMarket: SubscriptionMarketStripe,
					TransactionId:      server.NewId().String(),
					PaidEndTime:        &paidEndTime,
				}))
				if !grantProCycleInTx(tx, ctx, networkId, now) {
					server.Raise(errors.New("the renewal's cycle was not granted"))
				}
			},
		},
		{
			name: "a Team's period (AddTeamGrantInTx)",
			team: true,
			pay: func(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
				start, end := testingTeamPeriod()
				_, err := AddTeamGrantInTx(ctx, tx, networkId, start, end, 0)
				server.Raise(err)
			},
		},
	}
}

// A network fallen as payment says, in a lapse's grace the pass started, its kind read and its 30-day warning sent where
// it has an address, with a head row the gates' heads leave out. Answers the pass's deps.
func testingGraceNetworkToRepay(t testing.TB, ctx context.Context, payment *testingGracePayment) (server.Id, *testingGraceDeps) {
	t.Helper()
	networkId, downgradeTime := server.Id{}, time.Time{}
	if payment.team {
		networkId, downgradeTime = testingFallenTeamNetwork(t, ctx)
	} else {
		networkId, downgradeTime = testingFallenNetwork(t, ctx)
	}
	deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceWarn}
	end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)
	testingGraceStep(ctx, end.Add(-30*testGraceDay), networkId, deps)
	if !payment.team {
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 30)
	}
	testingGraceHead(t, ctx, networkId)
	connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), false)
	return networkId, deps
}

// A network in a grace re-pays, and where its plan then hosts its store GetNetworkAclHeads lists it again at the
// payment's commit, with no pass run; Pro with no compute plan stores at home, so its log stays out. Each
// writer a payment path reaches clears the grace and its warnings in the payment's own transaction, and the pass's
// next step finds nothing left to clear. A payment whose transaction rolls back after its write clears nothing.
func TestDowngradeGracePaymentListsTheNetworkInTheGatesHeadsAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(testingSetTeamProConfig())
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		payments := testingGracePayments()
		// a Team's iteration runs under the rules before entry 23, the only ones under which a fallen Team takes a grace
		// (network_storage_plan_model_test.go holds that none starts under them); restored at the end whatever happens
		t.Cleanup(Testing_SetNetworkStoragePlanRules(true))

		// a payment that rolls back after its balance's write ends nothing
		networkId, _ := testingGraceNetworkToRepay(t, ctx, payments[0])
		before := testingGraceRow(t, ctx, networkId)
		r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				payments[0].pay(ctx, tx, networkId, server.NowUtc())
				server.Raise(errors.New("the payment fails after its balance's write"))
			}, server.OptNoRetry())
		})
		connect.AssertEqual(t, r != nil, true)
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)
		connect.AssertEqual(t, testingGraceRowText(testingGraceRow(t, ctx, networkId)), testingGraceRowText(before))
		connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), false)

		for _, payment := range payments {
			restore := Testing_SetNetworkStoragePlanRules(!payment.team)
			networkId, deps := testingGraceNetworkToRepay(t, ctx, payment)
			var inPayment downgradeGraceRow
			server.Tx(ctx, func(tx server.PgTx) {
				payment.pay(ctx, tx, networkId, server.NowUtc())
				inPayment = loadDowngradeGraceRowInTx(ctx, tx, networkId)
			}, payment.txOptions...)
			// cleared in the payment's own transaction: both columns and the warnings
			if inPayment.kind != "" || inPayment.endTime != nil || inPayment.warnedLeadDays != nil || inPayment.warnedTime != nil {
				t.Fatalf("%s: the grace stood in the payment's transaction: %+v", payment.name, inPayment)
			}
			// from the commit the gates' heads list a hosted network, at its head, with no pass run
			if listed := testingAclHeadListed(t, ctx, networkId); listed != payment.team {
				t.Fatalf("%s: GetNetworkAclHeads lists the network %t after its payment", payment.name, listed)
			}
			head, err := GetNetworkAclHead(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, head.Version, uint64(testGraceHeadVersion))
			connect.AssertEqual(t, NetworkDowngradeGraceOf(ctx, networkId) == nil, true)
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId) != NetworkTierFree, true)
			// Local Pro still holds hosted bytes. Only its new migration window can start now.
			step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			if payment.team {
				connect.AssertEqual(t, step, downgradeGraceStepResult{})
				connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			} else {
				connect.AssertEqual(t, step.started, 1)
				connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindChange)
			}
			restore()
		}
	})
}

// A payment clears a grace, and restores a hosted plan's gate head, even after the pass queued deletion. The deletion skips
// repos it has yet to move and preserves the head, on Pro and Team alike.
func TestDowngradeGracePaymentClearsGraceAfterDeletionWasQueued(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(testingSetTeamProConfig())
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		payments := testingGracePayments()
		// a Team's iteration runs under the rules before entry 23, as above
		t.Cleanup(Testing_SetNetworkStoragePlanRules(true))
		for _, payment := range []*testingGracePayment{payments[0], payments[len(payments)-1]} {
			restore := Testing_SetNetworkStoragePlanRules(!payment.team)
			networkId, downgradeTime := server.Id{}, time.Time{}
			if payment.team {
				networkId, downgradeTime = testingFallenTeamNetwork(t, ctx)
			} else {
				networkId, downgradeTime = testingFallenNetwork(t, ctx)
			}
			testingGraceHead(t, ctx, networkId)
			now := server.NowUtc()
			// the pass's state at the end: a lapse past its end, the 1-day lead sent two days ago, and the deletion
			// queued
			Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, now.Add(-time.Hour), 1, now.Add(-2*testGraceDay))
			deps := &testingGraceDeps{mode: server.SidecarDowngradeGraceOn}
			step := testingGraceStep(ctx, now, networkId, deps)
			connect.AssertEqual(t, step.queued, 1)
			connect.AssertEqual(t, deps.deletes, []server.Id{networkId})
			due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, now, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, due != nil, true)
			connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), false)

			server.Tx(ctx, func(tx server.PgTx) {
				payment.pay(ctx, tx, networkId, server.NowUtc())
			}, payment.txOptions...)
			UpdateProNetwork(ctx, networkId)
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId) != NetworkTierFree, true)

			row := testingGraceRow(t, ctx, networkId)
			if row.kind != "" || row.endTime != nil || row.warnedLeadDays != nil || row.warnedTime != nil {
				t.Fatalf("%s: the payment left a grace after deletion was queued: %+v", payment.name, row)
			}
			connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), payment.team)
			head, err := GetNetworkAclHead(ctx, networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, head.Version, uint64(testGraceHeadVersion))
			// the deletion stops at the tier before its next move, and does not end
			due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, now, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, due == nil, true)
			finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, testGraceHeadVersion, now, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, finished, false)

			step = testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			if payment.team {
				connect.AssertEqual(t, step, downgradeGraceStepResult{})
				connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), true)
			} else {
				connect.AssertEqual(t, step.started, 1)
				connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindChange)
				connect.AssertEqual(t, testingAclHeadListed(t, ctx, networkId), false)
			}
			restore()
		}
	})
}

// A Pro balance written ahead of its window opens with no write at all, and the next pass ends the fall's grace as a
// payment's own transaction would: the log stays with the network's own store, which went on with it, so api never takes
// its copy up again, also where nothing hosted is left to move.
func TestDowngradeGraceEndsWhenAWindowOpensWithNoWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		t.Cleanup(Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return true, nil }))
		for _, storedByteCount := range []int64{4096, 0} {
			networkId, deps := testingGraceNetworkToRepay(t, ctx, testingGracePayments()[0])
			connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, storedByteCount), nil)
			now := server.NowUtc()
			ahead := &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(testGraceDay),
				EndTime:               now.Add(30 * testGraceDay),
				StartBalanceByteCount: Gib,
				BalanceByteCount:      Gib,
				NetRevenue:            UsdToNanoCents(5),
				Pro:                   true,
			}
			server.Tx(ctx, func(tx server.PgTx) {
				AddTransferBalanceInTx(ctx, tx, ahead)
			})
			row := testingGraceRow(t, ctx, networkId)
			connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindLapse)
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)

			// the day passes
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET start_time = $2 WHERE balance_id = $1`,
					ahead.BalanceId, now.Add(-time.Minute)))
			})
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierPro)
			step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			connect.AssertEqual(t, step.cleared, 1)
			row = testingGraceRow(t, ctx, networkId)
			if 0 < storedByteCount {
				// what is still hosted gets the plan change's own window, none of the fall's warnings counting for it
				if row.kind != NetworkDowngradeGraceKindChange || row.endTime == nil || row.warnedLeadDays != nil {
					t.Fatalf("Pro with hosted bytes: %s", testingGraceRowText(row))
				}
			} else if row.kind != "" || row.endTime != nil || row.warnedLeadDays != nil {
				t.Fatalf("Pro with nothing hosted keeps the fall's grace: %s", testingGraceRowText(row))
			}
			local, inGrace, err := NetworkLogLocal(ctx, networkId)
			if err != nil || !local || !inGrace {
				t.Fatalf("its log is its own store's %t, api's copy served %t, %v, with %d hosted bytes", local, inGrace, err, storedByteCount)
			}
			if err := ConfigLogAppendLocalCheck(ctx, networkId); err == nil {
				t.Fatalf("api takes an entry after its stale copy, with %d hosted bytes", storedByteCount)
			}
		}
	})
}

// A payment commits after the grace writer took its repeatable-read snapshot of a free network. The writer
// must retry, including when a hosted network has never had a quota row.
func TestDowngradeGracePaymentSerializesWithTheFirstGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		payment := testingGracePayments()[0]
		for _, hasQuotaRow := range []bool{false, true} {
			networkId, fall := testingFallenNetwork(t, ctx)
			if !hasQuotaRow {
				server.Tx(ctx, func(tx server.PgTx) {
					removeNetworkQuotaStateInTx(ctx, tx, networkId)
				})
			}
			attempts := 0
			started := false
			server.Tx(ctx, func(tx server.PgTx) {
				attempts += 1
				if _, tier := loadNetworkTierWithConn(ctx, tx, networkId); tier.tier != NetworkTierFree {
					return
				}
				if attempts == 1 {
					// A separate transaction commits the payment while this one holds its free-tier snapshot.
					paid := make(chan any, 1)
					go func() {
						paid <- server.HandleError(func() {
							server.Tx(ctx, func(tx server.PgTx) {
								payment.pay(ctx, tx, networkId, server.NowUtc())
							})
						})
					}()
					if failure := <-paid; failure != nil {
						panic(failure)
					}
				}
				// Both the pass and detector lock the quota row before starting grace.
				row := loadDowngradeGraceRowInTx(ctx, tx, networkId)
				if row.endTime == nil {
					_, started = startDowngradeGraceInTx(ctx, tx, networkId, fall)
				}
			})
			if attempts != 2 || started || !testingAclHeadListed(t, ctx, networkId) {
				t.Fatalf("quota row present=%t: grace writer attempted %d times, started=%t", hasQuotaRow, attempts, started)
			}
		}
	})
}
