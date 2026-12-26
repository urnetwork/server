package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A network's providers and their contracts over one fixed UTC day, for the
// rollup's tests. Every contract closes before the day ends.
type providerTransferRollupFixture struct {
	networkId     server.Id
	clientSession *session.ClientSession
	// every provider of the network, then a provider of another network
	providerIds []server.Id
	foreignId   server.Id
	// a UTC midnight
	base time.Time
}

// Contracts of every kind the raw read meets, over the day from base: closed
// with an outcome, closed without one (a dispute), still open, canceled; with
// a destination close, a zero one, a checkpoint, none; closed exactly at an
// hour's start and a microsecond before it, and a microsecond before the
// day; a foreign provider's. One hour holds 2,500 contracts closed at the same
// instant, so its walk crosses chunk boundaries inside one close time.
func seedProviderTransferRollupFixture(t testing.TB, ctx context.Context, contractCount int) *providerTransferRollupFixture {
	t.Helper()
	fixture := &providerTransferRollupFixture{
		networkId: server.NewId(),
		foreignId: server.NewId(),
		base:      time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}
	userId := server.NewId()
	Testing_CreateNetwork(ctx, fixture.networkId, "provider-transfer-rollup", userId)
	fixture.clientSession = session.Testing_CreateClientSession(
		ctx,
		session.NewByJwt(fixture.networkId, userId, "provider-transfer-rollup", false, false),
	)
	for range 5 {
		providerId := server.NewId()
		statsInsertNetworkClient(ctx, fixture.networkId, providerId)
		statsInsertProvideKey(ctx, providerId, ProvideModePublic)
		fixture.providerIds = append(fixture.providerIds, providerId)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		exec := func(sql string, args ...any) {
			server.RaisePgResult(tx.Exec(ctx, sql, args...))
		}
		exec(`
			INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id,
				transfer_byte_count, create_time, close_time, outcome, dispute)
			SELECT
				md5('provider-transfer-rollup-' || $6 || '-' || g)::uuid,
				md5('source-network-' || g % 3)::uuid,
				md5('source-' || (g * 7) % 41)::uuid,
				$2::uuid,
				CASE WHEN g % 23 = 0 THEN $3::uuid ELSE ($1::uuid[])[1 + g % array_length($1::uuid[], 1)] END,
				1000000,
				closed - interval '10 minutes',
				CASE WHEN g % 11 = 0 THEN NULL ELSE closed END,
				CASE WHEN g % 11 = 0 OR g % 19 = 0 THEN NULL WHEN g % 17 = 0 THEN 'canceled' ELSE 'success' END,
				g % 19 = 0 AND g % 11 <> 0
			FROM (
				SELECT g,
					CASE
						WHEN g % 29 = 0 THEN $4::timestamp + (g % 24) * interval '1 hour'
						WHEN g % 31 = 0 THEN $4::timestamp + (g % 24) * interval '1 hour' - interval '1 microsecond'
						WHEN g % 37 = 0 THEN $4::timestamp + interval '3 hours 30 minutes'
						ELSE $4::timestamp + ((g * 7919) % 86400) * interval '1 second'
					END AS closed
				FROM generate_series(1, $5::integer) g
			) contract
			`,
			idStrings(fixture.providerIds), fixture.networkId, fixture.foreignId, fixture.base, contractCount, fixture.networkId.String(),
		)
		// one hour's walk crosses chunk boundaries at one close time
		exec(`
			INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id,
				transfer_byte_count, create_time, close_time, outcome)
			SELECT
				md5('provider-transfer-rollup-burst-' || $4 || '-' || g)::uuid,
				md5('source-network-' || g % 3)::uuid,
				md5('source-' || g % 41)::uuid,
				$2::uuid,
				($1::uuid[])[1 + g % array_length($1::uuid[], 1)],
				1000000,
				$3::timestamp - interval '10 minutes',
				$3::timestamp,
				'success'
			FROM generate_series(1, 2500) g
			`,
			idStrings(fixture.providerIds), fixture.networkId, fixture.base.Add(7*time.Hour+15*time.Minute), fixture.networkId.String(),
		)
		exec(`
			INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count, checkpoint)
			SELECT contract_id, COALESCE(close_time, create_time), party,
				CASE WHEN party = 'source' THEN 1000003 ELSE (hashint8(n)::bigint & 2147483647) % 5 * 1009 END,
				n % 13 = 0
			FROM (
				SELECT contract_id, close_time, create_time, p.party, row_number() OVER (ORDER BY contract_id, p.party) AS n
				FROM transfer_contract CROSS JOIN (VALUES ('source'), ('destination')) p(party)
				WHERE destination_network_id = $1
			) report
			WHERE (party = 'destination' AND n % 7 <> 0) OR (party = 'source' AND n % 5 <> 0)
			`,
			fixture.networkId,
		)
	})
	return fixture
}

