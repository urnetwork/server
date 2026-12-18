// A waiter must observe the transaction that released the program lock.
// The default repeatable-read snapshot can predate that transaction.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Let exactly one writer reach the advisory lock while its predecessor
// holds uncommitted changes. Observe PostgreSQL's real lock wait before
// releasing the predecessor. All three database callers run separately.
func earlyAccessAfterProgramCommit(t testing.TB, program string, change func(server.PgTx), write func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	locked := make(chan struct{})
	release := make(chan struct{})
	holder := runPaymentModelTest(func() error {
		server.Tx(ctx, func(tx server.PgTx) {
			lockEarlyAccessProgramInTx(ctx, tx, program)
			change(tx)
			close(locked)
			select {
			case <-release:
			case <-ctx.Done():
				server.Raise(ctx.Err())
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		return nil
	})
	select {
	case <-locked:
	case err := <-holder:
		t.Fatalf("program lock failed: %v", err)
	case <-ctx.Done():
		t.Fatal("program lock timed out")
	}
	waiter := runPaymentModelTest(func() error {
		write()
		return nil
	})
	waitErr := waitForPaymentLockWaiter(ctx, "early_access_request:")
	close(release)
	holderErr, waiterErr := awaitPaymentModelTest(holder), awaitPaymentModelTest(waiter)
	if waitErr != nil || holderErr != nil || waiterErr != nil {
		t.Fatalf("program lock wait %v holder %v waiter %v", waitErr, holderErr, waiterErr)
	}
}

// The second caller's clock can be behind the first. Waiting on the
// advisory lock cannot let it take a place in front of its predecessor.
func TestEarlyAccessJoinReadsCommittedOrder(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program := earlyAccessTestProgram()
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		now := server.NowUtc()
		first, second := server.NewId(), server.NewId()
		var access *NetworkEarlyAccess
		var joined bool
		var joinErr error
		earlyAccessAfterProgramCommit(t, program, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_early_access (network_id, program, state, request_time)
				VALUES ($1, $2, 'waitlisted', $3)
			`, first, program, now))
		}, func() {
			access, joined, joinErr = RequestNetworkEarlyAccess(ctx, second, program, now.Add(-time.Minute))
		})
		if joinErr != nil || !joined || access == nil || access.RequestTime == nil || !now.Before(*access.RequestTime) {
			t.Fatalf("waiter missed the preceding queue timestamp: %+v %v", access, joinErr)
		}
		if place := GetEarlyAccessPlace(ctx, second, program, now); place == nil || place.Position != 2 || place.Waiting != 2 {
			t.Fatalf("the waiter did not join at the end: %+v", place)
		}
	})
}
