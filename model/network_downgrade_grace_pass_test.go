//go:build sidecar_pending

package model

// storage-grace-pass (§19.4's downgrade grace, §20.7, D-OPS-23; owner decision 816; QD-1680): the hourly pass's start,
// kind, warnings, the end's one move and the deletion's queue, with the mode. The pass reads the tier and the fall at
// the database's clock, so each test's fall is an hour before real now and the pass's own now moves ahead of it. Under
// -tags sidecar_pending through .stack/server-test.sh, since network_quota_state is MG2's.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A test's deps: a fixed market reason and mode, and the deletions it queued.
type testingGraceDeps struct {
	reason  string
	mode    server.SidecarDowngradeGraceMode
	reads   int
	deletes []server.Id
}

func (self *testingGraceDeps) deps() *DowngradeGraceDeps {
	return &DowngradeGraceDeps{
		ReadEndReason: func(ctx context.Context, networkId server.Id) (string, error) {
			self.reads += 1
			return self.reason, nil
		},
		Mode: func() server.SidecarDowngradeGraceMode {
			return self.mode
		},
		QueueDelete: func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error {
			self.deletes = append(self.deletes, networkId)
			return nil
		},
	}
}

// Gives the network a hosted log: a network_acl_head row at position 1, below any a test advances it to, which the
// person moved home.
func testingGraceHostedLog(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	chain := sha256.Sum256(append([]byte("hosted log "), networkId.Bytes()...))
	advanced, err := AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, advanced, true)
	testingLogMoved(t, ctx, networkId)
}

// A Community network that fell from Pro an hour ago and keeps a hosted log and hosted bytes; answers its fall's time.
func testingFallenNetwork(t testing.TB, ctx context.Context) (server.Id, time.Time) {
	t.Helper()
	networkId := testingSidecarLimitNetwork(t, ctx)
	now := server.NowUtc()
	testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
	testingGraceHostedLog(t, ctx, networkId)
	connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 4096), nil)
	downgradeTime, fromTier, ok := NetworkDowngradeTime(ctx, networkId)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, fromTier, NetworkTierPro)
	return networkId, downgradeTime
}

func testingGraceStep(ctx context.Context, now time.Time, networkId server.Id, deps *testingGraceDeps) downgradeGraceStepResult {
	return runDowngradeGraceStep(ctx, now, networkId, DefaultDowngradeGraceSettings(), deps.deps())
}

// The row's grace, read afresh.
func testingGraceRow(t testing.TB, ctx context.Context, networkId server.Id) (row downgradeGraceRow) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		row = loadDowngradeGraceRowInTx(ctx, tx, networkId)
	})
	return
}

// The shortest warning lead sent, 0 for none.
func testingGraceWarnedLead(t testing.TB, ctx context.Context, networkId server.Id) int {
	t.Helper()
	if lead := testingGraceRow(t, ctx, networkId).warnedLeadDays; lead != nil {
		return *lead
	}
	return 0
}

// Starts a lapse's grace and sets its kind, a day and more past the fall with no reason. Answers the end.
func testingLapseGrace(t testing.TB, ctx context.Context, networkId server.Id, downgradeTime time.Time, deps *testingGraceDeps) time.Time {
	t.Helper()
	testingGraceStep(ctx, server.NowUtc(), networkId, deps)
	testingGraceStep(ctx, downgradeTime.Add(25*time.Hour), networkId, deps)
	row := testingGraceRow(t, ctx, networkId)
	connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindLapse)
	return *row.endTime
}

// The grace starts with the lapse's end and an unknown kind; a customer's cancel read within a day sets chosen and
// moves the end to the fall plus 30 days in the same write; the kind once read never changes.
func TestDowngradeGraceKindSetOnceAndChosenMovesEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}

		step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		row := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.kind, "")
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)

		deps.reason = DowngradeGraceEndReasonCustomerCancel
		testingGraceStep(ctx, server.NowUtc().Add(time.Hour), networkId, deps)
		row = testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindChosen)
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(30*testGraceDay)), true)

		// read once and kept: the market is not asked again, and another reason changes nothing
		reads := deps.reads
		deps.reason = "payment_failed"
		testingGraceStep(ctx, server.NowUtc().Add(2*time.Hour), networkId, deps)
		connect.AssertEqual(t, deps.reads, reads)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindChosen)
	})
}