// Every provider of the fixture, the foreign one included, in uuid order.
func (self *providerTransferRollupFixture) allProviderIdStrs() []string {
	return providerStatsIdStrings(append(append([]server.Id{}, self.providerIds...), self.foreignId))
}

// The settled transfer bytes per destination of the contracts closed in [start,
// end), each at most its contract's size, read straight from the contracts: the
// oracle of an hour.
func providerTransferRollupContractBytes(t testing.TB, ctx context.Context, start time.Time, end time.Time) map[server.Id]int64 {
	t.Helper()
	byteCounts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT transfer_contract.destination_id, SUM(LEAST(contract_close.used_transfer_byte_count, transfer_contract.transfer_byte_count))::bigint
				FROM transfer_contract
				JOIN contract_close ON
					contract_close.contract_id = transfer_contract.contract_id AND
					contract_close.party = 'destination'
				WHERE $1 <= transfer_contract.close_time AND transfer_contract.close_time < $2
				GROUP BY transfer_contract.destination_id
			`,
			start,
			end,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var byteCount int64
				server.Raise(result.Scan(&clientId, &byteCount))
				if byteCount != 0 {
					byteCounts[clientId] = byteCount
				}
			}
		})
	})
	return byteCounts
}

// The provider list's raw read (providerStatsTransferBytesSQL) from windowStart.
func providerTransferRollupRawListBytes(t testing.TB, ctx context.Context, idStrs []string, windowStart time.Time) map[server.Id]int64 {
	t.Helper()
	byteCounts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, providerStatsTransferBytesSQL, idStrs, windowStart)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var byteCount int64
				server.Raise(result.Scan(&clientId, &byteCount))
				if byteCount != 0 {
					byteCounts[clientId] = byteCount
				}
			}
		})
	})
	return byteCounts
}

// The hour's slot of every day row, the clients with bytes in it.
func providerTransferRollupHourBytes(t testing.TB, ctx context.Context, hourStart time.Time) map[server.Id]int64 {
	t.Helper()
	byteCounts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT client_id, hour_byte_counts[$2::integer]
				FROM provider_transfer_day
				WHERE day = $1 AND hour_byte_counts[$2::integer] <> 0
			`,
			startOfUtcDay(hourStart),
			providerTransferHourSlot(hourStart),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var byteCount int64
				server.Raise(result.Scan(&clientId, &byteCount))
				byteCounts[clientId] = byteCount
			}
		})
	})
	return byteCounts
}

// The rollup's read for the providers, or nil when it declines the window.
func providerTransferRollupRead(t testing.TB, ctx context.Context, idStrs []string, window time.Duration, now time.Time, settings *ProviderTransferRollupSettings) map[server.Id]int64 {
	t.Helper()
	var byteCounts map[server.Id]int64
	server.Db(ctx, func(conn server.PgConn) {
		if rolled, ok := readProviderTransferRollup(ctx, conn, idStrs, window, now, settings); ok {
			byteCounts = map[server.Id]int64{}
			for clientId, byteCount := range rolled {
				if byteCount != 0 {
					byteCounts[clientId] = byteCount
				}
			}
		}
	})
	return byteCounts
}

func providerTransferRollupSameBytes(a map[server.Id]int64, b map[server.Id]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for clientId, byteCount := range a {
		if other, ok := b[clientId]; !ok || other != byteCount {
			return false
		}
	}
	return true
}

