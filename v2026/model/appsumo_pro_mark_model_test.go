package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

type appSumoProMarkFixture struct {
	networkId server.Id
	code      *BalanceCode
	balanceId server.Id
}

// A code of the AppSumo batch, made as `balance-code create` makes one, redeemed on a
// network through the redeem path: today's redemption, data only.
func newAppSumoProMarkFixture(t testing.TB, ctx context.Context) *appSumoProMarkFixture {
	t.Helper()
	networkId, _, _ := redeemedBalanceMoveTestNetwork(ctx, "appsumo-pro")
	code, err := CreateBalanceCode(
		ctx,
		10*Tib,
		36500*24*time.Hour,
		UsdToNanoCents(40),
		server.NewId().String(),
		server.NewId().String(),
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	redeemedBalanceMoveTestExec(
		ctx,
		`UPDATE transfer_balance_code SET create_time = $2 WHERE balance_code_id = $1`,
		code.BalanceCodeId,
		time.Date(2026, time.January, 6, 19, 0, 0, 0, time.UTC),
	)
	result, err := RedeemBalanceCode(&RedeemBalanceCodeArgs{Secret: code.Secret, NetworkId: networkId}, ctx)
	if err != nil || result == nil || result.Error != nil || result.TransferBalance == nil {
		t.Fatal("the redeem path did not redeem the code", err, result)
	}
	return &appSumoProMarkFixture{
		networkId: networkId,
		code:      code,
		balanceId: result.TransferBalance.TransferBalanceId,
	}
}

// The mark sets the balance's Pro flag and nothing else, for this one balance: the
// network's other AppSumo balance, and a later redemption, stay data only.
func TestAppSumoProMarkMarksOneBalance(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		f := newAppSumoProMarkFixture(t, ctx)
		other := newAppSumoProMarkFixture(t, ctx)
		eventId := AppSumoProMarkEventId(f.balanceId)
		before := redeemedBalanceMoveTestTables(ctx)
		othersBefore := redeemedBalanceMoveTestTables(ctx, f.balanceId, eventId)
		balanceBefore := redeemedBalanceMoveTestBalance(t, ctx, f.balanceId)
		if balanceBefore.Pro || IsProNetwork(ctx, f.networkId) {
			t.Fatal("fixture: a code redeemed today grants Pro")
		}

		plan, err := PlanAppSumoProMark(ctx, f.networkId, f.balanceId)
		if err != nil || plan.State != AppSumoProMarkStateMark || len(plan.Digest) != 16 || plan.NetworkPro {
			t.Fatalf("dry run %v %+v", err, plan)
		}
		if mismatch, err := CommitAppSumoProMark(ctx, f.networkId, f.balanceId, "0123456789abcdef"); !errors.Is(err, ErrAppSumoProMarkDigestMismatch) || mismatch.Committed {
			t.Fatal("another digest was committed", err)
		}
		if after := redeemedBalanceMoveTestTables(ctx); after != before {
			t.Fatalf("a dry run or a refused commit wrote:\nbefore\n%s\nafter\n%s", before, after)
		}

		marked, err := CommitAppSumoProMark(ctx, f.networkId, f.balanceId, plan.Digest)
		if err != nil || !marked.Committed || marked.NetworkProAfter == nil || !*marked.NetworkProAfter || marked.ProCacheError != "" {
			t.Fatalf("commit %v %+v", err, marked)
		}
		expected := *balanceBefore
		expected.Pro = true
		if balanceAfter := redeemedBalanceMoveTestBalance(t, ctx, f.balanceId); *balanceAfter != expected {
			t.Fatalf("balance after the mark %+v, expected %+v", balanceAfter, expected)
		}
		if othersAfter := redeemedBalanceMoveTestTables(ctx, f.balanceId, eventId); othersAfter != othersBefore {
			t.Fatalf("the mark changed other rows:\nbefore\n%s\nafter\n%s", othersBefore, othersAfter)
		}
		if !IsProNetwork(ctx, f.networkId) || !loadProNetwork(ctx, f.networkId).pro || IsProNetwork(ctx, other.networkId) {
			t.Fatal("Pro is not on exactly the named network")
		}
		var details string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT event_details FROM audit_network_event WHERE event_id = $1 AND network_id = $2 AND event_type = $3`,
				eventId, f.networkId, AuditEventTypeAppSumoProMarked,
			).Scan(&details))
		})
		audit := &appSumoProMarkAudit{}
		server.Raise(json.Unmarshal([]byte(details), audit))
		if audit.Digest != plan.Digest || audit.Mark == nil || audit.Mark.Digest() != plan.Digest {
			t.Fatal("audit event", details)
		}

		// the same commit again finds its mark, also once the balance is used
		redeemedBalanceMoveTestExec(ctx, `UPDATE transfer_balance SET balance_byte_count = balance_byte_count - 1 WHERE balance_id = $1`, f.balanceId)
		afterUse := redeemedBalanceMoveTestTables(ctx)
		again, err := CommitAppSumoProMark(ctx, f.networkId, f.balanceId, plan.Digest)
		if err != nil || again.Committed || again.State != AppSumoProMarkStateMarked {
			t.Fatalf("the commit again %v %+v", err, again)
		}
		if after := redeemedBalanceMoveTestTables(ctx); after != afterUse {
			t.Fatal("the commit again wrote")
		}
		if later := newAppSumoProMarkFixture(t, ctx); IsProNetwork(ctx, later.networkId) {
			t.Fatal("a later redemption grants Pro")
		}
	})
}

// Whatever is not one unused data balance of the batch, on the named network, is
// refused by the dry run and by a commit with the digest from before the change.
func TestAppSumoProMarkRefuses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		const updateBalance = `UPDATE transfer_balance SET `
		const updateCode = `UPDATE transfer_balance_code SET `
		for _, refused := range []struct {
			refusal string
			change  func(f *appSumoProMarkFixture)
		}{
			{"already Pro", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateBalance+`pro = true WHERE balance_id = $1`, f.balanceId)
			}},
			{"the balance is used", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateBalance+`balance_byte_count = balance_byte_count - 1 WHERE balance_id = $1`, f.balanceId)
			}},
			{"1 unsettled escrows", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(
					ctx,
					`INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count, settled) VALUES ($1, $2, 1024, false)`,
					server.NewId(), f.balanceId,
				)
			}},
			{"expired", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateBalance+`end_time = $2 WHERE balance_id = $1`, f.balanceId, server.NowUtc().Add(-time.Minute))
			}},
			{"is not what redeeming", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateBalance+`grant_kind = 'free' WHERE balance_id = $1`, f.balanceId)
			}},
			{"0 balance codes", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`redeem_balance_id = $2 WHERE balance_code_id = $1`, f.code.BalanceCodeId, server.NewId())
			}},
			{"is cancelled", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`cancel_time = $2 WHERE balance_code_id = $1`, f.code.BalanceCodeId, server.NowUtc())
			}},
			{"does not name network", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`network_id = $2 WHERE balance_code_id = $1`, f.code.BalanceCodeId, server.NewId())
			}},
			// a data code that was sold: made for a payment, for another amount, on
			// another day, for another price, for another term
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`purchase_event_id = $2 WHERE balance_code_id = $1`, f.code.BalanceCodeId, "cs_test_"+f.code.BalanceCodeId.String())
			}},
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`balance_byte_count = 1024 WHERE balance_code_id = $1`, f.code.BalanceCodeId)
			}},
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`create_time = create_time + interval '1 day' WHERE balance_code_id = $1`, f.code.BalanceCodeId)
			}},
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`net_revenue_nano_cents = 1 WHERE balance_code_id = $1`, f.code.BalanceCodeId)
			}},
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`end_time = end_time - interval '1 day' WHERE balance_code_id = $1`, f.code.BalanceCodeId)
			}},
			{"not of the AppSumo batch", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestExec(ctx, updateCode+`kind = $2 WHERE balance_code_id = $1`, f.code.BalanceCodeId, BalanceCodeKindProGift)
			}},
			{"no network has id", func(f *appSumoProMarkFixture) {
				redeemedBalanceMoveTestDeleteNetwork(ctx, f.networkId)
			}},
			{"the balance is on network", func(f *appSumoProMarkFixture) {
				f.networkId, _, _ = redeemedBalanceMoveTestNetwork(ctx, "appsumo-pro-other")
			}},
			{"no balance has id", func(f *appSumoProMarkFixture) {
				f.balanceId = server.NewId()
			}},
		} {
			f := newAppSumoProMarkFixture(t, ctx)
			allowed, err := PlanAppSumoProMark(ctx, f.networkId, f.balanceId)
			if err != nil || allowed.State != AppSumoProMarkStateMark {
				t.Fatalf("fixture %v %+v", err, allowed)
			}
			refused.change(f)
			before := redeemedBalanceMoveTestTables(ctx)
			plan, err := PlanAppSumoProMark(ctx, f.networkId, f.balanceId)
			if err != nil || plan.State != AppSumoProMarkStateRefused || plan.Digest != "" ||
				!strings.Contains(strings.Join(plan.Refusals, "\n"), refused.refusal) {
				t.Errorf("%s: %v %+v", refused.refusal, err, plan)
			}
			if commit, err := CommitAppSumoProMark(ctx, f.networkId, f.balanceId, allowed.Digest); !errors.Is(err, ErrAppSumoProMarkRefused) || commit == nil || commit.Committed {
				t.Errorf("%s: committed %v %+v", refused.refusal, err, commit)
			}
			if after := redeemedBalanceMoveTestTables(ctx); after != before {
				t.Errorf("%s: a refusal wrote", refused.refusal)
			}
		}
	})
}
