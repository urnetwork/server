package model

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A contract statement of the callers, by words of its own that its day bounds
// leave alone.
var contractIdDayCallerStatements = map[string]string{
	"contract deadline":              "SELECT expiration_time FROM transfer_contract WHERE",
	"force close deadline and grant": "SELECT contract.expiration_time, escrow.balance_id",
	"force close owner batch":        "SELECT contract.contract_id,contract.expiration_time,escrow.balance_id",
	"expiry header lock":             "usage_origin_is_source, usage_unverified, provider_usage, transfer_byte_count, expiration_time FROM transfer_contract",
	"expiry reports":                 "SELECT party, used_transfer_byte_count, checkpoint, close_time FROM contract_close",
	"expiry proof":                   "UPDATE transfer_contract SET usage_unverified=true,provider_usage=$2",
	"participants' contract":         "payer_network_id, companion_contract_id, stream_id FROM transfer_contract WHERE",
	"participants of the stream":     "SELECT contract_participant.client_id,contract_participant.network_id FROM transfer_contract",
	"participants by extender":       "SELECT client_id,network_id FROM contract_extender WHERE",
	"settlement escrows":             "AS requested_contract(contract_id)",
	"debit flush escrows":            "AS entry(contract_id,amount)",
}

// Root cause: these statements name one contract, or the contracts of one
// debit batch, without the day of the id, so the generic plan PostgreSQL
// caches for each locks every partition of its contract tables. Here the
// callers send them on partitioned tables, and each statement as it was sent
// is run again in a generic plan. Before the change this failed for each of them,
// with locks on every other day's partitions.
func TestContractExpirySettlementAndDebitLockOnlyTheirDay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		if server.IsContractPartitioned(ctx) {
			t.Skip("cuts the test database over itself")
		}
		server.Testing_PartitionContractsFrom(ctx, server.ContractPartitionDayStart(server.NowUtc()).AddDate(0, 0, -6))
		ranges := contractPartitionRanges(t, ctx)

		scenario := settlementScenario{
			Escrow: "native", Amount: Mib, Outcome: ContractOutcomeSettled,
			HasSource: true, Source: 1000, HasDestination: true, Destination: 1000,
			StreamMembers: 2, Extenders: "extra", Inline: true,
		}
		settledId, balanceIds := scenario.setUp(t, ctx, nil)
		scenario.SourceCheckpoint, scenario.DestinationCheckpoint = true, true
		expiredId, _ := scenario.setUp(t, ctx, nil)
		// the two ids may be minted on either side of midnight
		days := contractDaysOfIds(settledId, expiredId)

		trace, closeTrace := traceSettlementRoundTrips(t, ctx)
		defer closeTrace()
		traced := trace.mark(ctx)

		deadline, err := GetContractExpirationTime(traced, expiredId)
		if err != nil || deadline == nil {
			t.Fatalf("contract deadline %v: %v", deadline, err)
		}
		if found, _, grants := readForceCloseDeadlineOwner(traced, expiredId); !found || len(grants) != 1 {
			t.Fatalf("force close owner found %t with %d grants", found, len(grants))
		}
		// two open rows of one page that share a payer's turn
		turn := make(chan struct{}, 1)
		forceCloseDeadlineOwnerBatches(traced, []*contractExpiryState{{contractId: settledId}, {contractId: expiredId}}, []chan struct{}{turn, turn}, server.NowUtc())
		server.Tx(traced, func(tx server.PgTx) {
			state, err := prepareContractExpiryInTx(traced, tx, expiredId, server.NowUtc().Add(time.Hour))
			server.Raise(err)
			if state == nil || !state.usageUnverifiedRetained {
				t.Fatalf("the expiry kept no proof: %+v", state)
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		server.Tx(traced, func(tx server.PgTx) {
			_, closed, err := settleEscrowWithOptionsInTx(traced, tx, settledId, scenario.Outcome, scenario.Inline, scenario.Wake)
			server.Raise(err)
			if !closed {
				t.Fatal("the settlement closed no contract")
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		if applied, _, busy, err := flushTransferDebitBalance(traced, balanceIds[0]); err != nil || busy || applied != 1 {
			t.Fatalf("the debit flush applied %d (busy %t): %v", applied, busy, err)
		}

		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		sent := map[string]int{}
		for _, statement := range settlementStatementsOf(trace.take()) {
			text := strings.Join(strings.Fields(statement.sql), " ")
			named := ""
			for name, words := range contractIdDayCallerStatements {
				if strings.Contains(text, words) {
					named = name
				}
			}
			if named == "" {
				if contractIdDayStatementTablePattern.MatchString(text) && !strings.HasPrefix(text, "INSERT") && !strings.Contains(text, "ALL (ARRAY[") {
					t.Logf("also sent without a day: %s", settlementStatementName(text))
				}
				continue
			}
			sent[named] += 1
			if locked, _ := contractIdDayStatementLocks(t, ctx, conn, ranges, days, "force_generic_plan", statement.sql, statement.args); len(locked) != 0 {
				t.Errorf("%s locks %d relations outside its contract's day", named, len(locked))
			}
		}
		for name := range contractIdDayCallerStatements {
			if sent[name] == 0 {
				t.Errorf("no caller sent the statement of the %s", name)
			}
		}
	})
}
