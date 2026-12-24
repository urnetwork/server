//go:build sidecar_pending

// The Chutes prepaid account model on the private T3 stack. Fixtures use synthetic account identities and times.

package computet3

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// An Env over the same database, reporting when the second reservation's transaction starts.
type computeUsdcT3Env struct {
	operator.Env
	db operator.Db
}

// Grants the fixture's database.
func (self *computeUsdcT3Env) Db() (operator.Db, error) {
	return self.db, nil
}

// A database that announces entry to a transaction before the store attempts to lock the row.
type computeUsdcT3Db struct {
	db    operator.Db
	start func()
}

// Uses the private stack's connection path.
func (self *computeUsdcT3Db) Db(ctx context.Context, run func(operator.DbConn) error, options ...operator.DbOption) error {
	return self.db.Db(ctx, run, options...)
}

// Reports the start of the transaction before running the store's callback.
func (self *computeUsdcT3Db) Tx(ctx context.Context, run func(operator.DbTx) error, options ...operator.DbOption) error {
	return self.db.Tx(ctx, func(tx operator.DbTx) error {
		self.start()
		return run(tx)
	}, options...)
}

// An account with an initial synthetic balance and a fixture's starting time.
func testComputeUsdcT3Account(t3 *computeT3, units int64) (model.ComputeUsdcAccountRef, time.Time) {
	t3.t.Helper()
	account := model.ComputeUsdcAccountRef{
		Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: "test-usdc-account", UnitId: "test-unit",
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, account, model.ComputeUsdcBalance{Units: units, ReadTime: now}, nil); err != nil {
		t3.t.Fatalf("initial observation: %v", err)
	}
	return account, now
}

