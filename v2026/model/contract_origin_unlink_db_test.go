// The contract origin unlink against the migrated schema: a final contract
// past the window loses its origin, payer, settled escrows and unpaid sweeps'
// balance, and keeps its provider, bytes and usage; every contract that is not
// final keeps everything; the provider stats count no client for it; and a
// late close report from its origin is answered as for any settled contract.
package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One fixture contract of the unlink tests: two closes, one settled escrow
// and one unpaid modern sweep (with provider payouts) unless legacySweep.
type originUnlinkTestContract struct {
	contractId           server.Id
	sourceNetworkId      server.Id
	sourceId             server.Id
	destinationNetworkId server.Id
	destinationId        server.Id
	// nil for a contract without a payer
	payerNetworkId *server.Id
	createTime     time.Time
	closeTime      *time.Time
	// "" is a NULL outcome
	outcome     string
	originIsSrc bool
	companionId *server.Id
	settled     bool
	legacySweep bool
}

func newOriginUnlinkTestContract(f netEscrowOrderingTestFixture, createTime time.Time) *originUnlinkTestContract {
	closeTime := createTime.Add(time.Hour)
	payer := f.sourceNetworkId
	return &originUnlinkTestContract{
		contractId:           horizonTestContractId(createTime),
		sourceNetworkId:      f.sourceNetworkId,
		sourceId:             f.sourceId,
		destinationNetworkId: f.destinationNetworkId,
		destinationId:        f.destinationId,
		payerNetworkId:       &payer,
		createTime:           createTime,
		closeTime:            &closeTime,
		outcome:              "settled",
		originIsSrc:          true,
		settled:              true,
	}
}

func insertOriginUnlinkTestContracts(t testing.TB, ctx context.Context, f netEscrowOrderingTestFixture, contracts ...*originUnlinkTestContract) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		for _, contract := range contracts {
			var outcome *string
			var usage *contractUsageSnapshot
			providerClientId, providerNetworkId := contract.destinationId, contract.destinationNetworkId
			if !contract.originIsSrc {
				providerClientId, providerNetworkId = contract.sourceId, contract.sourceNetworkId
			}
			if contract.outcome != "" {
				outcome = &contract.outcome
				usage = &contractUsageSnapshot{Version: 1, ByteCount: 1024, Providers: []contractProviderUsage{
					{ClientId: providerClientId, NetworkId: providerNetworkId, ByteCount: 1024},
				}}
			}
			var closeTime *time.Time
			if contract.closeTime != nil {
				utc := contract.closeTime.UTC()
				closeTime = &utc
			}
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract
				(contract_id,source_network_id,source_id,destination_network_id,destination_id,payer_network_id,companion_contract_id,
				 transfer_byte_count,create_time,close_time,outcome,provider_usage,usage_origin_is_source)
				VALUES($1,$2,$3,$4,$5,$6,$7,1024,$8,$9,$10,$11,$12)`,
				contract.contractId, contract.sourceNetworkId, contract.sourceId, contract.destinationNetworkId, contract.destinationId,
				contract.payerNetworkId, contract.companionId, contract.createTime.UTC(), closeTime, outcome, usage, contract.originIsSrc))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count)
				VALUES($1,'source',1024),($1,'destination',1024)`, contract.contractId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow(contract_id,balance_id,balance_byte_count,settled)
				VALUES($1,$2,0,$3)`, contract.contractId, f.balanceId, contract.settled))
			sweepTime := contract.createTime.UTC()
			if closeTime != nil {
				sweepTime = *closeTime
			}
			var payouts *string
			if !contract.legacySweep {
				value := `[{"client_id":"` + providerClientId.String() + `","payout_byte_count":1024,"payout_nano_cents":0}]`
				payouts = &value
			}
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow_sweep
				(contract_id,balance_id,network_id,payout_byte_count,payout_net_revenue_nano_cents,provider_payouts,sweep_time)
				VALUES($1,$2,$3,1024,0,$4::jsonb,$5)`, contract.contractId, f.balanceId, providerNetworkId, payouts, sweepTime))
		}
	}, server.TxReadCommitted, server.OptNoRetry())
}

// The parties, payer and balance links of a contract as stored.
type originUnlinkTestRow struct {
	sourceNetworkId      server.Id
	sourceId             server.Id
	destinationNetworkId server.Id
	destinationId        server.Id
	payerNetworkId       *server.Id
	providerUsage        []byte
	escrows              int64
	closes               int64
	sweepBalanceIds      []server.Id
}

func readOriginUnlinkTestRow(t testing.TB, ctx context.Context, contractId server.Id) originUnlinkTestRow {
	t.Helper()
	var row originUnlinkTestRow
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT source_network_id, source_id, destination_network_id, destination_id, payer_network_id, provider_usage::text::bytea,
				(SELECT count(*) FROM transfer_escrow WHERE contract_id = $1),
				(SELECT count(*) FROM contract_close WHERE contract_id = $1),
				ARRAY(SELECT balance_id FROM transfer_escrow_sweep WHERE contract_id = $1 ORDER BY balance_id)
			FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(
			&row.sourceNetworkId, &row.sourceId, &row.destinationNetworkId, &row.destinationId, &row.payerNetworkId,
			&row.providerUsage, &row.escrows, &row.closes, &row.sweepBalanceIds))
	})
	return row
}

