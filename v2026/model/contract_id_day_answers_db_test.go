package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The rows a statement returned, how many it returned or changed, and the rows
// of the contract tables it left, read in its own transaction, which is rolled
// back.
func contractIdDayStatementAnswer(t testing.TB, ctx context.Context, conn server.PgConn, sql string, args []any) (answer []string, count int64, state []string) {
	t.Helper()
	tx, err := conn.Begin(ctx)
	server.Raise(err)
	defer tx.Rollback(context.WithoutCancel(ctx))
	rows, err := tx.Query(ctx, sql, args...)
	server.Raise(err)
	for rows.Next() {
		values, err := rows.Values()
		server.Raise(err)
		answer = append(answer, fmt.Sprintf("%v", values))
	}
	server.Raise(rows.Err())
	count = rows.CommandTag().RowsAffected()
	if !strings.Contains(sql, "ORDER BY") {
		// no order is specified, so the rows compare as a set
		slices.Sort(answer)
	}
	// each settle time is the clock's, so only whether there is one compares
	result, err := tx.Query(ctx, `
		SELECT concat_ws(' ', 'escrow', contract_id, balance_id, settled, settle_time IS NOT NULL, coalesce(payout_byte_count::text, 'none')) AS line
		FROM transfer_escrow
		UNION ALL
		SELECT concat_ws(' ', 'contract', contract_id, coalesce(outcome, 'open'), usage_unverified, coalesce(provider_usage::text, 'none'))
		FROM transfer_contract
		ORDER BY line
	`)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var line string
			server.Raise(result.Scan(&line))
			state = append(state, line)
		}
	})
	return
}

// The contracts of the comparison: one of each shape at each time, with ids at
// the first and last millisecond of a day, on a day before the partitions
// (the legacy partition), and on the next day, as a host with a clock ahead
// mints them; and an id no contract has.
type contractIdDayAnswerFixture struct {
	contractIds []server.Id
	// the grant every contract reserved with the debit journal's mark
	balanceId server.Id
	// the contracts whose escrow on that grant is not settled yet
	unsettledCount int
}

func insertContractIdDayAnswerFixture(t testing.TB, ctx context.Context, today time.Time) contractIdDayAnswerFixture {
	t.Helper()
	fixture := contractIdDayAnswerFixture{balanceId: server.NewId()}
	otherBalanceId, missingBalanceId := server.NewId(), server.NewId()
	noon := 12 * time.Hour
	lastMillisecond := 24*time.Hour - time.Millisecond
	server.Tx(ctx, func(tx server.PgTx) {
		exec := func(sql string, args ...any) {
			server.RaisePgResult(tx.Exec(ctx, sql, args...))
		}
		for index, balanceId := range []server.Id{fixture.balanceId, otherBalanceId} {
			exec(`
				INSERT INTO transfer_balance (balance_id, network_id, start_time, end_time, start_balance_byte_count, balance_byte_count,
					net_revenue_nano_cents, subsidy_net_revenue_nano_cents, pro)
				VALUES ($1, $2, $3, $4, $5, $5, $6, 0, false)
			`, balanceId, server.NewId(), today, today.AddDate(0, 0, 40-index), 1000+index, 7+index)
		}
		for _, mint := range []func(shape int) server.Id{
			func(int) server.Id { return contractIdMintedAt(today.AddDate(0, 0, -10).Add(noon)) },
			func(int) server.Id { return contractIdMintedAt(today.AddDate(0, 0, -6)) },
			func(int) server.Id { return contractIdMintedAt(today.AddDate(0, 0, -6).Add(lastMillisecond)) },
			func(int) server.Id { return contractIdMintedAt(today.AddDate(0, 0, -3).Add(noon)) },
			func(shape int) server.Id {
				// the largest ids of yesterday
				id := contractIdMintedAtWithLowBitsSet(today.Add(-time.Millisecond))
				id[len(id)-1] -= byte(shape)
				return id
			},
			func(shape int) server.Id {
				// the smallest ids of today
				id := server.ContractIdFloor(today)
				id[len(id)-1] += byte(shape)
				return id
			},
			func(int) server.Id { return contractIdMintedAt(today.AddDate(0, 0, 1).Add(noon)) },
		} {
			// open with both reports, a stream and an extender; open with
			// neither; settled
			for shape := range 3 {
				contractId := mint(shape)
				fixture.contractIds = append(fixture.contractIds, contractId)
				var streamId *server.Id
				if shape == 0 {
					id := server.NewId()
					streamId = &id
					for range 2 {
						exec(`INSERT INTO contract_participant (stream_id, client_id, network_id) VALUES ($1, $2, $3)`, id, server.NewId(), server.NewId())
					}
				}
				exec(`
					INSERT INTO transfer_contract (
						contract_id, source_network_id, source_id, destination_network_id, destination_id,
						transfer_byte_count, payer_network_id, usage_origin_is_source, create_time, expiration_time, stream_id
					)
					VALUES ($1, $2, $3, $4, $5, 4096, $2, true, $6, $7, $8)
				`, contractId, server.NewId(), server.NewId(), server.NewId(), server.NewId(), today, today.Add(time.Hour), streamId)
				if shape == 0 {
					for _, party := range []ContractParty{ContractPartySource, ContractPartyDestination} {
						exec(`INSERT INTO contract_close (contract_id, party, used_transfer_byte_count, close_time, checkpoint) VALUES ($1, $2, 512, $3, true)`,
							contractId, party, today.Add(time.Minute))
					}
					exec(`INSERT INTO contract_extender (contract_id, extender_id, party, client_id, network_id) VALUES ($1, $2, $3, $4, $5)`,
						contractId, server.NewId(), ContractPartySource, server.NewId(), server.NewId())
				}
				for _, escrow := range []struct {
					balanceId     server.Id
					redisReserved bool
					settled       bool
				}{
					{fixture.balanceId, true, shape == 2},
					{otherBalanceId, false, false},
					{missingBalanceId, true, false},
				} {
					exec(`INSERT INTO transfer_escrow (contract_id, balance_id, balance_byte_count, redis_reserved, settled) VALUES ($1, $2, $3, $4, $5)`,
						contractId, escrow.balanceId, 100+shape, escrow.redisReserved, escrow.settled)
				}
				if shape == 2 {
					exec(`UPDATE transfer_contract SET outcome = $2, close_time = $3, provider_usage = $4 WHERE contract_id = $1`,
						contractId, ContractOutcomeSettled, today.Add(time.Minute), contractIdDayFixtureUsage)
				} else {
					fixture.unsettledCount += 1
				}
			}
		}
	})
	fixture.contractIds = append(fixture.contractIds, contractIdMintedAt(today.Add(noon)))
	return fixture
}