func providerTransferRollupCount(t testing.TB, ctx context.Context, sql string, args ...any) (count int64) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// Every rolled hour holds what the raw read sums for it, per provider: closed
// contracts with and without an outcome, zero, checkpoint and missing closes,
// closes exactly at an hour's start and a microsecond before it, and an hour
// whose 2,500 contracts at one instant span chunks. Over a day's window the
// rollup's read equals the provider list's raw read for the same window.
func TestProviderTransferRollupEqualsTheContractsItSums(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 4000)
		settings := DefaultProviderTransferRollupSettings()
		now := fixture.base.Add(24*time.Hour + 30*time.Minute)

		run := RollupProviderTransfer(ctx, now, true, settings)
		// the due hours in the last BackfillDepth: the day and the two before it
		if run.RolledHours != 26 || run.RemainingHours != 0 {
			t.Fatalf("run = %+v, want 26 hours rolled", run)
		}
		for hourStart := fixture.base.Add(-2 * time.Hour); hourStart.Before(fixture.base.Add(24 * time.Hour)); hourStart = hourStart.Add(time.Hour) {
			rolled := providerTransferRollupHourBytes(t, ctx, hourStart)
			contracts := providerTransferRollupContractBytes(t, ctx, hourStart, hourStart.Add(time.Hour))
			if !providerTransferRollupSameBytes(rolled, contracts) {
				t.Fatalf("hour %s rolled %v, its contracts sum %v", hourStart.Format(time.RFC3339), rolled, contracts)
			}
		}
		if burst := providerTransferRollupCount(t, ctx, `SELECT contract_count FROM provider_transfer_hour WHERE hour_start = $1`, fixture.base.Add(7*time.Hour)); burst < 2500 {
			t.Fatalf("the burst hour counted %d contracts, want its 2,500 at one instant and more", burst)
		}
		if unresolved := providerTransferRollupCount(t, ctx, `SELECT count(*) FROM provider_transfer_unresolved`); unresolved == 0 {
			t.Fatal("no contract closed without an outcome was kept for its repair")
		}

		idStrs := fixture.allProviderIdStrs()
		rolled := providerTransferRollupRead(t, ctx, idStrs, 24*time.Hour, now, settings)
		raw := providerTransferRollupRawListBytes(t, ctx, idStrs, fixture.base)
		if rolled == nil || len(raw) < len(fixture.providerIds) || !providerTransferRollupSameBytes(rolled, raw) {
			t.Fatalf("a day's window from the rollup = %v, the raw read of the same window = %v", rolled, raw)
		}
	})
}

// The root cause of the provider lists of the largest networks running past
// their 2-minute fill budget (2026-12-11): every fill read its window's
// contracts, tens of millions of rows for 133,000 to 136,000 providers. Once
// the rollup covers the window, the list reads the rolled hours and no
// contract: every destination close is multiplied a thousandfold under the
// rolled hours, and the list's transfer column does not move. Before the
// change it read the contracts and moved with them. The control: with one hour
// of the window not rolled, the list reads the contracts again, over its own
// window, and shows the change.
func TestProviderListReadsTheRollupInsteadOfTheContracts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 4000)
		settings := DefaultProviderTransferRollupSettings()
		now := fixture.base.Add(24*time.Hour + 30*time.Minute)
		RollupProviderTransfer(ctx, now, true, settings)

		transferBytes := func() map[server.Id]float64 {
			result, err := statsProviders(fixture.clientSession, now.Add(-24*time.Hour), now, settings)
			if err != nil {
				t.Fatal(err)
			}
			byClientId := map[server.Id]float64{}
			for _, provider := range result.Providers {
				byClientId[provider.ClientId] = provider.TransferDataLast24h
			}
			return byClientId
		}
		expect := func(byteCounts map[server.Id]int64) map[server.Id]float64 {
			want := map[server.Id]float64{}
			for _, providerId := range fixture.providerIds {
				want[providerId] = bytesToGib(byteCounts[providerId])
			}
			return want
		}
		same := func(a map[server.Id]float64, b map[server.Id]float64) bool {
			if len(a) != len(b) {
				return false
			}
			for clientId, gib := range a {
				if b[clientId] != gib {
					return false
				}
			}
			return true
		}

		// the rolled hours' window, which ends at the newest rolled hour
		rolledWindow := expect(providerTransferRollupContractBytes(t, ctx, fixture.base, fixture.base.Add(24*time.Hour)))
		before := transferBytes()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET used_transfer_byte_count = used_transfer_byte_count * 1000 WHERE party = 'destination'`))
		})
		after := transferBytes()
		if !same(after, before) {
			t.Fatalf("the list's transfer moved with the contracts under its rolled hours, so it read them: %v, then %v", before, after)
		}
		if !same(before, rolledWindow) {
			t.Fatalf("the list's transfer = %v, want the rolled day %v", before, rolledWindow)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_transfer_hour WHERE hour_start = $1`, fixture.base.Add(5*time.Hour)))
		})
		control := transferBytes()
		rawWindow := expect(providerTransferRollupRawListBytes(t, ctx, providerStatsIdStrings(fixture.providerIds), now.Add(-24*time.Hour)))
		if !same(control, rawWindow) || same(control, before) {
			t.Fatalf("with an hour of the window not rolled the list's transfer = %v, want the contracts' %v", control, rawWindow)
		}
	})
}