// The second reservation overlaps the first and sees the committed hold. A NOWAIT probe also establishes that
// the first check holds the account row lock before it writes anything.
func TestComputeUsdcReservationsSerializeOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		account, now := testComputeUsdcT3Account(t3, 10)
		first, second := sidecar.NewId(), sidecar.NewId()
		ctx, cancel := context.WithCancel(t3.ctx)
		firstChecking := make(chan struct{})
		beginFirstCheck := sync.OnceFunc(func() { close(firstChecking) })
		firstRelease := make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(firstRelease) })
		secondStarted := make(chan struct{})
		secondEnv := &computeUsdcT3Env{Env: t3.env, db: &computeUsdcT3Db{
			db: t3.db, start: sync.OnceFunc(func() { close(secondStarted) }),
		}}
		firstResult, secondResult := make(chan error, 1), make(chan error, 1)
		var workers sync.WaitGroup
		defer func() {
			releaseFirst()
			cancel()
			workers.Wait()
		}()
		workers.Go(func() {
			firstResult <- model.ComputeUsdcReserve(t3.env, ctx, account, first, 7, now, func(state model.ComputeUsdcAccountState) error {
				if state.Balance == nil || state.Balance.Units != 10 || state.HeldUnits != 0 || state.UnreflectedUnits != 0 {
					return fmt.Errorf("first reservation read %+v", state)
				}
				beginFirstCheck()
				select {
				case <-firstRelease:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		})
		select {
		case <-firstChecking:
		case err := <-firstResult:
			t3.t.Fatalf("the first reservation did not reach its check: %v", err)
		}
		if err := t3.exec(`
			SELECT 1 FROM compute_usdc_account WHERE provider = $1 AND account_id = $2 FOR UPDATE NOWAIT
		`, account.Provider, account.AccountId); !computeT3SqlState(err, "55P03") {
			t3.t.Fatalf("the first capacity check did not lock the account: %v", err)
		}

		errCapacity := errors.New("fixture account has insufficient room")
		workers.Go(func() {
			secondResult <- model.ComputeUsdcReserve(secondEnv, ctx, account, second, 4, now, func(state model.ComputeUsdcAccountState) error {
				if state.Balance == nil || state.Balance.Units != 10 || state.HeldUnits != 7 || state.UnreflectedUnits != 0 {
					return fmt.Errorf("second reservation read %+v", state)
				}
				return errCapacity
			})
		})
		select {
		case <-secondStarted:
		case err := <-secondResult:
			t3.t.Fatalf("the second reservation did not start: %v", err)
		}
		releaseFirst()
		if err := <-firstResult; err != nil {
			t3.t.Fatalf("first reservation: %v", err)
		}
		if err := <-secondResult; !errors.Is(err, errCapacity) {
			t3.t.Fatalf("second reservation: %v", err)
		}
		if held := t3.queryInt(`SELECT held_units FROM compute_usdc_account`); held != 7 {
			t3.t.Fatalf("account holds %d units", held)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_usdc_request WHERE request_id = $1`, second); count != 0 {
			t3.t.Fatalf("refused request left %d rows", count)
		}
	})
}

// A matching billing lookup allows the billing id to be claimed for this request only.
func testComputeUsdcT3Settle(t3 *computeT3, charge model.ComputeUsdcCharge, now time.Time) (bool, error) {
	t3.t.Helper()
	matched, _, err := model.ComputeUsdcSettle(t3.env, t3.ctx, charge, now, func(billingRequest func(string, string) (operator.Id, error)) bool {
		requestId, err := billingRequest(charge.BillingScope, charge.ProviderRequestId)
		return err == nil && (requestId == (operator.Id{}) || requestId == charge.RequestId)
	})
	return matched, err
}

// Billing claims are unique to the request, replay matches only the same charge, and release frees only an open hold.
func TestComputeUsdcSettlementAndReleaseOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		account, now := testComputeUsdcT3Account(t3, 40)
		first, second := sidecar.NewId(), sidecar.NewId()
		for _, requestId := range []operator.Id{first, second} {
			if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, requestId, 8, now,
				func(model.ComputeUsdcAccountState) error { return nil }); err != nil {
				t3.t.Fatal(err)
			}
		}
		charge := model.ComputeUsdcCharge{
			Account: account, RequestId: first, BillingScope: "test-billing-scope", ProviderRequestId: "test-provider-request", Units: 5,
		}
		overHold := charge
		overHold.Units = 9
		if matched, err := testComputeUsdcT3Settle(t3, overHold, now); matched || err != nil {
			t3.t.Fatalf("settlement above its hold: %v, %v", matched, err)
		}
		if matched, err := testComputeUsdcT3Settle(t3, charge, now); !matched || err != nil {
			t3.t.Fatalf("fresh settlement: %v, %v", matched, err)
		}
		noUsage := func(func(string, string) (operator.Id, error)) bool {
			t3.t.Error("a settled request asked to reconcile fresh usage")
			return false
		}
		if matched, replayed, err := model.ComputeUsdcSettle(t3.env, t3.ctx, charge, now.Add(time.Minute), noUsage); !matched || !replayed || err != nil {
			t3.t.Fatalf("identical settlement: %v, %v, %v", matched, replayed, err)
		}
		mismatch := charge
		mismatch.Units++
		if matched, replayed, err := model.ComputeUsdcSettle(t3.env, t3.ctx, mismatch, now, noUsage); matched || !replayed || err != nil {
			t3.t.Fatalf("settlement replay for another amount: %v, %v, %v", matched, replayed, err)
		}
		duplicateBilling := charge
		duplicateBilling.RequestId = second
		if matched, err := testComputeUsdcT3Settle(t3, duplicateBilling, now); matched || err != nil {
			t3.t.Fatalf("settlement with another request's billing id: %v, %v", matched, err)
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, first, now); !errors.Is(err, model.ErrComputeUsdcRequestNotReserved) {
			t3.t.Fatalf("release of a served request: %v", err)
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, second, now); err != nil {
			t3.t.Fatalf("release of an open hold: %v", err)
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, second, now); !errors.Is(err, model.ErrComputeUsdcRequestNotReserved) {
			t3.t.Fatalf("repeated release: %v", err)
		}
		for _, requestId := range []operator.Id{first, second} {
			err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, requestId, 8, now,
				func(model.ComputeUsdcAccountState) error { return errors.New("duplicate reached capacity check") })
			if !errors.Is(err, model.ErrComputeUsdcRequestReserved) {
				t3.t.Fatalf("fresh reserve of an existing id: %v", err)
			}
		}
		if held := t3.queryInt(`SELECT held_units FROM compute_usdc_account`); held != 0 {
			t3.t.Fatalf("account holds %d units after settlement and release", held)
		}
		if unreflected := t3.queryInt(`SELECT unreflected_units FROM compute_usdc_account`); unreflected != 5 {
			t3.t.Fatalf("account has %d units still to reflect", unreflected)
		}
		if err := t3.exec(`
			INSERT INTO compute_usdc_request
				(request_id, provider, account_id, unit_id, held_units, served_units, state, billing_scope, provider_request_id,
					reserve_time, settle_time)
			VALUES ($1, $2, $3, $4, 8, 5, 2, $5, $6, $7, $7)
		`, sidecar.NewId(), account.Provider, account.AccountId, account.UnitId, charge.BillingScope, charge.ProviderRequestId,
			now); !computeT3SqlState(err, "23505") {
			t3.t.Fatalf("database accepted another request with a claimed billing id: %v", err)
		}
	})
}

// A fresh balance carries an acknowledged cost out of exposure once, and an older value cannot replace it.
func TestComputeUsdcBalanceReflectionOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		account, now := testComputeUsdcT3Account(t3, 40)
		first, held := sidecar.NewId(), sidecar.NewId()
		for _, requestId := range []operator.Id{first, held} {
			if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, requestId, 8, now,
				func(model.ComputeUsdcAccountState) error { return nil }); err != nil {
				t3.t.Fatal(err)
			}
		}
		if matched, err := testComputeUsdcT3Settle(t3, model.ComputeUsdcCharge{
			Account: account, RequestId: first, BillingScope: "test-scope", ProviderRequestId: "test-bill", Units: 5,
		}, now); !matched || err != nil {
			t3.t.Fatalf("settlement: %v, %v", matched, err)
		}
		latest := now.Add(2 * time.Minute)
		if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, account, model.ComputeUsdcBalance{Units: 35, ReadTime: latest}, nil); err != nil {
			t3.t.Fatalf("newest observation: %v", err)
		}
		if unreflected := t3.queryInt(`SELECT unreflected_units FROM compute_usdc_account`); unreflected != 5 {
			t3.t.Fatalf("observation without a reflected id removed cost: %d", unreflected)
		}
		older := model.ComputeUsdcBalance{Units: 500, ReadTime: latest.Add(-time.Minute)}
		for range 2 {
			if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, account, older, []operator.Id{first, held, first}); err != nil {
				t3.t.Fatalf("older observation with reflected ids: %v", err)
			}
		}
		alternateUnit := account
		alternateUnit.UnitId = "test-other-unit"
		if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, alternateUnit,
			model.ComputeUsdcBalance{Units: 999, ReadTime: latest.Add(time.Minute)}, nil); !errors.Is(err, model.ErrComputeUsdcInput) {
			t3.t.Fatalf("an observation in a different unit: %v", err)
		}
		errInspected := errors.New("fixture inspected the locked account")
		if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, sidecar.NewId(), 1, latest, func(state model.ComputeUsdcAccountState) error {
			if state.Balance == nil || state.Balance.Units != 35 || !state.Balance.ReadTime.Equal(latest) ||
				state.UnreflectedUnits != 0 || state.HeldUnits != 8 {
				return fmt.Errorf("reserve read %+v with balance %+v", state, state.Balance)
			}
			return errInspected
		}); !errors.Is(err, errInspected) {
			t3.t.Fatalf("account after observations: %v", err)
		}
		if count := t3.queryInt(`SELECT count(*) FROM compute_usdc_request WHERE reflected_time IS NOT NULL`); count != 1 {
			t3.t.Fatalf("expected only the served request to reflect, got %d requests", count)
		}
	})
}

// compute-1's ttl (QD-1793): a prune deletes released requests and reflected served ones past its cutoff, oldest
// first and at most its count a run, and keeps an open hold and a served cost no balance reflects yet, whatever their
// age, so no account's exposure changes.
func TestComputeUsdcRequestPruneOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		account, now := testComputeUsdcT3Account(t3, 80)
		open, released, reflected, unreflected, recent := sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
		for _, requestId := range []operator.Id{open, released, reflected, unreflected, recent} {
			if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, requestId, 8, now,
				func(model.ComputeUsdcAccountState) error { return nil }); err != nil {
				t3.t.Fatal(err)
			}
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, released, now); err != nil {
			t3.t.Fatal(err)
		}
		for i, requestId := range []operator.Id{reflected, unreflected} {
			if matched, err := testComputeUsdcT3Settle(t3, model.ComputeUsdcCharge{
				Account: account, RequestId: requestId, BillingScope: "test-scope",
				ProviderRequestId: fmt.Sprintf("test-bill-%d", i), Units: 5,
			}, now.Add(time.Duration(i)*time.Second)); !matched || err != nil {
				t3.t.Fatalf("settlement %d: %v, %v", i, matched, err)
			}
		}
		if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, account,
			model.ComputeUsdcBalance{Units: 75, ReadTime: now.Add(time.Minute)}, []operator.Id{reflected}); err != nil {
			t3.t.Fatal(err)
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, recent, now.Add(2*time.Hour)); err != nil {
			t3.t.Fatal(err)
		}
		remaining := func() map[operator.Id]bool {
			rows := map[operator.Id]bool{}
			for _, requestId := range []operator.Id{open, released, reflected, unreflected, recent} {
				if t3.queryInt(`SELECT count(*) FROM compute_usdc_request WHERE request_id = $1`, requestId) == 1 {
					rows[requestId] = true
				}
			}
			return rows
		}

		cutoff := now.Add(time.Hour)
		for i, want := range []int64{1, 1, 0} {
			if deleted, err := model.ComputeUsdcRequestPrune(t3.env, t3.ctx, cutoff, 1); deleted != want || err != nil {
				t3.t.Fatalf("prune %d before the cutoff: %d, %v", i, deleted, err)
			}
		}
		if rows := remaining(); len(rows) != 3 || !rows[open] || !rows[unreflected] || !rows[recent] {
			t3.t.Fatalf("after the first cutoff the rows %v remain", rows)
		}
		if deleted, err := model.ComputeUsdcRequestPrune(t3.env, t3.ctx, now.Add(3*time.Hour), 10); deleted != 1 || err != nil {
			t3.t.Fatalf("prune past the recent release: %d, %v", deleted, err)
		}
		if rows := remaining(); len(rows) != 2 || !rows[open] || !rows[unreflected] {
			t3.t.Fatalf("after the second cutoff the rows %v remain", rows)
		}
		if held := t3.queryInt(`SELECT held_units FROM compute_usdc_account`); held != 8 {
			t3.t.Fatalf("account holds %d units after the prunes", held)
		}
		if unreflectedUnits := t3.queryInt(`SELECT unreflected_units FROM compute_usdc_account`); unreflectedUnits != 5 {
			t3.t.Fatalf("account has %d units still to reflect after the prunes", unreflectedUnits)
		}
	})
}

// What a call holds and what its account spent since an instant, as K_P's signer reads them: every open hold counts
// whole whenever it was made, a served call at what it cost from the instant it settled in, a released one not at all.
// A request with no open hold of this account and unit reads nothing.
func TestComputeUsdcSpendOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		account, now := testComputeUsdcT3Account(t3, 200)
		midnight := now.Truncate(24 * time.Hour)
		old, today, released, open, asked := sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
		for i, requestId := range []operator.Id{old, today, released, open, asked} {
			if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, requestId, int64(8+i), now.Add(-24*time.Hour),
				func(model.ComputeUsdcAccountState) error { return nil }); err != nil {
				t3.t.Fatal(err)
			}
		}
		for requestId, at := range map[operator.Id]time.Time{old: midnight.Add(-time.Second), today: midnight} {
			if matched, err := testComputeUsdcT3Settle(t3, model.ComputeUsdcCharge{
				Account: account, RequestId: requestId, BillingScope: "test-scope", ProviderRequestId: requestId.String(), Units: 5,
			}, at); !matched || err != nil {
				t3.t.Fatalf("settlement: %v, %v", matched, err)
			}
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, released, now); err != nil {
			t3.t.Fatal(err)
		}
		// open's 11, asked's 12 and today's 5
		if held, spent, err := model.ComputeUsdcSpend(t3.env, t3.ctx, account, asked, midnight); err != nil || held != 12 || spent != 28 {
			t3.t.Fatalf("held %d, spent %d, %v", held, spent, err)
		}
		if held, spent, err := model.ComputeUsdcSpend(t3.env, t3.ctx, account, asked, midnight.Add(-24*time.Hour)); err != nil || held != 12 || spent != 33 {
			t3.t.Fatalf("from the day before: held %d, spent %d, %v", held, spent, err)
		}
		other := account
		other.UnitId = "test-other-unit"
		for label, read := range map[string]func() (int64, int64, error){
			"a served call": func() (int64, int64, error) { return model.ComputeUsdcSpend(t3.env, t3.ctx, account, today, midnight) },
			"a released call": func() (int64, int64, error) {
				return model.ComputeUsdcSpend(t3.env, t3.ctx, account, released, midnight)
			},
			"no call": func() (int64, int64, error) {
				return model.ComputeUsdcSpend(t3.env, t3.ctx, account, sidecar.NewId(), midnight)
			},
			"another unit": func() (int64, int64, error) { return model.ComputeUsdcSpend(t3.env, t3.ctx, other, asked, midnight) },
		} {
			if held, spent, err := read(); !errors.Is(err, model.ErrComputeUsdcRequestNotReserved) || held != 0 || spent != 0 {
				t3.t.Errorf("%s: held %d, spent %d, %v", label, held, spent, err)
			}
		}
	})
}