// A network whose Pro change period stood when its Pro ended gets the fall's own kind and end in the first pass after
// it: a cancellation's is not shown as a lapse until the next hour's.
func TestDowngradeGraceFallInAChangePeriodReadsTheReasonAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		changed := downgradeTime.Add(-10 * testGraceDay)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_quota_state SET grace_kind = $2, grace_end_time = $3, grace_change_time = $4 WHERE network_id = $1
			`, networkId, NetworkDowngradeGraceKindChange, changed.Add(90*testGraceDay), changed))
		})
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindChange)

		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceObserve}
		step := testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		connect.AssertEqual(t, deps.reads, 1)
		row := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindChosen)
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(30*testGraceDay)), true)
	})
}

// Every reason but customer_cancel is a lapse, and with no reason within KindReadMax the kind is a lapse and the end
// stays the lapse's.
func TestDowngradeGraceUnknownReadsAsLapse(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)

		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}
		testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, "")
		end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)
		connect.AssertEqual(t, end.Equal(downgradeTime.Add(90*testGraceDay)), true)

		for _, reason := range []string{"payment_failed", "payment_disputed", "billing_retry_exhausted", "price_increase_declined", "one_time_ended", "product_unavailable", "developer_cancel"} {
			other, otherDowngradeTime := testingFallenNetwork(t, ctx)
			testingGraceStep(ctx, server.NowUtc(), other, &testingGraceDeps{reason: reason, mode: server.SidecarDowngradeGraceObserve})
			row := testingGraceRow(t, ctx, other)
			connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindLapse)
			connect.AssertEqual(t, row.endTime.Equal(otherDowngradeTime.Add(90*testGraceDay)), true)
		}
	})
}

// A lead is sent once, to each address, across reruns, a fresh process and the outbox's retention.
func TestDowngradeGraceWarningsOnceAcrossRestart(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceWarn}
		end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)

		// before the 30-day lead nothing goes out
		testingGraceStep(ctx, end.Add(-31*testGraceDay), networkId, deps)
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), 0)

		at := end.Add(-30 * testGraceDay).Add(time.Hour)
		step := testingGraceStep(ctx, at, networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		sent := modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName)
		if sent < 1 {
			t.Fatalf("no warning sent")
		}
		recipients := []string{}
		server.Tx(ctx, func(tx server.PgTx) {
			recipients = securityNoticeBillingRecipientsInTx(ctx, tx, networkId)
		})
		connect.AssertEqual(t, sent, len(recipients))
		message := GetAccountMessageByKey(ctx, StorageGraceWarningTemplateName, StorageGraceWarningKey(networkId, downgradeTime, 30, recipients[0]))
		if message == nil {
			t.Fatalf("no message under the warning's key")
		}

		// a rerun, a fresh process's deps, and the outbox's retention having removed the sent rows
		testingGraceStep(ctx, at.Add(time.Hour), networkId, deps)
		testingGraceStep(ctx, at.Add(2*time.Hour), networkId, &testingGraceDeps{mode: server.SidecarDowngradeGraceWarn})
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), sent)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_message_outbox WHERE network_id = $1`, networkId))
		})
		testingGraceStep(ctx, at.Add(3*time.Hour), networkId, deps)
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), 0)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 30)

		// the next lead goes out at its time
		testingGraceStep(ctx, end.Add(-7*testGraceDay), networkId, deps)
		connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), sent)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 7)
		// the end has not moved
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime.Equal(end), true)
	})
}