// The backfill rolls one hour a run under a zero budget, newest first, and
// picks up where the last run stopped; while a logical backup holds its
// snapshot only the newest due hour is rolled. Until every hour of a day's
// window is rolled the list's read declines the rollup, so a list never
// reports part of its window. An hour walked but never written stays due.
// Once done, further runs roll nothing and change nothing, and an hour's
// write is claimed once.
func TestProviderTransferRollupBackfillResumesAndRollsEachHourOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 1500)
		settings := DefaultProviderTransferRollupSettings()
		settings.RunBudget = 0
		now := fixture.base.Add(24*time.Hour + 30*time.Minute)
		idStrs := fixture.allProviderIdStrs()

		// a walk that never wrote, as a run stopped before its write commits
		walkProviderTransferHour(ctx, fixture.base.Add(23*time.Hour))
		if due := providerTransferUnrolledHours(ctx, now, settings); len(due) != 26 || !due[0].Equal(fixture.base.Add(23*time.Hour)) {
			t.Fatalf("due hours after a walk without its write = %v, want all 26, the newest first", due)
		}

		// while a logical backup holds its snapshot, only the newest due hour
		// is rolled and the backfill waits
		for range 2 {
			if run := RollupProviderTransfer(ctx, now, false, settings); !run.BackfillHeld || run.RemainingHours != 25 ||
				providerTransferRollupCount(t, ctx, `SELECT count(*) FROM provider_transfer_hour`) != 1 {
				t.Fatalf("run with the backfill held = %+v, want only the newest hour rolled and 25 waiting", run)
			}
		}

		for runCount := 2; ; runCount += 1 {
			run := RollupProviderTransfer(ctx, now, true, settings)
			if run.RolledHours != 1 || run.RemainingHours != 26-runCount {
				t.Fatalf("run %d = %+v, want one hour rolled and %d left", runCount, run, 26-runCount)
			}
			newest := fixture.base.Add(24*time.Hour - time.Duration(runCount)*time.Hour)
			if rolled := providerTransferRollupCount(t, ctx, `SELECT count(*) FROM provider_transfer_hour WHERE hour_start = $1`, newest); rolled != 1 {
				t.Fatalf("run %d did not roll %s, the newest hour left", runCount, newest.Format(time.RFC3339))
			}
			covered := providerTransferRollupRead(t, ctx, idStrs, 24*time.Hour, now, settings) != nil
			if covered != (24 <= runCount) {
				t.Fatalf("after run %d the rollup covers a day's window: %v", runCount, covered)
			}
			if run.RemainingHours == 0 {
				break
			}
		}

		snapshot := func() (rows string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							(SELECT COALESCE(string_agg(client_id::text || day::text || hour_byte_counts::text, ',' ORDER BY client_id, day), '') FROM provider_transfer_day) ||
							(SELECT COALESCE(string_agg(hour_start::text || contract_count::text || byte_count::text, ',' ORDER BY hour_start), '') FROM provider_transfer_hour) ||
							(SELECT COALESCE(string_agg(contract_id::text || hour_start::text || byte_count::text, ',' ORDER BY contract_id), '') FROM provider_transfer_unresolved)
					`,
				).Scan(&rows))
			})
			return
		}
		done := snapshot()
		for hourStart := fixture.base.Add(-2 * time.Hour); hourStart.Before(fixture.base.Add(24 * time.Hour)); hourStart = hourStart.Add(time.Hour) {
			if rolled, contracts := providerTransferRollupHourBytes(t, ctx, hourStart), providerTransferRollupContractBytes(t, ctx, hourStart, hourStart.Add(time.Hour)); !providerTransferRollupSameBytes(rolled, contracts) {
				t.Fatalf("hour %s rolled %v, its contracts sum %v", hourStart.Format(time.RFC3339), rolled, contracts)
			}
		}

		if run := RollupProviderTransfer(ctx, now, true, settings); run.RolledHours != 0 || run.RemainingHours != 0 || snapshot() != done {
			t.Fatalf("a run after the backfill = %+v and changed the rollup", run)
		}
		sum := walkProviderTransferHour(ctx, fixture.base.Add(3*time.Hour))
		if writeProviderTransferHour(ctx, sum, now, settings) || snapshot() != done {
			t.Fatal("a rolled hour's write ran again")
		}
	})
}

// A contract the hour counted before its outcome (a dispute) is given back
// when its outcome is claimed with a fresh close time, which moves it to the
// hour of its resolution, and counted there with its completed bytes when that
// hour is rolled. A dispute still open in its hour whose bytes change is
// followed too. At each step every hour holds what its contracts sum.
func TestProviderTransferRollupTakesBackADisputeItsOutcomeMoves(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 300)
		settings := DefaultProviderTransferRollupSettings()
		providerId := fixture.providerIds[0]
		disputeHour := fixture.base.Add(2 * time.Hour)
		moved := server.NewId()
		changed := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, contract := range []struct {
				contractId server.Id
				closeTime  time.Time
				byteCount  int64
			}{
				{moved, disputeHour.Add(10 * time.Minute), 777},
				{changed, disputeHour.Add(20 * time.Minute), 555},
			} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id,
							transfer_byte_count, create_time, close_time, outcome, dispute)
						VALUES ($1, $2, $3, $4, $5, 1000000, $6, $7, NULL, true)
					`,
					contract.contractId, server.NewId(), server.NewId(), fixture.networkId, providerId,
					contract.closeTime.Add(-10*time.Minute), contract.closeTime,
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count) VALUES ($1, $2, 'destination', $3)`,
					contract.contractId, contract.closeTime, contract.byteCount,
				))
			}
		})
		hoursMatch := func(step string, now time.Time) {
			t.Helper()
			for hourStart := fixture.base.Add(-2 * time.Hour); hourStart.Before(providerTransferDueHourEnd(now, settings)); hourStart = hourStart.Add(time.Hour) {
				if rolled, contracts := providerTransferRollupHourBytes(t, ctx, hourStart), providerTransferRollupContractBytes(t, ctx, hourStart, hourStart.Add(time.Hour)); !providerTransferRollupSameBytes(rolled, contracts) {
					t.Fatalf("%s: hour %s rolled %v, its contracts sum %v", step, hourStart.Format(time.RFC3339), rolled, contracts)
				}
			}
		}

		now := fixture.base.Add(24*time.Hour + 30*time.Minute)
		RollupProviderTransfer(ctx, now, true, settings)
		hoursMatch("rolled", now)
		watched := `SELECT count(*) FROM provider_transfer_unresolved WHERE contract_id = $1`
		if providerTransferRollupCount(t, ctx, watched, moved) != 1 || providerTransferRollupCount(t, ctx, watched, changed) != 1 {
			t.Fatal("the disputes the hour counted are not kept for their repair")
		}

		// the outcome of one is claimed after the day, with its completed bytes;
		// the other's bytes change while it is still open
		resolveTime := fixture.base.Add(24*time.Hour + 40*time.Minute)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'success', dispute = false, close_time = $2 WHERE contract_id = $1`, moved, resolveTime))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET used_transfer_byte_count = 900 WHERE contract_id = $1 AND party = 'destination'`, moved))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET used_transfer_byte_count = 600 WHERE contract_id = $1 AND party = 'destination'`, changed))
		})
		now = fixture.base.Add(24*time.Hour + 45*time.Minute)
		if run := RollupProviderTransfer(ctx, now, true, settings); run.RepairedCount != 2 || run.RolledHours != 0 {
			t.Fatalf("repair run = %+v, want both disputes repaired and no hour due", run)
		}
		hoursMatch("repaired", now)
		if providerTransferRollupCount(t, ctx, watched, moved) != 0 || providerTransferRollupCount(t, ctx, `SELECT byte_count FROM provider_transfer_unresolved WHERE contract_id = $1`, changed) != 600 {
			t.Fatal("the moved dispute is still watched, or the open one is not watched at its bytes")
		}

		// its new hour, once due, counts it with its completed bytes
		now = fixture.base.Add(25*time.Hour + 30*time.Minute)
		if run := RollupProviderTransfer(ctx, now, true, settings); run.RolledHours != 1 {
			t.Fatalf("run = %+v, want the resolution's hour rolled", run)
		}
		hoursMatch("resolution hour rolled", now)
		if got := providerTransferRollupHourBytes(t, ctx, fixture.base.Add(24*time.Hour))[providerId]; got != 900 {
			t.Fatalf("the resolution's hour counts %d bytes for the provider, want the completed 900", got)
		}
	})
}

