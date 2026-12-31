// Payout fixtures observe durable consumption before invoking the same bounded
// debit worker used in production. Redis observation failures are never zero.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
)

// The applied debit takes the contract's escrow row away. Such a contract counts as
// a settled escrow with the bytes its reports come to, not with what left the
// balance: credit = initial - settled still compares two records.
// Keep terminal consumption separate from metadata written by the debit owner.
// Pending Redis tokens still carry their original reservation until that owner.
type payoutDebitTestState struct {
	networkId                              server.Id
	initial, credit, pendingBytes, settled ByteCount
	unmaterialized, pendingReserved        ByteCount
	legacy, reserved                       ByteCount
	pending, applied, escrows, invalid     int
	settledEscrows, unmaterializedEscrows  int
	anchors, invalidReservations           int
	anchorRows                             string
	inWindow                               bool
}

// Only an acknowledged missing key represents zero. Malformed replies,
// connection failures and cancellation fail the conservation observation.
func readPayoutDebitTestState(t testing.TB, ctx context.Context, balanceId server.Id) payoutDebitTestState {
	t.Helper()
	var state payoutDebitTestState
	var anchorIds []server.Id
	var pendingDebits []transferDebit
	pendingContractIdByteCounts := map[server.Id]ByteCount{}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_id,start_balance_byte_count,balance_byte_count,
			start_time <= clock_timestamp() AT TIME ZONE 'UTC' AND clock_timestamp() AT TIME ZONE 'UTC' < end_time
			FROM transfer_balance WHERE balance_id=$1`, balanceId).Scan(&state.networkId, &state.initial, &state.credit, &state.inWindow))
		rows, err := conn.Query(ctx, `SELECT contract_id,debit_byte_count,applied
			FROM transfer_debit_journal WHERE balance_id=$1`, balanceId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var debit transferDebit
				server.Raise(rows.Scan(&debit.contractId, &debit.amount, &debit.applied))
				if debit.applied {
					state.applied++
				} else {
					state.pending++
					state.pendingBytes += debit.amount
					pendingDebits = append(pendingDebits, debit)
				}
			}
		})
		// A pending native settlement has exact journal authority, while a live
		// zero-byte anchor has none. Only the debit worker materializes metadata.
		rows, err = conn.Query(ctx, `SELECT escrow.contract_id,
			COALESCE(escrow.settled AND escrow.redis_reserved AND escrow.settle_time IS NOT NULL
				AND escrow.payout_byte_count IS NOT NULL AND escrow.payout_byte_count >= 0
				AND escrow.payout_byte_count <= escrow.balance_byte_count
				AND (debit.contract_id IS NULL OR (debit.applied AND debit.debit_byte_count=escrow.payout_byte_count)), false),
			COALESCE(NOT escrow.settled AND escrow.redis_reserved AND escrow.settle_time IS NULL
				AND escrow.payout_byte_count IS NULL AND contract.outcome IS NOT NULL
				AND debit.contract_id IS NOT NULL AND NOT debit.applied
				AND debit.debit_byte_count >= 0 AND debit.debit_byte_count <= escrow.balance_byte_count, false),
			COALESCE(NOT escrow.settled AND NOT escrow.redis_reserved AND escrow.balance_byte_count=0
				AND escrow.payout_byte_count IS NULL AND escrow.settle_time IS NULL
				AND contract.contract_id IS NOT NULL AND contract.transfer_byte_count=0
				AND contract.companion_contract_id IS NULL AND contract.outcome IS NULL AND NOT contract.dispute
				AND NOT EXISTS (SELECT 1 FROM transfer_debit_journal AS debit
					WHERE debit.contract_id=escrow.contract_id AND debit.balance_id=escrow.balance_id), false),
			escrow.payout_byte_count,debit.debit_byte_count,escrow.balance_byte_count,
			jsonb_build_object('escrow',to_jsonb(escrow),'contract',to_jsonb(contract))::text
			FROM transfer_escrow AS escrow LEFT JOIN transfer_contract AS contract USING (contract_id)
			LEFT JOIN transfer_debit_journal AS debit ON debit.contract_id=escrow.contract_id AND debit.balance_id=escrow.balance_id
			WHERE escrow.balance_id=$1 ORDER BY escrow.contract_id`, balanceId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var contractId server.Id
				var settled, unmaterialized, anchor bool
				var payout, consumption *ByteCount
				var reservation ByteCount
				var originalRows string
				server.Raise(rows.Scan(&contractId, &settled, &unmaterialized, &anchor, &payout, &consumption, &reservation, &originalRows))
				state.escrows++
				switch {
				case settled:
					if consumption == nil && contractUserCuts.get(ctx, conn).SideRecords {
						t.Fatalf("contract %s keeps its reservation row after its debit", contractId)
					}
					state.settledEscrows++
					state.settled += *payout
				case unmaterialized:
					state.unmaterializedEscrows++
					state.unmaterialized += *consumption
					pendingContractIdByteCounts[contractId] = reservation
				case anchor:
					state.anchors++
					state.anchorRows += originalRows + "\n"
					anchorIds = append(anchorIds, contractId)
				default:
					state.invalid++
				}
			}
		})
		var goneCount int
		var goneByteCount ByteCount
		server.Raise(conn.QueryRow(ctx, `SELECT count(*), COALESCE(sum(`+contractTestReportedByteCountSql+`),0)::bigint
			FROM transfer_contract AS contract
			WHERE contract.payer_network_id=$1 AND contract.outcome IS NOT NULL AND contract.provider_usage IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM transfer_escrow WHERE contract_id=contract.contract_id)
				AND NOT EXISTS (SELECT 1 FROM transfer_debit_journal WHERE contract_id=contract.contract_id)`,
			state.networkId).Scan(&goneCount, &goneByteCount))
		state.escrows += goneCount
		state.settledEscrows += goneCount
		state.settled += goneByteCount
	})
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := server.RedisWithDeadline(bounded, func(client server.RedisClient) error {
		keys := redisContractReservationKeys(balanceId)
		for _, counter := range []struct {
			key   string
			value *ByteCount
		}{{key: netEscrowKey(balanceId), value: &state.legacy}, {key: redisContractReservationKeys(balanceId)[0], value: &state.reserved}} {
			value, err := client.Get(bounded, counter.key).Int64()
			if errors.Is(err, redis.Nil) {
				value = 0
			} else if err != nil {
				return fmt.Errorf("observe payout reservation %s: %w", counter.key, err)
			}
			if value < 0 {
				return fmt.Errorf("negative payout reservation %s: %d", counter.key, value)
			}
			*counter.value = ByteCount(value)
		}
		for _, debit := range pendingDebits {
			amount, err := client.HGet(bounded, keys[1], debit.contractId.String()).Int64()
			if errors.Is(err, redis.Nil) {
				state.invalidReservations++
				continue
			}
			if err != nil {
				return fmt.Errorf("observe pending payout reservation token %s: %w", debit.contractId, err)
			}
			reservation, retained := pendingContractIdByteCounts[debit.contractId]
			if amount < debit.amount || (retained && amount != reservation) {
				state.invalidReservations++
			}
			if amount >= 0 {
				state.pendingReserved += ByteCount(amount)
			}
		}
		for _, contractId := range anchorIds {
			if err := client.HGet(bounded, keys[1], contractId.String()).Err(); err != redis.Nil {
				if err != nil {
					return fmt.Errorf("observe live zero anchor reservation token %s: %w", contractId, err)
				}
				return fmt.Errorf("live zero anchor unexpectedly has a reservation token: %s", contractId)
			}
			for _, key := range []string{keys[2], keys[4]} {
				if err := client.ZScore(bounded, key, contractId.String()).Err(); err != redis.Nil {
					if err != nil {
						return fmt.Errorf("observe live zero anchor lease/recovery marker %s: %w", contractId, err)
					}
					return fmt.Errorf("live zero anchor unexpectedly has a reservation lease/recovery marker: %s", contractId)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("payout debit reservation is unavailable, not zero: %v", err)
	}
	return state
}

type payoutDebitTestSweep struct {
	contractId, networkId server.Id
	bytes                 ByteCount
	revenue               NanoCents
	providers             string
}

// Capture complete provider allocations so draining payer debt cannot change
// their identities or mint another account payout. An earnings row need not name
// the payer's balance, so the grant's are those of its network's contracts.
func readPayoutDebitTestSweeps(t testing.TB, ctx context.Context, balanceId server.Id) []payoutDebitTestSweep {
	t.Helper()
	var networkId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_id FROM transfer_balance WHERE balance_id=$1`, balanceId).Scan(&networkId))
	})
	return readPayoutDebitTestNetworkSweeps(t, ctx, networkId)
}