// A first warning sent late moves the end to its send time plus its lead, once; a later late lead moves nothing.
func TestDowngradeGraceLateFirstWarningMovesEndOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceWarn}
		end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)

		late := end.Add(-10 * testGraceDay)
		step := testingGraceStep(ctx, late, networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		connect.AssertEqual(t, step.moved, 1)
		moved := *testingGraceRow(t, ctx, networkId).endTime
		connect.AssertEqual(t, moved.Equal(late.Add(30*testGraceDay)), true)

		// once: a rerun moves nothing
		step = testingGraceStep(ctx, late.Add(time.Hour), networkId, deps)
		connect.AssertEqual(t, step.moved, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime.Equal(moved), true)

		// the 7-day lead sent three days late is not the first: the end stays
		step = testingGraceStep(ctx, moved.Add(-4*testGraceDay), networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		connect.AssertEqual(t, step.moved, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime.Equal(moved), true)
	})
}

// The warning of leadDays the network's billing contact was sent.
func testingGraceWarning(t testing.TB, ctx context.Context, networkId server.Id, downgradeTime time.Time, leadDays int) *StorageGraceWarning {
	t.Helper()
	recipients := []string{}
	server.Tx(ctx, func(tx server.PgTx) {
		recipients = securityNoticeBillingRecipientsInTx(ctx, tx, networkId)
	})
	if len(recipients) == 0 {
		t.Fatalf("no recipient")
	}
	message := GetAccountMessageByKey(ctx, StorageGraceWarningTemplateName, StorageGraceWarningKey(networkId, downgradeTime, leadDays, recipients[0]))
	if message == nil {
		t.Fatalf("no %d-day warning", leadDays)
	}
	warning := &StorageGraceWarning{}
	connect.AssertEqual(t, json.Unmarshal([]byte(message.TemplateJson), warning), nil)
	return warning
}

// Every warning says when the copies really go. The first, late, moves the end and gives its whole lead. A later one
// that goes out late moves nothing, so it names the days left to the unmoved end; and one that goes out past the end
// names the day after it, the earliest the deletion can run, never a day already gone.
func TestDowngradeGraceLateWarningNamesTheTimeLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceOn}
		end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)

		// late and first: the end moves, and the warning's lead and day are the moved end's
		sent := end.Add(-10 * testGraceDay)
		connect.AssertEqual(t, testingGraceStep(ctx, sent, networkId, deps).warned, 1)
		end = *testingGraceRow(t, ctx, networkId).endTime
		warning := testingGraceWarning(t, ctx, networkId, downgradeTime, 30)
		connect.AssertEqual(t, warning.LeadDays, 30)
		connect.AssertEqual(t, warning.DaysLeft, 0)
		connect.AssertEqual(t, warning.DeletionTime.Equal(end), true)

		// three days late: three and a half days are left
		sent = end.Add(-3*testGraceDay - 12*time.Hour)
		connect.AssertEqual(t, testingGraceStep(ctx, sent, networkId, deps).warned, 1)
		warning = testingGraceWarning(t, ctx, networkId, downgradeTime, 7)
		connect.AssertEqual(t, warning.DaysLeft, 4)
		connect.AssertEqual(t, warning.DeletionTime.Equal(end), true)

		// two days past the end: the deletion waits a day from this warning
		sent = end.Add(2 * testGraceDay)
		step := testingGraceStep(ctx, sent, networkId, deps)
		connect.AssertEqual(t, step.warned, 1)
		connect.AssertEqual(t, step.queued, 0)
		warning = testingGraceWarning(t, ctx, networkId, downgradeTime, 1)
		connect.AssertEqual(t, warning.DaysLeft, 1)
		connect.AssertEqual(t, warning.DeletionTime.Equal(sent.Add(testGraceDay)), true)
		connect.AssertEqual(t, testingGraceStep(ctx, warning.DeletionTime.Add(-time.Hour), networkId, deps).queued, 0)
		connect.AssertEqual(t, testingGraceStep(ctx, warning.DeletionTime, networkId, deps).queued, 1)
	})
}

