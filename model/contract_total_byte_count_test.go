// Every total of transferred bytes counts a closed contract at most its size.
package model

import (
	"context"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// One closed contract of a totals fixture and what it counts.
type contractTotalTestRow struct {
	outcome any
	size    ByteCount
	// nil without a close
	source      any
	destination any
	want        ByteCount
}

// Contracts with an outcome, canceled and with none yet: closes below, at and
// above the contract's size, up to the bound of the column, and one its receiver
// never closed.
func contractTotalTestRows() []contractTotalTestRow {
	const largest = ByteCount(math.MaxInt64)
	return []contractTotalTestRow{
		{outcome: ContractOutcomeSettled, size: 1000, source: 700, destination: 600, want: 600},
		{outcome: ContractOutcomeSettled, size: 1000, source: largest, destination: largest, want: 1000},
		{outcome: ContractOutcomeSettled, size: 2000, source: 1500, destination: largest - 1, want: 2000},
		{outcome: ContractOutcomeSettled, size: 5000, source: 300, destination: 900, want: 900},
		{outcome: "canceled", size: 3000, source: largest, destination: largest, want: 3000},
		{outcome: "canceled", size: 100, source: 50, want: 0},
		{outcome: nil, size: 4000, source: largest, destination: 5000, want: 4000},
	}
}

// Inserts the rows closed from closeTime on, a second apart, and returns the
// sums of what the rows count and of those with an outcome. A settled row
// carries an empty synthetic usage snapshot, which the settlement guard requires.
func insertContractTotalTestRows(ctx context.Context, rows []contractTotalTestRow, networkId server.Id, destinationId server.Id, closeTime time.Time) (contractIds []server.Id, total ByteCount, terminal ByteCount) {
	server.Tx(ctx, func(tx server.PgTx) {
		for index, row := range rows {
			contractId := server.NewId()
			closed := closeTime.Add(time.Duration(index) * time.Second)
			var usage any
			if row.outcome == ContractOutcomeSettled {
				usage = map[string]any{"version": 1, "byte_count": 0, "providers": []any{}}
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id, destination_network_id, destination_id,
					transfer_byte_count, create_time, close_time, outcome, provider_usage
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				`,
				contractId, server.NewId(), server.NewId(), networkId, destinationId,
				row.size, closed.Add(-time.Minute), closed, row.outcome, usage,
			))
			for party, byteCount := range map[ContractParty]any{ContractPartySource: row.source, ContractPartyDestination: row.destination} {
				if byteCount == nil {
					continue
				}
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count) VALUES ($1, $2, $3, $4)`,
					contractId, closed, party, byteCount,
				))
			}
			contractIds = append(contractIds, contractId)
			total += row.want
			if row.outcome != nil {
				terminal += row.want
			}
		}
	})
	return
}