// Each statement answers as it did without its day: the same rows, in the same
// order where it asks for one, the same count of changed rows and the same rows
// left, for every contract of the fixture, in a generic plan as in a custom one.
// A debit batch over contracts of many days settles every reserved escrow of its
// grant, and an owner batch reads every open contract of them.
func TestContractIdDayLastStatementsAnswerAsWithoutTheirDay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		today := server.ContractPartitionDayStart(server.NowUtc())
		server.Testing_PartitionContractsFrom(ctx, today.AddDate(0, 0, -6))
		fixture := insertContractIdDayAnswerFixture(t, ctx, today)
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()

		compare := func(name string, template string, args []any, contractIds ...server.Id) (count int64) {
			for _, mode := range []string{"force_generic_plan", "force_custom_plan"} {
				server.RaisePgResult(conn.Exec(ctx, `SELECT set_config('plan_cache_mode', $1, false)`, mode))
				wantAnswer, wantCount, wantState := contractIdDayStatementAnswer(t, ctx, conn, unboundedContractIdDayStatement(t, template), args)
				answer, gotCount, state := contractIdDayStatementAnswer(t, ctx, conn, renderContractIdDays(template, contractIds...), args)
				if !slices.Equal(answer, wantAnswer) || gotCount != wantCount {
					t.Fatalf("%s (%s) for %v answered\n%v\nwithout its day\n%v", name, mode, contractIds, answer, wantAnswer)
				}
				if !slices.Equal(state, wantState) {
					t.Fatalf("%s (%s) for %v left other rows than without its day", name, mode, contractIds)
				}
				count = wantCount
			}
			return
		}

		for _, statement := range contractIdDayLastStatements() {
			answered := 0
			for _, contractId := range fixture.contractIds {
				args := statement.args(contractIdDayFixture{contractId: contractId, balanceId: fixture.balanceId})
				if 0 < compare(statement.name, statement.template, args, contractId) {
					answered += 1
				}
			}
			if answered == 0 {
				t.Fatalf("%s answered for no contract, so it compared nothing", statement.name)
			}
			t.Logf("%s answered for %d of %d ids", statement.name, answered, len(fixture.contractIds))
		}

		// a page's owner batch reads up to two grants of each open contract
		batchRead := compare("force close owner batch of many days", forceCloseDeadlineOwnerSql, []any{fixture.contractIds}, fixture.contractIds...)
		if batchRead != int64(2*fixture.unsettledCount) {
			t.Fatalf("the owner batch read %d rows, want %d", batchRead, 2*fixture.unsettledCount)
		}

		amounts := make([]ByteCount, len(fixture.contractIds))
		for index := range amounts {
			amounts[index] = ByteCount(index + 1)
		}
		settled := compare("debit batch", transferDebitSettleEscrowsSql, []any{fixture.balanceId, fixture.contractIds, amounts}, fixture.contractIds...)
		if settled != int64(fixture.unsettledCount) || settled != 14 {
			t.Fatalf("the debit batch settled %d escrows, want %d", settled, fixture.unsettledCount)
		}
	})
}
