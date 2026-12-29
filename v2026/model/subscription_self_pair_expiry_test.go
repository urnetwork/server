// A self-pair contract has one client as both its source and its destination.
// Every close resolved its party from the client id, which for that client
// always names the source, so no close the server wrote for the destination
// was ever applied: the expiry sweep's missing peer and a zero final's
// receiver completion both landed on the already final source. The sweep
// then found the contract non-final on every pass and failed its page with
// "contract remained non-final after force-close attempt" until the absolute
// deadline closed it. The server now names the party of each close it writes.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// One payer network whose single client is both ends of a funded contract.
type selfPairExpiryFixture struct {
	contractId server.Id
	clientId   server.Id
	balanceId  server.Id
}

// Reserves a 1 MiB self-pair contract with escrow through the public owner,
// as connect control creates one.
func newSelfPairExpiryFixture(t testing.TB, ctx context.Context) *selfPairExpiryFixture {
	t.Helper()
	networkId := server.NewId()
	clientId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, "synthetic-self-pair-"+networkId.String(), server.NewId())
	insertContractLifecycleTestClients(t, ctx, map[server.Id]server.Id{clientId: networkId})
	hostNow := server.NowUtc()
	AddBasicTransferBalance(ctx, networkId, forceCloseDisputeInitialBalance,
		hostNow.Add(-forceCloseDisputeBalanceClockMargin), hostNow.Add(24*time.Hour))
	balances := GetActiveTransferBalances(ctx, networkId)
	connect.AssertEqual(t, 1, len(balances))
	contractId, _, err := CreateContract(ctx, networkId, clientId, networkId, clientId, ByteCount(1024*1024))
	if err != nil {
		t.Fatal("self-pair fixture could not reserve", err)
	}
	AddToStream(ctx, contractId, clientId, clientId, nil)
	return &selfPairExpiryFixture{contractId: contractId, clientId: clientId, balanceId: balances[0].BalanceId}
}

// Moves the contract and its reports past the quiet period, as the dispute
// fixture does, and returns the sweep cutoff that selects it. The absolute
// deadline stays an hour ahead, so the sweep, not the deadline owner, closes it.
func (self *selfPairExpiryFixture) age(t testing.TB, ctx context.Context) time.Time {
	t.Helper()
	createTime := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx,
			`UPDATE transfer_contract SET create_time = $2 WHERE contract_id = $1`, self.contractId, createTime))
		server.RaisePgResult(tx.Exec(ctx,
			`UPDATE contract_close SET close_time = $2 WHERE contract_id = $1`, self.contractId, createTime))
	}, server.TxReadCommitted)
	return createTime.Add(time.Hour)
}

// The terminal fields and each party's final count (-1 when the party has no
// final close).
type selfPairExpiryState struct {
	outcome          string
	open             bool
	dispute          bool
	sourceFinal      ByteCount
	destinationFinal ByteCount
	debitByteCount   ByteCount
	debitCount       int
}

func (self *selfPairExpiryFixture) state(t testing.TB, ctx context.Context) selfPairExpiryState {
	t.Helper()
	state := selfPairExpiryState{sourceFinal: -1, destinationFinal: -1}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx,
			`SELECT coalesce(outcome,''), open, dispute FROM transfer_contract WHERE contract_id=$1`,
			self.contractId,
		).Scan(&state.outcome, &state.open, &state.dispute))
		rows, err := conn.Query(ctx,
			`SELECT party, used_transfer_byte_count FROM contract_close WHERE contract_id=$1 AND NOT checkpoint`,
			self.contractId,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var party ContractParty
				var byteCount ByteCount
				server.Raise(rows.Scan(&party, &byteCount))
				switch party {
				case ContractPartySource:
					state.sourceFinal = byteCount
				case ContractPartyDestination:
					state.destinationFinal = byteCount
				}
			}
		})
		server.Raise(conn.QueryRow(ctx,
			`SELECT count(*), COALESCE(sum(debit_byte_count),0) FROM transfer_debit_journal WHERE contract_id=$1 AND balance_id=$2`,
			self.contractId, self.balanceId,
		).Scan(&state.debitCount, &state.debitByteCount))
	})
	return state
}