// A network whose step fails costs only itself its run: the networks after it still get their kind and warnings. A
// run from the start whose every step fails answers the error, so its task tries again. One of a later page does not,
// or its task would try that page again for ever and never come to the first.
func TestDowngradeGracePassGoesOnPastANetworkThatFails(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		first, _ := testingFallenNetwork(t, ctx)
		second, _ := testingFallenNetwork(t, ctx)
		if 0 < bytes.Compare(first[:], second[:]) {
			first, second = second, first
		}
		failing := map[server.Id]bool{first: true}
		deps := (&testingGraceDeps{mode: server.SidecarDowngradeGraceWarn}).deps()
		deps.ReadEndReason = func(ctx context.Context, networkId server.Id) (string, error) {
			if failing[networkId] {
				panic(errors.New("synthetic: the network's row does not read"))
			}
			return DowngradeGraceEndReasonCustomerCancel, nil
		}
		result, err := RunDowngradeGracePass(ctx, server.NowUtc(), nil, DefaultDowngradeGraceSettings(), deps)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.LookedCount, 2)
		connect.AssertEqual(t, result.FailedCount, 1)
		connect.AssertEqual(t, testingGraceRow(t, ctx, first).kind, "")
		connect.AssertEqual(t, testingGraceRow(t, ctx, second).kind, NetworkDowngradeGraceKindChosen)

		delete(failing, first)
		result, err = RunDowngradeGracePass(ctx, server.NowUtc(), nil, DefaultDowngradeGraceSettings(), deps)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.FailedCount, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, first).kind, NetworkDowngradeGraceKindChosen)

		third, _ := testingFallenNetwork(t, ctx)
		failing = map[server.Id]bool{third: true}
		after := third
		for index := len(after) - 1; 0 <= index; index -= 1 {
			after[index] -= 1
			if after[index] != 0xff {
				break
			}
		}
		settings := DefaultDowngradeGraceSettings()
		settings.PageSize = 1
		result, err = RunDowngradeGracePass(ctx, server.NowUtc(), &after, settings, deps)
		connect.AssertEqual(t, result.LookedCount, 1)
		connect.AssertEqual(t, result.FailedCount, 1)
		connect.AssertEqual(t, err, nil)

		failing = map[server.Id]bool{first: true, second: true, third: true}
		for _, networkId := range []server.Id{first, second} {
			// a grace whose kind is known asks the market nothing more
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_quota_state SET grace_kind = NULL, grace_end_time = NULL WHERE network_id = $1
				`, networkId))
			})
		}
		result, err = RunDowngradeGracePass(ctx, server.NowUtc(), nil, DefaultDowngradeGraceSettings(), deps)
		connect.AssertEqual(t, result.LookedCount, 3)
		connect.AssertEqual(t, result.FailedCount, 3)
		connect.AssertEqual(t, err == nil, false)
	})
}

// No deletion is queued before every lead was sent and the last had its lead's time, nor outside mode on.
func TestDowngradeGraceNoDeletionBeforeWarnings(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceObserve}
		testingGraceStep(ctx, server.NowUtc(), networkId, deps)
		end := *testingGraceRow(t, ctx, networkId).endTime
		connect.AssertEqual(t, end.Equal(downgradeTime.Add(30*testGraceDay)), true)

		// observe through the end: nothing sent, nothing queued
		step := testingGraceStep(ctx, end.Add(time.Hour), networkId, deps)
		connect.AssertEqual(t, step.overdue, downgradeGraceOverdueMode)
		connect.AssertEqual(t, len(deps.deletes), 0)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 0)

		// on, with the warnings sent on time: the 7-day lead, then the 1-day lead
		deps.mode = server.SidecarDowngradeGraceOn
		other, otherDowngradeTime := testingFallenNetwork(t, ctx)
		testingGraceStep(ctx, server.NowUtc(), other, deps)
		otherEnd := otherDowngradeTime.Add(30 * testGraceDay)
		connect.AssertEqual(t, testingGraceRow(t, ctx, other).endTime.Equal(otherEnd), true)
		testingGraceStep(ctx, otherEnd.Add(-7*testGraceDay), other, deps)
		// a run at the end with the 1-day lead unsent sends it and queues nothing
		step = testingGraceStep(ctx, otherEnd.Add(-time.Minute), other, deps)
		connect.AssertEqual(t, step.warned, 1)
		connect.AssertEqual(t, len(deps.deletes), 0)
		// the 1-day lead went out a minute before the end, so the deletion waits a day past it
		step = testingGraceStep(ctx, otherEnd.Add(time.Hour), other, deps)
		connect.AssertEqual(t, step.overdue, downgradeGraceOverdueWarnings)
		connect.AssertEqual(t, len(deps.deletes), 0)
		step = testingGraceStep(ctx, otherEnd.Add(testGraceDay), other, deps)
		connect.AssertEqual(t, step.queued, 1)
		connect.AssertEqual(t, deps.deletes, []server.Id{other})

		// a deletion nothing can queue leaves the network overdue
		failing := deps.deps()
		failing.QueueDelete = func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *NetworkDowngradeGrace) error {
			return ErrDowngradeGraceDeleteUnavailable
		}
		step = runDowngradeGraceStep(ctx, otherEnd.Add(testGraceDay), other, DefaultDowngradeGraceSettings(), failing)
		connect.AssertEqual(t, step.overdue, downgradeGraceOverdueQueue)
	})
}

// Paying again clears both columns and the warnings, in the payment's own transaction (owner decision of 2026-12-08),
// so the pass's next step finds nothing left to clear (network_downgrade_grace_payment_test.go has each writer).
func TestDowngradeGracePaymentClears(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceWarn}
		end := testingLapseGrace(t, ctx, networkId, downgradeTime, deps)
		testingGraceStep(ctx, end.Add(-30*testGraceDay), networkId, deps)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 30)

		testingAddProSubscriptionBalance(ctx, networkId, server.NowUtc().Add(-time.Minute), server.NowUtc().Add(30*testGraceDay))
		row := testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.kind, "")
		connect.AssertEqual(t, row.endTime == nil, true)
		connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 0)
		// A new Pro window from the next pass replaces the cleared Community grace (QD-1933).
		at := end.Add(-29 * testGraceDay)
		step := testingGraceStep(ctx, at, networkId, deps)
		connect.AssertEqual(t, step.started, 1)
		row = testingGraceRow(t, ctx, networkId)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindChange)
		connect.AssertEqual(t, row.endTime.Equal(at.Add(90*testGraceDay)), true)
	})
}

// The pass reads the balances, never the tier cache: local Pro gets the plan change window and a fallen
// network gets a market grace even when the cached tiers are reversed.
func TestDowngradeGraceTierCacheMisreadIgnored(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()

		paying := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, paying, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		testingAddProSubscriptionBalance(ctx, paying, now.Add(-time.Hour), now.Add(30*testGraceDay))
		testingGraceHostedLog(t, ctx, paying)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, paying, 4096), nil)
		storeNetworkTier(ctx, paying, networkTierEntitlement{tier: NetworkTierFree, version: 1})

		fallen, _ := testingFallenNetwork(t, ctx)
		storeNetworkTier(ctx, fallen, networkTierEntitlement{tier: NetworkTierPro, version: 1})

		candidates := map[server.Id]bool{}
		var after *server.Id
		for {
			page := downgradeGraceCandidates(ctx, server.NowUtc(), after, 1000)
			for _, networkId := range page {
				candidates[networkId] = true
			}
			if len(page) < 1000 {
				break
			}
			after = &page[len(page)-1]
		}
		connect.AssertEqual(t, candidates[paying], true)
		connect.AssertEqual(t, candidates[fallen], true)

		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}
		testingGraceStep(ctx, server.NowUtc(), paying, deps)
		connect.AssertEqual(t, testingGraceRow(t, ctx, paying).kind, NetworkDowngradeGraceKindChange)
		step := testingGraceStep(ctx, server.NowUtc(), fallen, deps)
		connect.AssertEqual(t, step.started, 1)
	})
}

// observe writes the kind and end and sends and queues nothing; warn sends and queues nothing; on sends and queues.
func TestDowngradeGraceObserveWarnOn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, mode := range []server.SidecarDowngradeGraceMode{server.SidecarDowngradeGraceObserve, server.SidecarDowngradeGraceWarn, server.SidecarDowngradeGraceOn} {
			networkId, downgradeTime := testingFallenNetwork(t, ctx)
			deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: mode}
			testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			row := testingGraceRow(t, ctx, networkId)
			connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindChosen)
			end := downgradeTime.Add(30 * testGraceDay)
			connect.AssertEqual(t, row.endTime.Equal(end), true)

			testingGraceStep(ctx, end.Add(-7*testGraceDay), networkId, deps)
			testingGraceStep(ctx, end.Add(-testGraceDay), networkId, deps)
			testingGraceStep(ctx, end.Add(time.Hour), networkId, deps)

			sent := modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName)
			switch mode {
			case server.SidecarDowngradeGraceObserve:
				connect.AssertEqual(t, sent, 0)
				connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 0)
				connect.AssertEqual(t, len(deps.deletes), 0)
			case server.SidecarDowngradeGraceWarn:
				connect.AssertEqual(t, 0 < sent, true)
				connect.AssertEqual(t, testingGraceWarnedLead(t, ctx, networkId), 1)
				connect.AssertEqual(t, len(deps.deletes), 0)
			case server.SidecarDowngradeGraceOn:
				connect.AssertEqual(t, 0 < sent, true)
				connect.AssertEqual(t, deps.deletes, []server.Id{networkId})
			}
			// whatever the mode, the grace stays on the read-only list
			connect.AssertEqual(t, NetworkDowngradeGraceOf(ctx, networkId) != nil, true)
		}
	})
}

// A whole run takes the network through its pages, and a page that fills names where the next starts.
func TestDowngradeGracePassPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		testingFallenNetwork(t, ctx)
		networkId, _ := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}

		settings := DefaultDowngradeGraceSettings()
		settings.PageSize = 1
		result, err := RunDowngradeGracePass(ctx, server.NowUtc(), nil, settings, deps.deps())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.LookedCount, 1)
		connect.AssertEqual(t, result.LastNetworkId != nil, true)

		settings.PageSize = 1000
		var after *server.Id
		for {
			result, err := RunDowngradeGracePass(ctx, server.NowUtc(), after, settings, deps.deps())
			connect.AssertEqual(t, err, nil)
			if result.LastNetworkId == nil {
				break
			}
			after = result.LastNetworkId
		}
		connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime != nil, true)
	})
}

// Every candidate the pass would take at now, through its pages.
func testingGraceCandidates(ctx context.Context) map[server.Id]bool {
	found := map[server.Id]bool{}
	var after *server.Id
	for {
		page := downgradeGraceCandidates(ctx, server.NowUtc(), after, 1000)
		for _, networkId := range page {
			found[networkId] = true
		}
		if len(page) < 1000 {
			return found
		}
		after = &page[len(page)-1]
	}
}

// §19.4: the pass takes a network that keeps a hosted log, a network_acl_head row. A fall with hosted bytes and no head
// row is no candidate, and neither asks the market nor starts a grace, until its head row stands; a head row with no
// hosted bytes starts one, since the grace's end deletes the log; and a grace whose head row is gone keeps its course,
// as after a restore that brings the row back later.
func TestDowngradeGraceStartsOnlyWithAHostedLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}

		bytesOnly := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, bytesOnly, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, bytesOnly, 4096), nil)
		connect.AssertEqual(t, testingGraceCandidates(ctx)[bytesOnly], false)
		step := testingGraceStep(ctx, server.NowUtc(), bytesOnly, deps)
		connect.AssertEqual(t, step.started, 0)
		connect.AssertEqual(t, deps.reads, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, bytesOnly).endTime == nil, true)
		testingGraceHostedLog(t, ctx, bytesOnly)
		connect.AssertEqual(t, testingGraceCandidates(ctx)[bytesOnly], true)
		step = testingGraceStep(ctx, server.NowUtc(), bytesOnly, deps)
		connect.AssertEqual(t, step.started, 1)

		logOnly := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, logOnly, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		testingGraceHostedLog(t, ctx, logOnly)
		downgradeTime, _, ok := NetworkDowngradeTime(ctx, logOnly)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, testingGraceCandidates(ctx)[logOnly], true)
		step = testingGraceStep(ctx, server.NowUtc(), logOnly, deps)
		connect.AssertEqual(t, step.started, 1)
		connect.AssertEqual(t, testingGraceRow(t, ctx, logOnly).endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, logOnly))
		})
		connect.AssertEqual(t, testingGraceCandidates(ctx)[logOnly], true)
		deps.reason = DowngradeGraceEndReasonCustomerCancel
		testingGraceStep(ctx, server.NowUtc().Add(time.Hour), logOnly, deps)
		row := testingGraceRow(t, ctx, logOnly)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindChosen)
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(30*testGraceDay)), true)
	})
}

// QD-1549's detector, inside the 60 s spent pass: a network whose pro balance ended within DetectWindow and that keeps
// a hosted log has its grace started at once, the lapse's end and the kind unknown, and once; a paying network, one
// with no head row and a fall older than the window are not, the last left to the hourly pass; a run takes a page.
func TestDowngradeGraceDetectorStartsAFallWithinAMinute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()
		settings := DefaultDowngradeGraceSettings()

		fallen, downgradeTime := testingFallenNetwork(t, ctx)
		paying := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, paying, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		testingAddProSubscriptionBalance(ctx, paying, now.Add(-time.Hour), now.Add(30*testGraceDay))
		testingGraceHostedLog(t, ctx, paying)
		noLog := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, noLog, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, noLog, 4096), nil)

		result, err := StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.StartedCount, 1)
		row := testingGraceRow(t, ctx, fallen)
		connect.AssertEqual(t, row.kind, "")
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)
		// on the read-only list at once, read as a lapse
		grace := NetworkDowngradeGraceOf(ctx, fallen)
		connect.AssertEqual(t, grace != nil, true)
		connect.AssertEqual(t, grace.EffectiveKind(), NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, testingGraceRow(t, ctx, paying).endTime == nil, true)
		connect.AssertEqual(t, testingGraceRow(t, ctx, noLog).endTime == nil, true)

		result, err = StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), settings)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.StartedCount, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, fallen).endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)

		// the hourly pass reads the kind of the grace the detector started and keeps a lapse's end
		deps := &testingGraceDeps{reason: "payment_failed", mode: server.SidecarDowngradeGraceObserve}
		step := testingGraceStep(ctx, server.NowUtc(), fallen, deps)
		connect.AssertEqual(t, step.started, 0)
		connect.AssertEqual(t, step.kind, 1)
		row = testingGraceRow(t, ctx, fallen)
		connect.AssertEqual(t, row.kind, NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, row.endTime.Equal(downgradeTime.Add(90*testGraceDay)), true)

		older, olderDowngradeTime := testingFallenNetwork(t, ctx)
		narrow := DefaultDowngradeGraceSettings()
		narrow.DetectWindow = 30 * time.Minute
		result, err = StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), narrow)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.StartedCount, 0)
		connect.AssertEqual(t, testingGraceRow(t, ctx, older).endTime == nil, true)
		step = testingGraceStep(ctx, server.NowUtc(), older, &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve})
		connect.AssertEqual(t, step.started, 1)
		connect.AssertEqual(t, testingGraceRow(t, ctx, older).endTime.Equal(olderDowngradeTime.Add(90*testGraceDay)), true)

		first, _ := testingFallenNetwork(t, ctx)
		second, _ := testingFallenNetwork(t, ctx)
		single := DefaultDowngradeGraceSettings()
		single.DetectPageSize = 1
		for range 2 {
			result, err = StartFallenNetworkDowngradeGraces(ctx, server.NowUtc(), single)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.LookedCount, 1)
			connect.AssertEqual(t, result.StartedCount, 1)
		}
		connect.AssertEqual(t, testingGraceRow(t, ctx, first).endTime != nil, true)
		connect.AssertEqual(t, testingGraceRow(t, ctx, second).endTime != nil, true)
	})
}
