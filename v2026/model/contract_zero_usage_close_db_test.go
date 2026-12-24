// Zero-usage contracts are deleted in the transaction that settles them
// (contract_zero_usage_close.go; owner 2026-12-17, "delete on close").
//
// The root cause these pin: a contract that nobody used was kept with its
// closes, close reports and escrow until the contract horizon, about 1.5 KB of
// rows each in the day's partitions, then copied into the usage archive,
// though no reader sums, pays, bills, awards or proves anything from it.
package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The rows a contract holds in each table its close writes, and in the usage
// archive and the close evidence.
type zeroUsageCloseTestRows struct {
	contracts int
	closes    int
	reports   int
	escrows   int
	sweeps    int
	archived  int
	evidence  int
}

func zeroUsageCloseTestRowsOf(t testing.TB, ctx context.Context, contractId server.Id) (rows zeroUsageCloseTestRows) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM transfer_contract WHERE contract_id=$1),
			(SELECT count(*) FROM contract_close WHERE contract_id=$1),
			(SELECT count(*) FROM contract_close_report WHERE contract_id=$1),
			(SELECT count(*) FROM transfer_escrow WHERE contract_id=$1),
			(SELECT count(*) FROM transfer_escrow_sweep WHERE contract_id=$1),
			(SELECT count(*) FROM st_provider_usage_archive WHERE contract_id=$1),
			(SELECT count(*) FROM contract_close_report_evidence WHERE contract_id=$1)`,
			contractId).Scan(&rows.contracts, &rows.closes, &rows.reports, &rows.escrows, &rows.sweeps, &rows.archived, &rows.evidence))
	})
	return
}

// A contract its sender opened and closed without sending a byte, which its
// receiver never saw, settles on the sender's zero final and is deleted in
// that settlement with its closes, close reports and escrow. Its close
// evidence stays, an exact retry of the report is still answered, the
// receiver's late report is refused and writes nothing, the debit journal's
// zero row releases the reservation, and the usage archive keeps no copy.
func TestZeroUsageContractIsDeletedAtClose(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		contractId := createRedisAdmissionTest(ctx, f, 64).ContractId

		report := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.sourceId}
		if _, err := CloseContractWithReport(ctx, report); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, contractId), zeroUsageCloseTestRows{evidence: 1})

		// the settlement's zero debit releases the whole reservation
		flushRedisAdmissionTestDebits(t, ctx, f.balanceId, 1, 1)

		// an exact retry of the sender's report is answered from its evidence
		if _, err := CloseContractWithReport(ctx, report); err != nil {
			t.Fatalf("an exact retry of the sender's report: %v", err)
		}
		// the receiver's late report is refused and writes nothing
		if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.destinationId}); err == nil {
			t.Fatal("a report of a contract deleted at its close was accepted")
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, contractId), zeroUsageCloseTestRows{evidence: 1})
	})
}

// A contract that anyone counted a byte on keeps every row at its close: a
// sender's zero final that reports bytes sent and never acknowledged (what a
// provider that carries nothing leaves behind, the zero-carry judge's
// evidence), two finals that carried bytes, a client's legacy zero final
// that left no evidence, and a contract with an extender party.
func TestContractsThatCountedBytesAreKeptAtClose(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		settled := func(contractId server.Id) bool {
			var settled bool
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT outcome = 'settled' FROM transfer_contract WHERE contract_id=$1`, contractId).Scan(&settled))
			})
			return settled
		}

		unacked := createRedisAdmissionTest(ctx, f, 64).ContractId
		if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: unacked, ClientId: f.sourceId, UnackedByteCount: 3}); err != nil {
			t.Fatal(err)
		}
		if !settled(unacked) {
			t.Fatal("the unacknowledged zero final did not settle")
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, unacked), zeroUsageCloseTestRows{contracts: 1, closes: 2, reports: 1, escrows: 1, evidence: 1})

		carried := createRedisAdmissionTest(ctx, f, 64).ContractId
		for _, clientId := range []server.Id{f.sourceId, f.destinationId} {
			if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: carried, ClientId: clientId, AckedByteCount: 10}); err != nil {
				t.Fatal(err)
			}
		}
		if !settled(carried) {
			t.Fatal("two finals that carried bytes did not settle")
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, carried), zeroUsageCloseTestRows{contracts: 1, closes: 2, reports: 2, escrows: 1, sweeps: 1, evidence: 2})

		legacy := createRedisAdmissionTest(ctx, f, 64).ContractId
		if _, err := CloseClientContractUsage(ctx, legacy, f.sourceId, 0, false); err != nil {
			t.Fatal(err)
		}
		if !settled(legacy) {
			t.Fatal("the legacy zero final did not settle")
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, legacy), zeroUsageCloseTestRows{contracts: 1, closes: 2, escrows: 1})

		extended := createRedisAdmissionTest(ctx, f, 64).ContractId
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_extender(contract_id,extender_id,party,client_id,network_id)
				VALUES($1,$2,'source',$3,$4)`, extended, server.NewId(), f.sourceId, f.sourceNetworkId))
		})
		if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: extended, ClientId: f.sourceId}); err != nil {
			t.Fatal(err)
		}
		if !settled(extended) {
			t.Fatal("the extender party's zero final did not settle")
		}
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, extended), zeroUsageCloseTestRows{contracts: 1, closes: 2, reports: 1, escrows: 1, evidence: 1})
	})
}

// The usage archive keeps no copy of an exactly zero-byte snapshot when its
// contract is deleted, and keeps every other snapshot exactly as before: one
// that credited bytes, and an expiry's zero-byte snapshot with its retained
// reports.
func TestUsageArchiveKeepsNoCopyOfAZeroByteSnapshot(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		f := newNetEscrowOrderingTestFixture(t, ctx)

		// kept at its close: a legacy zero final leaves no evidence
		zero := createRedisAdmissionTest(ctx, f, 64).ContractId
		if _, err := CloseClientContractUsage(ctx, zero, f.sourceId, 0, false); err != nil {
			t.Fatal(err)
		}
		carried := createRedisAdmissionTest(ctx, f, 64).ContractId
		for _, clientId := range []server.Id{f.sourceId, f.destinationId} {
			if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: carried, ClientId: clientId, AckedByteCount: 10}); err != nil {
				t.Fatal(err)
			}
		}
		expired := createRedisAdmissionTest(ctx, f, 64).ContractId
		if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: expired, ClientId: f.sourceId, AckedByteCount: 10}); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			state, err := prepareContractExpiryInTx(ctx, tx, expired, server.NowUtc().Add(time.Hour))
			server.Raise(err)
			if state == nil {
				t.Fatal("fixture did not start the contract's expiry")
			}
		})
		// a started expiry is due whatever its quiet period
		count, _, err := ForceCloseOpenContractIdsPage(ctx, server.NowUtc().Add(-24*time.Hour), 32, 1, 0, 0, nil)
		if err != nil || count != 1 {
			t.Fatalf("the expiry did not settle the one-sided contract: count=%d err=%v", count, err)
		}

		var usage map[server.Id][]byte
		server.Db(ctx, func(conn server.PgConn) {
			usage = map[server.Id][]byte{}
			rows, err := conn.Query(ctx, `SELECT contract_id, provider_usage::text FROM transfer_contract WHERE contract_id = ANY($1)`, []server.Id{zero, carried, expired})
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var contractId server.Id
					var snapshot string
					server.Raise(rows.Scan(&contractId, &snapshot))
					usage[contractId] = []byte(snapshot)
				}
			})
		})
		connect.AssertEqual(t, len(usage), 3)

		server.Tx(ctx, func(tx server.PgTx) {
			ids := []server.Id{zero, carried, expired}
			server.RaisePgResult(tx.Exec(ctx, contractHorizonDeleteDependentsSql, ids))
			server.RaisePgResult(tx.Exec(ctx, contractHorizonDeleteContractsSql, ids))
		})
		archived := map[server.Id][]byte{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `SELECT contract_id, provider_usage::text FROM st_provider_usage_archive WHERE contract_id = ANY($1)`, []server.Id{zero, carried, expired})
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var contractId server.Id
					var snapshot string
					server.Raise(rows.Scan(&contractId, &snapshot))
					archived[contractId] = []byte(snapshot)
				}
			})
		})
		if _, ok := archived[zero]; ok {
			t.Error("the usage archive copied a zero-byte snapshot")
		}
		for name, contractId := range map[string]server.Id{"credited": carried, "expiry": expired} {
			if string(archived[contractId]) != string(usage[contractId]) {
				t.Errorf("the %s snapshot was not archived exactly: %q, want %q", name, archived[contractId], usage[contractId])
			}
		}
	})
}

// The expiry sweep that selected a contract a live report then settled and
// deleted at its close counts it as settled: nothing is left to close, and
// the sweep raises no error.
func TestExpirySweepCountsAContractDeletedAtCloseAsSettled(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		contractId := createRedisAdmissionTest(ctx, f, 64).ContractId
		if _, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.sourceId}); err != nil {
			t.Fatal(err)
		}
		// as its close deletes it (a build without the delete leaves it)
		server.Tx(ctx, func(tx server.PgTx) {
			ids := []server.Id{contractId}
			server.RaisePgResult(tx.Exec(ctx, contractHorizonDeleteDependentsSql, ids))
			server.RaisePgResult(tx.Exec(ctx, contractHorizonDeleteContractsSql, ids))
		})
		connect.AssertEqual(t, zeroUsageCloseTestRowsOf(t, ctx, contractId).contracts, 0)

		var err error
		if r := server.HandleError(func() {
			err = closeContractWithExpiryScope(ctx, nil, contractId, f.destinationId, ContractPartyDestination, 0, false)
		}); r != nil {
			t.Fatalf("the expiry's close of a contract deleted at its close raised: %v", r)
		}
		if !errors.Is(err, errContractAlreadySettled) {
			t.Fatalf("the expiry's close of a contract deleted at its close: %v, want already settled", err)
		}
	})
}

// The zero-carry judge reaches the same verdicts, on the same counts, whether
// or not the zero-usage contracts it reads past are there: it never counts a
// contract its client's own report shows idle (providerZeroCarryIdleSql), and
// those are the contracts deleted at close.
func TestZeroCarryJudgesAlikeWithoutZeroUsageContracts(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Tbilisi", "Tbilisi", "Georgia", "ge")

		// each pair: one provider keeps its zero-usage contracts, its twin's
		// are deleted as at their close
		type twins struct {
			kept, deleted *egressTestProvider
		}
		zombie := twins{zeroCarryTestCandidate(ctx, t, city), zeroCarryTestCandidate(ctx, t, city)}
		light := twins{zeroCarryTestCandidate(ctx, t, city), zeroCarryTestCandidate(ctx, t, city)}
		carrying := twins{zeroCarryTestCandidate(ctx, t, city), zeroCarryTestCandidate(ctx, t, city)}
		for _, provider := range []*egressTestProvider{zombie.kept, zombie.deleted, light.kept, light.deleted, carrying.kept, carrying.deleted} {
			networks := zeroCarryTestNetworks(ctx, 5)
			switch {
			case provider == zombie.kept || provider == zombie.deleted:
				// 25 contracts sent into and never acknowledged: a verdict
				zeroUsageCloseTestContracts(ctx, t, provider, networks, 5, 0, 4096)
			case provider == light.kept || provider == light.deleted:
				// 15 of them: under the minimum
				zeroUsageCloseTestContracts(ctx, t, provider, networks, 3, 0, 4096)
			default:
				// 25 of them, and one contract that carried
				zeroUsageCloseTestContracts(ctx, t, provider, networks, 5, 0, 4096)
				zeroUsageCloseTestContracts(ctx, t, provider, networks[:1], 1, 64*1024, 0)
			}
			idle := zeroUsageCloseTestContracts(ctx, t, provider, networks, 4, 0, 0)
			if provider == zombie.deleted || provider == light.deleted || provider == carrying.deleted {
				for _, contractId := range idle {
					var deleted contractZeroUsageDeleted
					server.Tx(ctx, func(tx server.PgTx) {
						deleted = deleteZeroUsageContractInTx(ctx, tx, contractId)
					})
					connect.AssertEqual(t, deleted, contractZeroUsageDeleted{contracts: 1, closes: 2})
				}
			}
		}
		egressTestPasses(ctx, t)

		JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, zeroCarryTestSettings())
		now := server.NowUtc()
		for name, pair := range map[string]twins{"zombie": zombie, "light": light, "carrying": carrying} {
			kept := GetProviderZeroCarryVerdict(ctx, pair.kept.clientId, now)
			deleted := GetProviderZeroCarryVerdict(ctx, pair.deleted.clientId, now)
			if (kept == nil) != (deleted == nil) {
				t.Fatalf("the %s twins were judged apart: kept %+v, deleted %+v", name, kept, deleted)
			}
			if kept != nil && (kept.ContractCount != deleted.ContractCount || kept.NetworkCount != deleted.NetworkCount) {
				t.Fatalf("the %s twins' verdicts count apart: kept %+v, deleted %+v", name, kept, deleted)
			}
		}
		if !zeroCarryTestHeld(ctx, zombie.kept) || zeroCarryTestHeld(ctx, light.kept) || zeroCarryTestHeld(ctx, carrying.kept) {
			t.Fatal("the fixture's verdicts are not the zombie's alone")
		}
	})
}

// Inserts perNetwork settled contracts from each source network to the
// provider, closed an hour ago by two finals of zero acknowledged bytes with
// a usage snapshot of byteCount, and the sender's final report of unacked
// bytes sent and never acknowledged. Returns their ids.
func zeroUsageCloseTestContracts(
	ctx context.Context,
	t testing.TB,
	provider *egressTestProvider,
	sourceNetworkIds []server.Id,
	perNetwork int,
	byteCount ByteCount,
	unacked int,
) (contractIds []server.Id) {
	t.Helper()
	providers := []contractProviderUsage{}
	if 0 < byteCount {
		providers = append(providers, contractProviderUsage{ClientId: provider.clientId, NetworkId: provider.networkId, ByteCount: byteCount})
	}
	usage := map[string]any{"version": 1, "byte_count": byteCount, "providers": providers}
	closeTime := server.NowUtc().Add(-time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		for _, sourceNetworkId := range sourceNetworkIds {
			for range perNetwork {
				contractId := server.NewId()
				sourceId := server.NewId()
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO transfer_contract (
						contract_id, source_network_id, source_id, destination_network_id, destination_id,
						transfer_byte_count, create_time, close_time, outcome, provider_usage, usage_origin_is_source
					)
					VALUES ($1, $2, $3, $4, $5, 1048576, $6, $7, 'settled', $8, true)`,
					contractId, sourceNetworkId, sourceId, provider.networkId, provider.clientId,
					closeTime.Add(-30*time.Second), closeTime, usage,
				))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO contract_close (contract_id, party, used_transfer_byte_count, close_time, checkpoint)
					VALUES ($1, 'source', $2, $3, false), ($1, 'destination', $2, $3, false)`,
					contractId, byteCount, closeTime,
				))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO contract_close_report_evidence
						(client_id, report_id, contract_id, party, acked_byte_count, unacked_byte_count, checkpoint, accepted_at)
					VALUES ($1, $2, $3, 'source', $4, $5, false, $6)`,
					sourceId, server.NewId(), contractId, byteCount, unacked, closeTime,
				))
				contractIds = append(contractIds, contractId)
			}
		}
	})
	return
}