// The day's rollup and the clock's backfill count each contract at most its size,
// so both complete within the range of their sums.
func TestDayAndClockTotalsCountAContractAtMostItsSize(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		dayStart := startOfUtcDay(now).Add(-24 * time.Hour)
		rows := contractTotalTestRows()
		contractIds, total, terminal := insertContractTotalTestRows(ctx, rows, server.NewId(), server.NewId(), dayStart.Add(time.Hour))

		// the clock while no day is rolled reads every contract itself
		server.Redis(ctx, func(r server.RedisClient) { server.Raise(r.Del(ctx, clockTransferByteCountRedisKey).Err()) })
		if got := BackfillClock(ctx); got != terminal {
			t.Fatalf("the clock counts %d bytes, want %d", got, terminal)
		}
		for index, row := range rows {
			want := row.want
			if row.outcome == nil {
				want = 0
			}
			if got := clockContractTransferByteCount(ctx, contractIds[index]); got != want {
				t.Fatalf("the clock counts %d bytes for contract %d, want %d", got, index, want)
			}
		}

		if days := RollupTransferAuditEvents(ctx, dayStart, startOfUtcDay(now)); days != 1 {
			t.Fatalf("rolled %d days, want 1", days)
		}
		var day ByteCount
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT transfer_byte_count FROM audit_contract_event WHERE event_details = $1`,
				AuditEventDetailsTransferRollup,
			).Scan(&day))
		})
		if day != total {
			t.Fatalf("the day counts %d bytes, want %d", day, total)
		}
	})
}

// The provider statistics count a contract as the day does, read from the
// contracts and from their hourly rollup.
func TestProviderTotalsCountAContractAtMostItsSize(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId, providerId := server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "provider-totals", userId)
		statsInsertNetworkClient(ctx, networkId, providerId)
		statsInsertProvideKey(ctx, providerId, ProvideModePublic)
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "provider-totals", false, false))

		hourStart := server.NowUtc().Truncate(time.Hour).Add(-3 * time.Hour)
		_, total, _ := insertContractTotalTestRows(ctx, contractTotalTestRows(), networkId, providerId, hourStart.Add(time.Minute))

		windowStart := hourStart.Add(-20 * time.Hour)
		result, err := statsProviders(clientSession, windowStart, windowStart.Add(24*time.Hour), DefaultProviderTransferRollupSettings())
		if err != nil || len(result.Providers) != 1 || result.Providers[0].TransferDataLast24h != bytesToGib(total) {
			t.Fatalf("the provider list shows %+v (%v), want %d bytes", result, err, total)
		}

		if got := walkProviderTransferHour(ctx, hourStart).clientIdByteCounts[providerId]; got != total {
			t.Fatalf("the provider's hour counts %d bytes, want %d", got, total)
		}

		bandwidth, err := ComputePassiveProviderBandwidth(ctx, providerId, 24*time.Hour)
		if err != nil || bandwidth == nil || bandwidth.SampleByteCount != total {
			t.Fatalf("the provider's sampled traffic is %+v (%v), want %d bytes", bandwidth, err, total)
		}
	})
}

// Each settlement path adds to the clock what its backfill counts: a free close,
// a close with escrow, and a final pair that only the expiry settles.
func TestLiveClockCountsAContractAtMostItsSize(t *testing.T) {
	const largest = ByteCount(math.MaxInt64)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		resetClock := func() {
			server.Redis(ctx, func(r server.RedisClient) { server.Raise(r.Del(ctx, clockTransferByteCountRedisKey).Err()) })
		}
		requireClock := func(path string, contractId server.Id, want ByteCount) {
			t.Helper()
			clock, ok := GetClock(ctx)
			if !ok || clock.TotalTransferByteCount != strconv.FormatInt(want, 10) {
				t.Fatalf("%s: the clock reads %+v, want %d", path, clock, want)
			}
			if got := clockContractTransferByteCount(ctx, contractId); got != want {
				t.Fatalf("%s: the backfill counts %d, want %d", path, got, want)
			}
		}

		resetClock()
		free := newCloseReportFixture(t)
		server.Raise(CloseContract(ctx, free.contractId, free.sourceId, largest, false))
		server.Raise(CloseContract(ctx, free.contractId, free.destinationId, largest, false))
		requireClock("a free close", free.contractId, 1000)

		resetClock()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		escrowed := createRedisAdmissionTest(ctx, f, 100)
		// the parties' mean is within the escrow, the receiver's close is not
		server.Raise(CloseContract(ctx, escrowed.ContractId, f.sourceId, 60, false))
		server.Raise(CloseContract(ctx, escrowed.ContractId, f.destinationId, 130, false))
		requireClock("a close with escrow", escrowed.ContractId, 100)

		resetClock()
		expired := newRedisExpiryRepairTestContract(t, ctx, f, "reportless")
		server.Tx(ctx, func(tx server.PgTx) {
			due := server.NowUtc().Add(-time.Hour)
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO contract_close (contract_id, party, used_transfer_byte_count, close_time, checkpoint)
				VALUES ($1, 'source', $3, $2, false), ($1, 'destination', $3, $2, false)
				`, expired, due, largest))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET expiration_time = $2 WHERE contract_id = $1`, expired, due))
		})
		if _, _, err := ForceCloseOpenContractIdsPage(ctx, server.NowUtc().Add(-5*time.Minute), 32, 1, 0, 0, nil); err != nil {
			t.Fatal(err)
		}
		requireClock("an expired final pair", expired, 100)
	})
}

// A contract that only its sender closed is billed by the sender's report at its
// deadline and counts nothing in the clock, as in its backfill and the day.
func TestDeadlineCloseWithoutAReceiversCloseCountsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		contractId := createRedisAdmissionTest(ctx, f, 100).ContractId
		server.Raise(CloseContract(ctx, contractId, f.sourceId, 60, false))
		// any clock before the deadline's close
		live := func() (byteCount ByteCount) {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.IncrBy(ctx, clockTransferByteCountRedisKey, 0).Err())
				value, err := r.Get(ctx, clockTransferByteCountRedisKey).Int64()
				server.Raise(err)
				byteCount = value
			})
			return
		}
		before := live()

		result, err := ReconcileContractAtDeadline(ctx, contractId, server.NowUtc())
		if err != nil || result.Outcome != ContractOutcomeSettled || result.Requested != 60 || result.Charged != 60 {
			t.Fatalf("the deadline's close is %+v (%v), want 60 bytes billed", result, err)
		}
		if after := live(); after != before {
			t.Fatalf("the clock counts %d bytes of a contract its receiver never closed", after-before)
		}
		if got := clockContractTransferByteCount(ctx, contractId); got != 0 {
			t.Fatalf("the backfill counts %d bytes of a contract its receiver never closed", got)
		}
	})
}

// The transfer metric adds a report's committed increment only as far as it
// lies within the contract's size, while the close keeps its own count.
func TestContractCloseReportAddsAtMostItsContractsSize(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		type delivery struct {
			identified bool
			byteCount  ByteCount
			final      bool
			added      ByteCount
			retained   ByteCount
		}
		// the fixture's contracts have a size of 1000
		for _, deliveries := range [][]delivery{
			{{byteCount: 600, added: 600, retained: 600}, {byteCount: 1500, added: 400, retained: 1500}, {byteCount: 2000, retained: 2000}, {byteCount: 7, final: true, retained: 2007}},
			{{identified: true, byteCount: 900, added: 900, retained: 900}, {identified: true, byteCount: 900, added: 100, retained: 1800}, {identified: true, byteCount: 5, final: true, retained: 1805}},
			{{identified: true, byteCount: math.MaxInt64, final: true, added: 1000, retained: math.MaxInt64}},
			{{byteCount: math.MaxInt64, final: true, added: 1000, retained: math.MaxInt64}},
		} {
			f := newCloseReportFixture(t)
			for index, delivery := range deliveries {
				var added ByteCount
				var err error
				if delivery.identified {
					added, err = CloseContractWithReportUsage(f.ctx, ContractCloseReport{
						ReportId: server.NewId(), ContractId: f.contractId, ClientId: f.sourceId,
						AckedByteCount: delivery.byteCount, Checkpoint: !delivery.final,
					})
				} else {
					added, err = CloseClientContractUsage(f.ctx, f.contractId, f.sourceId, delivery.byteCount, !delivery.final)
				}
				if err != nil || added != delivery.added {
					t.Fatalf("delivery %d %+v added %d (%v)", index, delivery, added, err)
				}
				var retained ByteCount
				server.Db(f.ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(f.ctx, `SELECT used_transfer_byte_count FROM contract_close WHERE contract_id = $1 AND party = 'source'`, f.contractId).Scan(&retained))
				})
				if retained != delivery.retained {
					t.Fatalf("delivery %d %+v left the close at %d", index, delivery, retained)
				}
			}
		}
	})
}