// The same by the payer's network, also once the grant is deleted.
func readPayoutDebitTestNetworkSweeps(t testing.TB, ctx context.Context, payerNetworkId server.Id) []payoutDebitTestSweep {
	t.Helper()
	var sweeps []payoutDebitTestSweep
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT contract_id,network_id,payout_byte_count,
			payout_net_revenue_nano_cents,provider_payouts::text FROM transfer_escrow_sweep
			WHERE contract_id IN (SELECT contract_id FROM transfer_contract WHERE payer_network_id=$1)
			ORDER BY contract_id,network_id`, payerNetworkId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var sweep payoutDebitTestSweep
				server.Raise(rows.Scan(&sweep.contractId, &sweep.networkId, &sweep.bytes, &sweep.revenue, &sweep.providers))
				sweeps = append(sweeps, sweep)
			}
		})
	})
	return sweeps
}

// Fully consumed grants use the same conservation check as a partial final
// settlement. Neither fixture has an implicit background debit worker.
func assertPayoutDebitTestConsumedAndDrained(t testing.TB, ctx context.Context, balanceId server.Id, want ByteCount) {
	t.Helper()
	assertPayoutDebitTestConsumptionAndDrain(t, ctx, balanceId, want, want)
}

// Preserve prior applied consumption while each new settlement retains its
// exact journal and original reservation until the next independent debit.
func assertPayoutDebitTestConsumptionAndDrain(t testing.TB, ctx context.Context, balanceId server.Id, initial, consumed ByteCount) {
	t.Helper()
	before := readPayoutDebitTestState(t, ctx, balanceId)
	if consumed < 0 || consumed > initial || before.initial != initial || before.settled < 0 || before.settled > consumed ||
		before.credit != initial-before.settled || before.pendingBytes != consumed-before.settled || before.unmaterialized != before.pendingBytes ||
		before.pending+before.settledEscrows <= 0 || before.pending != before.unmaterializedEscrows ||
		before.escrows != before.settledEscrows+before.unmaterializedEscrows+before.anchors ||
		before.applied != 0 || before.invalid != 0 || before.invalidReservations != 0 ||
		before.legacy != 0 || before.reserved != before.pendingReserved || before.reserved < before.pendingBytes || before.reserved > before.credit {
		t.Fatalf("settled grant did not retain exact asynchronous consumption: state=%+v initial=%d consumed=%d", before, initial, consumed)
	}
	drainPayoutDebitTestPending(t, ctx, balanceId, before)
}

// Check public available credit before writeback, including durable journals
// whose paid contract metadata has already expired. A one-balance public page
// selects the exact grant using its preceding UUID; unrelated pending grants
// remain untouched. Replaying the empty exact worker cannot debit twice.
func drainPayoutDebitTestPending(t testing.TB, ctx context.Context, balanceId server.Id, before payoutDebitTestState) {
	t.Helper()
	if before.pending < 0 || before.applied != 0 || before.pendingBytes < 0 || before.pendingBytes > before.credit ||
		before.legacy != 0 || before.invalid != 0 || before.invalidReservations != 0 ||
		before.reserved != before.pendingReserved || before.reserved < before.pendingBytes || before.reserved > before.credit {
		t.Fatalf("pending debit fixture lacks exact retained consumption: %+v", before)
	}
	wantAvailable := ByteCount(0)
	if before.inWindow {
		wantAvailable = before.credit - before.reserved
	}
	if available := GetActiveTransferBalanceByteCount(ctx, before.networkId); available != wantAvailable {
		t.Fatalf("pending consumed credit became spendable: got=%d want=%d", available, wantAvailable)
	}
	shard := transferDebitShard(balanceId)
	previous := balanceId
	for index := len(previous) - 1; ; index-- {
		if index < 0 {
			t.Fatal("synthetic balance has no preceding UUID")
		}
		if previous[index] != 0 {
			previous[index]--
			break
		}
		previous[index] = 255
	}
	sweeps := readPayoutDebitTestSweeps(t, ctx, balanceId)
	accounts := map[server.Id]contractPayoutTestAmount{
		before.networkId: contractPayoutTestAccountAmount(t, ctx, before.networkId),
	}
	for _, sweep := range sweeps {
		accounts[sweep.networkId] = contractPayoutTestAccountAmount(t, ctx, sweep.networkId)
	}
	state := before
	// The pages check the fair traversal's exact cursor, so they make no stale
	// visit. A stale visit moves no cursor: once the grant's oldest debit is
	// StaleAge old, as after a slow fixture, it drains the grant first, and the
	// fair traversal finds no balance after the cursor and ends the page
	// (TestEscrow on a loaded -race run, 2026-12-11).
	pages := testingWithTransferDebitFlushSettings(ctx, func(settings *transferDebitFlushSettings) { settings.StaleBatches = 0 })
	// A page's visit flushes the grant again after each full batch, up to
	// its settings' BatchesPerVisit batches while the page has time, so it may
	// take every pending row at once. Every page but the last takes whole
	// batches, so one batch per page bounds the page count.
	pageLimit := (before.pending + defaultTransferDebitFlushSettings().BatchSize - 1) / defaultTransferDebitFlushSettings().BatchSize
	for page := 0; state.pending > 0; page++ {
		if page >= pageLimit {
			t.Fatalf("public debit pages did not drain the grant within %d pages: %+v", pageLimit, state)
		}
		result, err := FlushTransferDebits(pages, shard, &previous, 1)
		if err != nil || result.Failed != 0 || result.Busy != 0 || result.Balances != 1 || !result.More ||
			result.LastBalanceId == nil || *result.LastBalanceId != balanceId {
			t.Fatalf("public debit page did not retain the exact bounded grant cursor: %+v %v", result, err)
		}
		next := readPayoutDebitTestState(t, ctx, balanceId)
		removed := state.pending - next.pending
		debit := state.pendingBytes - next.pendingBytes
		releasedReservation := state.pendingReserved - next.pendingReserved
		projected := state.unmaterializedEscrows - next.unmaterializedEscrows
		projectedBytes := state.unmaterialized - next.unmaterialized
		if removed <= 0 || removed > defaultTransferDebitFlushSettings().BatchesPerVisit*defaultTransferDebitFlushSettings().BatchSize ||
			(0 < next.pending && removed%defaultTransferDebitFlushSettings().BatchSize != 0) || result.Applied != removed || result.Released != removed ||
			debit < 0 || releasedReservation < debit || projected < 0 || projected > removed || projectedBytes < 0 || projectedBytes > debit ||
			next.applied != 0 || next.credit != state.credit-debit || next.reserved != state.reserved-releasedReservation ||
			next.pendingReserved != next.reserved || next.invalidReservations != 0 || next.legacy != 0 ||
			next.settled != state.settled+projectedBytes || next.invalid != before.invalid || next.escrows != before.escrows ||
			next.settledEscrows != state.settledEscrows+projected || next.anchors != before.anchors || next.anchorRows != before.anchorRows {
			t.Fatalf("public debit page did not conserve exact consumption: before=%+v after=%+v result=%+v", state, next, result)
		}
		wantAvailable = 0
		if next.inWindow {
			wantAvailable = next.credit - next.reserved
		}
		if available := GetActiveTransferBalanceByteCount(ctx, before.networkId); available != wantAvailable {
			t.Fatalf("public debit page changed available credit: got=%d want=%d", available, wantAvailable)
		}
		state = next
	}
	if state.credit != before.credit-before.pendingBytes || state.pending != 0 || state.applied != 0 || state.pendingBytes != 0 || state.reserved != 0 ||
		state.unmaterialized != 0 || state.unmaterializedEscrows != 0 || state.settled != before.settled+before.unmaterialized ||
		state.settledEscrows != before.settledEscrows+before.unmaterializedEscrows {
		t.Fatalf("public debit pages left consumed credit or liability: %+v", state)
	}
	applied, released, busy, err := flushTransferDebitBalance(ctx, balanceId)
	if err != nil || applied != 0 || released != 0 || busy {
		t.Fatalf("empty exact debit replay changed the journal: applied=%d released=%d busy=%t err=%v", applied, released, busy, err)
	}
	if after := readPayoutDebitTestState(t, ctx, balanceId); after != state {
		t.Fatalf("debit replay changed settled credit: before=%+v after=%+v", state, after)
	}
	if after := readPayoutDebitTestSweeps(t, ctx, balanceId); !slices.Equal(sweeps, after) {
		t.Fatalf("payer debit changed provider allocations: before=%+v after=%+v", sweeps, after)
	}
	for networkId, amount := range accounts {
		if after := contractPayoutTestAccountAmount(t, ctx, networkId); after != amount {
			t.Fatalf("payer debit changed provider account %s: before=%+v after=%+v", networkId, amount, after)
		}
	}
}