// The list's read declines what the rollup does not cover, so the list reads
// the contracts instead: a window of part hours, one longer than MaxWindow
// even with every hour of it rolled, one reaching before the rolled hours, a
// newest rolled hour older than MaxFrontierAge, an hour of the window not
// rolled, and no rolled hour.
func TestProviderTransferRollupReadDeclinesWhatItDoesNotCover(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 300)
		settings := DefaultProviderTransferRollupSettings()
		idStrs := fixture.allProviderIdStrs()
		now := fixture.base.Add(24*time.Hour + 30*time.Minute)

		if providerTransferRollupRead(t, ctx, idStrs, 24*time.Hour, now, settings) != nil {
			t.Fatal("the read accepted a rollup with no rolled hour")
		}
		RollupProviderTransfer(ctx, now, true, settings)
		for _, test := range []struct {
			window  time.Duration
			now     time.Time
			covered bool
		}{
			{24 * time.Hour, now, true},
			// every hour of it is rolled, back to the backfill's first
			{26 * time.Hour, now, false},
			{time.Hour, now, true},
			{90 * time.Minute, now, false},
			{27 * time.Hour, now, false},
			{settings.MaxWindow + time.Hour, now, false},
			{24 * time.Hour, fixture.base.Add(24 * time.Hour).Add(settings.MaxFrontierAge), true},
			{24 * time.Hour, fixture.base.Add(24 * time.Hour).Add(settings.MaxFrontierAge + time.Minute), false},
			{24 * time.Hour, fixture.base.Add(24*time.Hour - time.Minute), false},
		} {
			if covered := providerTransferRollupRead(t, ctx, idStrs, test.window, test.now, settings) != nil; covered != test.covered {
				t.Errorf("window %v at %s: covered %v, want %v", test.window, test.now.Format(time.RFC3339), covered, test.covered)
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_transfer_hour WHERE hour_start = $1`, fixture.base.Add(12*time.Hour)))
		})
		if providerTransferRollupRead(t, ctx, idStrs, 24*time.Hour, now, settings) != nil {
			t.Fatal("the read accepted a window with an hour not rolled")
		}
		if providerTransferRollupRead(t, ctx, idStrs, 11*time.Hour, now, settings) == nil {
			t.Fatal("the read declined a window of rolled hours after the missing one")
		}
	})
}

// Day rows, hour rows and kept disputes past Retention go in bounded batches;
// what is younger stays.
func TestProviderTransferRollupRemovesWhatIsPastRetention(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultProviderTransferRollupSettings()
		settings.RetentionBatchSize = 2
		now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
		cutoff := startOfUtcDay(now.Add(-settings.Retention))
		server.Tx(ctx, func(tx server.PgTx) {
			for _, day := range []time.Time{cutoff.Add(-48 * time.Hour), cutoff.Add(-24 * time.Hour), cutoff, cutoff.Add(24 * time.Hour)} {
				for range 3 {
					clientId := server.NewId()
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_day (client_id, day, hour_byte_counts) VALUES ($1, $2, array_fill(1::bigint, ARRAY[24]))`, clientId, day))
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_unresolved (contract_id, hour_start, client_id, byte_count) VALUES ($1, $2, $3, 1)`, server.NewId(), day.Add(time.Hour), clientId))
				}
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_hour (hour_start, roll_time, contract_count, byte_count) VALUES ($1, $1, 0, 0)`, day))
			}
		})
		if removed := removeOldProviderTransferRollup(ctx, now, settings); removed != 6 {
			t.Fatalf("removed %d day rows, want the 6 of the two days before the cutoff", removed)
		}
		for _, table := range []struct {
			sql  string
			want int64
		}{
			{`SELECT count(*) FROM provider_transfer_day WHERE day < $1`, 0},
			{`SELECT count(*) FROM provider_transfer_day WHERE $1 <= day`, 6},
			{`SELECT count(*) FROM provider_transfer_hour WHERE hour_start < $1`, 0},
			{`SELECT count(*) FROM provider_transfer_hour WHERE $1 <= hour_start`, 2},
			{`SELECT count(*) FROM provider_transfer_unresolved WHERE hour_start < $1`, 0},
			{`SELECT count(*) FROM provider_transfer_unresolved WHERE $1 <= hour_start`, 6},
		} {
			if count := providerTransferRollupCount(t, ctx, table.sql, cutoff); count != table.want {
				t.Errorf("%s = %d, want %d", table.sql, count, table.want)
			}
		}
	})
}