// The 12-15 shape with no report: the sweep writes both finals itself. The
// destination's final must land on the destination, and the contract settles
// in that one pass with no page error.
func TestForceCloseSelfPairWithoutReportsSettles(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		f := newSelfPairExpiryFixture(t, ctx)
		cutoff := f.age(t, ctx)
		count, err := ForceCloseOpenContractIds(ctx, cutoff, 10, 1, 0, 0)
		if err != nil {
			t.Fatal("the sweep failed its self-pair row", count, err)
		}
		state := f.state(t, ctx)
		if state.outcome != ContractOutcomeSettled || state.open || state.dispute {
			t.Fatalf("the self-pair stayed non-final after the sweep: %+v", state)
		}
		if state.sourceFinal != 0 || state.destinationFinal != 0 {
			t.Fatalf("the sweep did not write each party's zero final: %+v", state)
		}
		if _, _, found := GetStream(ctx, f.contractId); found {
			t.Fatal("the settled self-pair kept its stream membership")
		}
	})
}

// A source final (here an internal close, which keeps the two-final rule) and
// no destination report: the sweep's missing destination accepts the source's
// count, and the payer is charged that count once, as the deadline owner
// charges a source-only contract.
func TestForceCloseSelfPairDestinationAcceptsSource(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		f := newSelfPairExpiryFixture(t, ctx)
		const used = ByteCount(4096)
		connect.AssertEqual(t, nil, CloseContract(ctx, f.contractId, f.clientId, used, false))
		if state := f.state(t, ctx); state.outcome != "" || !state.open || state.sourceFinal != used || state.destinationFinal != -1 {
			t.Fatalf("fixture: the internal source final settled or landed elsewhere: %+v", state)
		}
		cutoff := f.age(t, ctx)
		count, err := ForceCloseOpenContractIds(ctx, cutoff, 10, 1, 0, 0)
		if err != nil {
			t.Fatal("the sweep failed its self-pair row", count, err)
		}
		state := f.state(t, ctx)
		if state.outcome != ContractOutcomeSettled || state.open || state.dispute {
			t.Fatalf("the self-pair stayed non-final after the sweep: %+v", state)
		}
		if state.sourceFinal != used || state.destinationFinal != used {
			t.Fatalf("the missing destination did not accept the source's count: %+v", state)
		}
		if state.debitCount != 1 || state.debitByteCount != used {
			t.Fatalf("the payer was not charged the source's count once: %+v", state)
		}
		// A second pass finds nothing to do and fails nothing.
		if _, err := ForceCloseOpenContractIds(ctx, cutoff, 10, 1, 0, 0); err != nil {
			t.Fatal("a repeat pass failed", err)
		}
		if repeat := f.state(t, ctx); repeat != state {
			t.Fatalf("a repeat pass changed the settled self-pair: %+v -> %+v", state, repeat)
		}
	})
}

// The client's own zero final settles at once under the zero-final policy
// (owner, 2026-10-28): the report owner completes the receiver as a zero
// final. For a self-pair that completion landed on the source, so the
// contract stayed open for the sweep, which then failed on it.
func TestSelfPairClientZeroFinalSettles(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		f := newSelfPairExpiryFixture(t, ctx)
		if _, err := CloseClientContractUsage(ctx, f.contractId, f.clientId, 0, false); err != nil {
			t.Fatal(err)
		}
		state := f.state(t, ctx)
		if state.outcome != ContractOutcomeSettled || state.open || state.dispute {
			t.Fatalf("the self-pair's zero final did not settle: %+v", state)
		}
		if state.sourceFinal != 0 || state.destinationFinal != 0 {
			t.Fatalf("the receiver's zero final was not completed: %+v", state)
		}
	})
}

// The continuation names each edit's party; a self-pair's ids are equal, so
// the client id alone cannot tell them apart.
func TestContractExpiryReportContinuationsNameTheParty(t *testing.T) {
	client := server.NewId()
	closed := server.NowUtc()
	used := ByteCount(4096)
	final := false
	state := &contractExpiryState{
		contractId:                  server.NewId(),
		sourceId:                    client,
		destinationId:               client,
		sourceCloseTime:             &closed,
		sourceUsedTransferByteCount: &used,
		sourceCheckpoint:            &final,
	}
	reports, err := contractExpiryReportContinuations(state, ContractOutcomeSettled)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].party != ContractPartyDestination || reports[0].clientId != client || reports[0].usedTransferByteCount != used {
		t.Fatalf("the missing destination's edit does not name the destination: %+v", reports)
	}
	none := &contractExpiryState{contractId: server.NewId(), sourceId: client, destinationId: client}
	reports, err = contractExpiryReportContinuations(none, ContractOutcomeSettled)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 2 || reports[0].party != ContractPartySource || reports[1].party != ContractPartyDestination {
		t.Fatalf("the two missing finals do not name one party each: %+v", reports)
	}
}
