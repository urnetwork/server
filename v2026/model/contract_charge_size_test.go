// A contract with a reservation charges its payer and pays its provider the
// mean of both reports, at most the contract's size, whichever way it closes.
package model

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How a test contract closes. What is still open after its reports goes through
// the regular pass, and what that leaves open closes at the deadline.
const (
	chargeTestByReports  = "both final reports"
	chargeTestByPass     = "the regular pass"
	chargeTestByDeadline = "the deadline"
)

// What a closed test contract moved.
type contractChargeTestResult struct {
	outcome  ContractOutcome
	charged  ByteCount
	credited ByteCount
	usage    ByteCount
}

// A payer whose balance funds every contract of a test.
func newContractChargeTestFixture(t testing.TB, ctx context.Context) netEscrowOrderingTestFixture {
	t.Helper()
	f := newNetEscrowOrderingTestFixture(t, ctx)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE transfer_balance SET start_balance_byte_count = $2, balance_byte_count = $2 WHERE balance_id = $1`,
			f.balanceId, 1024*1024*Mib,
		))
	}, server.TxReadCommitted)
	return f
}

func readContractChargeTestResult(ctx context.Context, f netEscrowOrderingTestFixture, contractId server.Id) (result contractChargeTestResult) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT
				COALESCE(outcome, ''),
				(SELECT COALESCE(SUM(debit_byte_count), 0)::bigint FROM transfer_debit_journal WHERE contract_id = $1),
				(SELECT COALESCE(SUM(payout_byte_count), 0)::bigint FROM transfer_escrow_sweep WHERE contract_id = $1 AND network_id = $2),
				COALESCE((provider_usage->>'byte_count')::bigint, 0)
			FROM transfer_contract
			WHERE contract_id = $1
			`,
			contractId, f.destinationNetworkId,
		).Scan(&result.outcome, &result.charged, &result.credited, &result.usage))
	})
	return
}

// Reports both counts on a new contract of the size and closes it.
func closeContractChargeTest(t testing.TB, ctx context.Context, f netEscrowOrderingTestFixture, size ByteCount, source ByteCount, destination ByteCount, way string) contractChargeTestResult {
	t.Helper()
	contractId := createRedisAdmissionTest(ctx, f, size).ContractId
	checkpoint := way != chargeTestByReports
	for _, report := range []struct {
		clientId  server.Id
		byteCount ByteCount
	}{{f.destinationId, destination}, {f.sourceId, source}} {
		if err := CloseContract(ctx, contractId, report.clientId, report.byteCount, checkpoint); err != nil && !errors.Is(err, errContractInsufficientEscrow) {
			t.Fatal(err)
		}
	}
	if way == chargeTestByReports && max(source, destination)-min(source, destination) <= AcceptableTransfersByteDifference {
		if result := readContractChargeTestResult(ctx, f, contractId); result.outcome != ContractOutcomeSettled {
			t.Errorf("two agreeing final reports %d and %d did not close a contract of %d bytes", source, destination, size)
		}
	}
	if way != chargeTestByDeadline && readContractChargeTestResult(ctx, f, contractId).outcome == "" {
		createTime := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time = $2 WHERE contract_id = $1`, contractId, createTime))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET close_time = $2 WHERE contract_id = $1`, contractId, createTime))
		}, server.TxReadCommitted)
		if selected, err := ForceCloseOpenContractIds(ctx, createTime.Add(time.Hour), 10, 1, 1, 0); selected != 1 {
			t.Fatalf("the regular pass selected %d contracts (%v), want 1", selected, err)
		}
	}
	if readContractChargeTestResult(ctx, f, contractId).outcome == "" {
		if _, err := ReconcileContractAtDeadline(ctx, contractId, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
	}
	return readContractChargeTestResult(ctx, f, contractId)
}

func TestContractChargesTheMeanAtMostItsSize(t *testing.T) {
	const largest = ByteCount(math.MaxInt64)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newContractChargeTestFixture(t, ctx)
		for _, test := range []struct {
			name        string
			source      ByteCount
			destination ByteCount
			charge      ByteCount
			usage       ByteCount
		}{
			{name: "both below the size", source: 600_000, destination: 500_000, charge: 550_000, usage: 500_000},
			{name: "the receiver above, the mean below", source: 500_000, destination: 1_200_000, charge: 850_000, usage: 500_000},
			{name: "the receiver above, the mean too", source: 900_000, destination: 1_300_000, charge: Mib, usage: 900_000},
			{name: "the payer above by the tolerance", source: Mib - 100 + AcceptableTransfersByteDifference, destination: Mib - 100, charge: Mib, usage: Mib - 100},
			{name: "both a byte above", source: Mib + 1, destination: Mib + 1, charge: Mib, usage: Mib},
			{name: "both far above", source: largest, destination: largest, charge: Mib, usage: Mib},
			{name: "one above, in dispute", source: 0, destination: 40 * Mib, charge: Mib, usage: 0},
			{name: "both above, in dispute", source: 40 * Mib, destination: 2 * Mib, charge: Mib, usage: Mib},
		} {
			for _, way := range []string{chargeTestByReports, chargeTestByPass, chargeTestByDeadline} {
				result := closeContractChargeTest(t, ctx, f, Mib, test.source, test.destination, way)
				if result != (contractChargeTestResult{ContractOutcomeSettled, test.charge, test.charge, test.usage}) {
					t.Errorf("%s, closed by %s: %+v, want %d charged and credited and %d kept as usage", test.name, way, result, test.charge, test.usage)
				}
			}
		}
	})
}

// The payer pays at least the usage the contract keeps, and at most its size.
func TestContractNeverKeepsMoreUsageThanItCharges(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newContractChargeTestFixture(t, ctx)
		rng := rand.New(rand.NewPCG(1, 2))
		ways := []string{chargeTestByReports, chargeTestByPass, chargeTestByDeadline}
		for index := range 150 {
			size := []ByteCount{1, 1000, Mib, 32 * Mib}[rng.IntN(4)]
			// a contract without any reported byte goes with its rows
			report := func() ByteCount {
				switch rng.IntN(5) {
				case 0:
					return 1 + ByteCount(rng.Int64N(int64(size)))
				case 1:
					return size + ByteCount(rng.Int64N(int64(size)+1))
				case 2:
					return size + ByteCount(rng.Int64N(2*AcceptableTransfersByteDifference))
				case 3:
					return max(1, ByteCount(rng.Int64()))
				default:
					return size
				}
			}
			source := report()
			destination := report()
			if rng.IntN(3) == 0 {
				// as far apart as two agreeing reports can be
				destination = max(1, min(source, math.MaxInt64-AcceptableTransfersByteDifference)+ByteCount(rng.Int64N(2*AcceptableTransfersByteDifference+1))-AcceptableTransfersByteDifference)
			}
			way := ways[index%len(ways)]
			result := closeContractChargeTest(t, ctx, f, size, source, destination, way)
			if result.outcome != ContractOutcomeSettled || result.charged < result.usage || size < result.charged || result.credited != result.charged {
				t.Errorf("a contract of %d bytes with reports %d and %d, closed by %s: %+v", size, source, destination, way, result)
			}
		}
	})
}