// The root cause of the rollup's disk cost (2026-12-13): the task kept nine
// days of day rows, about 29 million a day on Main, for windows no caller
// sends. It now keeps the current UTC day and the two before it, which hold
// every window the list reads from the rollup, here at the end of the day,
// and removes the older days' rows, hours and kept disputes in bounded
// batches: one run deletes at most RetentionBatchCount statements of
// RetentionBatchSize rows from each table, and the next run goes on where it
// stopped. Before the change none of the ten days here was past retention.
func TestProviderTransferRollupKeepsTheCallersDaysAndRemovesOlderInBoundedBatches(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultProviderTransferRollupSettings()
		settings.RetentionBatchSize = 2
		settings.RetentionBatchCount = 3
		now := time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC)
		today := startOfUtcDay(now)
		firstKept := today.Add(-48 * time.Hour)
		// ten days, as nine days of retention kept them: three day rows and
		// kept disputes a day, and the day's first hour
		server.Tx(ctx, func(tx server.PgTx) {
			for back := range 10 {
				day := today.Add(-time.Duration(back) * 24 * time.Hour)
				for range 3 {
					clientId := server.NewId()
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_day (client_id, day, hour_byte_counts) VALUES ($1, $2, array_fill(1::bigint, ARRAY[24]))`, clientId, day))
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_unresolved (contract_id, hour_start, client_id, byte_count) VALUES ($1, $2, $3, 1)`, server.NewId(), day.Add(time.Hour), clientId))
				}
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_transfer_hour (hour_start, roll_time, contract_count, byte_count) VALUES ($1, $1, 0, 0)`, day))
			}
		})
		count := func(sql string) int64 {
			return providerTransferRollupCount(t, ctx, sql, firstKept)
		}

		// the seven older days: 21 day rows, 7 hours and 21 kept disputes, at
		// most three batches of two of each a run
		for run, want := range []struct {
			removedDays int
			days        int64
			hours       int64
			disputes    int64
		}{
			{6, 15, 1, 15},
			{6, 9, 0, 9},
			{6, 3, 0, 3},
			{3, 0, 0, 0},
			{0, 0, 0, 0},
		} {
			removedDays := removeOldProviderTransferRollup(ctx, now, settings)
			days := count(`SELECT count(*) FROM provider_transfer_day WHERE day < $1`)
			hours := count(`SELECT count(*) FROM provider_transfer_hour WHERE hour_start < $1`)
			disputes := count(`SELECT count(*) FROM provider_transfer_unresolved WHERE hour_start < $1`)
			if removedDays != want.removedDays || days != want.days || hours != want.hours || disputes != want.disputes {
				t.Fatalf(
					"run %d removed %d day rows and left %d day rows, %d hours and %d kept disputes before %s; want %d removed and %d, %d and %d left",
					run+1, removedDays, days, hours, disputes, firstKept.Format(time.DateOnly),
					want.removedDays, want.days, want.hours, want.disputes,
				)
			}
		}
		// the current day and the two before it stay whole
		for _, table := range []struct {
			sql  string
			want int64
		}{
			{`SELECT count(*) FROM provider_transfer_day WHERE $1 <= day`, 9},
			{`SELECT count(*) FROM provider_transfer_hour WHERE $1 <= hour_start`, 3},
			{`SELECT count(*) FROM provider_transfer_unresolved WHERE $1 <= hour_start`, 9},
		} {
			if got := count(table.sql); got != table.want {
				t.Errorf("%s = %d, want %d", table.sql, got, table.want)
			}
		}
	})
}

// The windows the provider list's callers send read the rollup at every hour
// of three days of runs, across the retention's removals at each UTC midnight:
// GET /stats/providers' day and POST /stats/providers-last-n's, by default and
// as the explicit day. A longer window reads the contracts, as before the
// rollup, whether or not its days are still kept, so the list never reports a
// window the retention has cut: once the fixture's day is removed from the
// rollup, a window over it shows its contracts. Before the change a window of
// up to seven days read the rollup, and the rollup kept nine days for it.
func TestProviderListReadsTheRollupForTheCallersWindowsAndTheContractsBeyond(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := seedProviderTransferRollupFixture(t, ctx, 1500)
		settings := DefaultProviderTransferRollupSettings()
		idStrs := fixture.allProviderIdStrs()

		first := fixture.base.Add(24*time.Hour + 30*time.Minute)
		var now time.Time
		for hour := range 72 {
			now = first.Add(time.Duration(hour) * time.Hour)
			RollupProviderTransfer(ctx, now, true, settings)
			for _, window := range providerTransferRollupCallerWindows() {
				if providerTransferRollupRead(t, ctx, idStrs, window, now, settings) == nil {
					t.Fatalf("at %s the callers' %v window did not read the rollup", now.Format(time.RFC3339), window)
				}
			}
			for _, window := range []time.Duration{25 * time.Hour, 48 * time.Hour, 72 * time.Hour} {
				if providerTransferRollupRead(t, ctx, idStrs, window, now, settings) != nil {
					t.Fatalf("at %s a %v window read the rollup, which keeps what the callers' day needs", now.Format(time.RFC3339), window)
				}
			}
		}

		// the fixture's day is past retention: gone from the rollup, and a
		// window over it shows its contracts
		if rows := providerTransferRollupCount(t, ctx, `SELECT count(*) FROM provider_transfer_day WHERE day <= $1`, fixture.base); rows != 0 {
			t.Fatalf("%d day rows of the fixture's day are kept past retention at %s", rows, now.Format(time.RFC3339))
		}
		windowStart := now.Add(-96 * time.Hour)
		result, err := statsProviders(fixture.clientSession, windowStart, now, settings)
		if err != nil {
			t.Fatal(err)
		}
		raw := providerTransferRollupRawListBytes(t, ctx, providerStatsIdStrings(fixture.providerIds), windowStart)
		if len(result.Providers) != len(fixture.providerIds) || len(raw) != len(fixture.providerIds) {
			t.Fatalf("the list has %d providers and the contracts over the fixture's day %d, want %d each", len(result.Providers), len(raw), len(fixture.providerIds))
		}
		for _, provider := range result.Providers {
			if want := bytesToGib(raw[provider.ClientId]); provider.TransferDataLast24h != want {
				t.Fatalf("a window over the removed day shows %v GiB for a provider, want its contracts' %v", provider.TransferDataLast24h, want)
			}
		}
	})
}