func setOriginUnlinkTestControl(t testing.TB, ctx context.Context, fields map[string]string) {
	t.Helper()
	controlCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	server.Raise(SetContractOriginUnlinkControl(controlCtx, fields))
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Raise(RemoveContractOriginUnlinkControl(cleanupCtx))
	})
}

func runOriginUnlinkTest(t testing.TB, ctx context.Context, now time.Time, cursor ContractOriginUnlinkCursor) (*ContractOriginUnlinkReport, ContractOriginUnlinkCursor) {
	t.Helper()
	settings := DefaultContractOriginUnlinkSettings()
	// not what these tests are about: on a busy host the control's read can take
	// longer than the code's two seconds, and the run then stops, as it should
	settings.ControlTimeout = 30 * time.Second
	settings.BatchSize = 3
	report, next, err := UnlinkContractOrigins(ctx, now, cursor, settings)
	if err != nil {
		t.Fatal(err)
	}
	return report, next
}

// The root case: a final contract past the window loses every link to the
// account that originated and paid for it, and keeps the provider's record.
// Every contract that something still needs keeps its origin.
func TestContractOriginUnlinkRemovesOnlyFinalOrigins(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		usePayoutTransition(t)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		old := now.Add(-30 * 24 * time.Hour)
		at := func(i int) time.Time { return old.Add(time.Duration(i) * time.Second) }

		forward := newOriginUnlinkTestContract(f, at(0))
		// a companion: the provider is the source, the origin the destination
		companionOf := forward.contractId
		companion := newOriginUnlinkTestContract(f, at(1))
		companion.sourceNetworkId, companion.sourceId = f.destinationNetworkId, f.destinationId
		companion.destinationNetworkId, companion.destinationId = f.sourceNetworkId, f.sourceId
		companion.originIsSrc = false
		companion.companionId = &companionOf
		// a network's own two devices: both parties are the account's
		sameNetwork := newOriginUnlinkTestContract(f, at(2))
		sameNetwork.destinationNetworkId = f.sourceNetworkId
		unfunded := newOriginUnlinkTestContract(f, at(3))
		unfunded.payerNetworkId = nil

		unresolved := newOriginUnlinkTestContract(f, at(4))
		unresolved.outcome = ""
		unresolved.closeTime = nil
		unresolved.settled = false
		unsettled := newOriginUnlinkTestContract(f, at(5))
		unsettled.settled = false
		legacy := newOriginUnlinkTestContract(f, at(6))
		legacy.legacySweep = true
		young := newOriginUnlinkTestContract(f, now.Add(-2*24*time.Hour))

		insertOriginUnlinkTestContracts(t, ctx, f, forward, companion, sameNetwork, unfunded, unresolved, unsettled, legacy, young)

		// off until the control sets a mode
		report, next := runOriginUnlinkTest(t, ctx, now, ContractOriginUnlinkCursor{})
		if report.Mode != ContractHorizonModeOff || report.Unlinked != 0 || next != (ContractOriginUnlinkCursor{}) {
			t.Fatalf("off: %+v next %v", report, next)
		}
		// a dry run reads and writes nothing, and keeps its cursor
		setOriginUnlinkTestControl(t, ctx, map[string]string{"mode": "dry_run", "maxRowsPerSecond": "5000"})
		report, next = runOriginUnlinkTest(t, ctx, now, ContractOriginUnlinkCursor{})
		if report.Unlinked != 0 || next != (ContractOriginUnlinkCursor{}) || !report.CaughtUp {
			t.Fatalf("dry run: %+v next %v", report, next)
		}
		if row := readOriginUnlinkTestRow(t, ctx, forward.contractId); row.sourceId != f.sourceId || row.escrows != 1 {
			t.Fatalf("dry run wrote: %+v", row)
		}

		setOriginUnlinkTestControl(t, ctx, map[string]string{"mode": "on", "maxRowsPerSecond": "5000"})
		report, next = runOriginUnlinkTest(t, ctx, now, ContractOriginUnlinkCursor{})
		if !report.CaughtUp || report.Unlinked != 4 || report.EscrowsDeleted != 4 || report.SweepsRekeyed != 4 {
			t.Fatalf("on: %+v", report)
		}
		if report.Kept[contractHorizonProtectedUnresolved] != 1 || report.Kept[contractHorizonProtectedUnsettled] != 1 || report.Kept[contractOriginUnlinkKeptLegacy] != 1 {
			t.Fatalf("kept: %v", report.Kept)
		}
		if next.ContractId == (server.Id{}) {
			t.Fatalf("the cursor did not move")
		}

		zero := server.Id{}
		row := readOriginUnlinkTestRow(t, ctx, forward.contractId)
		if row.sourceId != zero || row.sourceNetworkId != zero || row.payerNetworkId == nil || *row.payerNetworkId != zero {
			t.Errorf("forward origin kept: %+v", row)
		}
		if row.destinationId != f.destinationId || row.destinationNetworkId != f.destinationNetworkId {
			t.Errorf("forward provider lost: %+v", row)
		}
		if row.escrows != 0 || row.closes != 2 || len(row.providerUsage) == 0 {
			t.Errorf("forward escrows %d closes %d usage %q", row.escrows, row.closes, row.providerUsage)
		}
		if len(row.sweepBalanceIds) != 1 || row.sweepBalanceIds[0] == f.balanceId {
			t.Errorf("forward sweep still names the balance: %v", row.sweepBalanceIds)
		}

		row = readOriginUnlinkTestRow(t, ctx, companion.contractId)
		if row.destinationId != zero || row.destinationNetworkId != zero {
			t.Errorf("companion origin kept: %+v", row)
		}
		if row.sourceId != f.destinationId || row.sourceNetworkId != f.destinationNetworkId {
			t.Errorf("companion provider lost: %+v", row)
		}

		row = readOriginUnlinkTestRow(t, ctx, sameNetwork.contractId)
		if row.sourceId != zero || row.destinationId != zero || row.sourceNetworkId != zero || row.destinationNetworkId != zero {
			t.Errorf("same-network parties kept: %+v", row)
		}

		row = readOriginUnlinkTestRow(t, ctx, unfunded.contractId)
		if row.sourceId != zero || row.payerNetworkId != nil {
			t.Errorf("unfunded: %+v", row)
		}

		for _, kept := range []*originUnlinkTestContract{unresolved, unsettled, legacy, young} {
			row := readOriginUnlinkTestRow(t, ctx, kept.contractId)
			if row.sourceId != f.sourceId || row.sourceNetworkId != f.sourceNetworkId || row.escrows != 1 ||
				len(row.sweepBalanceIds) != 1 || row.sweepBalanceIds[0] != f.balanceId {
				t.Errorf("%s lost its links: %+v", kept.contractId, row)
			}
		}

		// a second run reads past the window's end and changes nothing
		report, _ = runOriginUnlinkTest(t, ctx, now, next)
		if report.Unlinked != 0 || !report.CaughtUp {
			t.Fatalf("rerun: %+v", report)
		}
		// from the start again, the unlinked contracts count as unlinked
		report, _ = runOriginUnlinkTest(t, ctx, now, ContractOriginUnlinkCursor{})
		if report.Unlinked != 0 || report.Kept[contractOriginUnlinkKeptUnlinked] != 4 {
			t.Fatalf("restart: %+v", report)
		}

		// the provider stats count the contract and no client for it
		var statsContracts, statsClients int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT coalesce(sum(contracts), 0), coalesce(sum(clients), 0) FROM (`+
				providerStatsClientContractsSql+`) AS stats(day, contracts, clients)`, f.destinationId, old.Add(-time.Hour)).Scan(&statsContracts, &statsClients))
		})
		// forward, unfunded, unresolved, unsettled, legacy and young name the
		// provider as destination (sameNetwork's destination was the
		// network's own and is gone); the last four still name their client,
		// one source on two days
		if statsContracts != 6 || statsClients != 2 {
			t.Errorf("provider stats contracts %d clients %d, want 6 and 2", statsContracts, statsClients)
		}
	})
}

// A late close report from the origin of an unlinked contract is answered
// as for any settled contract, not as from a stranger.
func TestCloseReportOnAnUnlinkedContractIsAlreadySettled(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		usePayoutTransition(t)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		contract := newOriginUnlinkTestContract(f, now.Add(-30*24*time.Hour))
		insertOriginUnlinkTestContracts(t, ctx, f, contract)
		setOriginUnlinkTestControl(t, ctx, map[string]string{"mode": "on", "maxRowsPerSecond": "5000"})
		if report, _ := runOriginUnlinkTest(t, ctx, now, ContractOriginUnlinkCursor{}); report.Unlinked != 1 {
			t.Fatalf("unlink: %+v", report)
		}
		var err error
		server.Tx(ctx, func(tx server.PgTx) {
			_, err = admitContractCloseReportInTx(ctx, tx, ContractCloseReport{
				ContractId: contract.contractId, ClientId: f.sourceId, ReportId: server.NewId(), AckedByteCount: 1024,
			}, func() originalCloseKeyRead { return originalCloseKeyRead{} })
		})
		if !errors.Is(err, errContractAlreadySettled) {
			t.Fatalf("late report from the origin = %v, want already settled", err)
		}
		// which party sent it is gone with the origin; when it settled is not
		var resolved *ContractResolvedCloseError
		if !errors.As(err, &resolved) || resolved.Party != "" || resolved.ResolvedAt == nil {
			t.Fatalf("late report from the origin = %+v, want no party and the close time", resolved)
		}
	})
}
