//go:build sidecar_pending

package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// What a contract bound to a stream counts, by what the pair's resident handed on: all of it where our
// relay carried it all, nothing where it went direct, the relayed part where the direct way came later,
// and never more for a pair than was carried between the two.

// A contract of the network's pair that is bound to a stream at its creation.
func (self *testingRelayedNetwork) onStream(t testing.TB, ctx context.Context) server.Id {
	t.Helper()
	contractId, _, err := self.reserve(WithPairStreamBinding(ctx, self.sourceId, self.destinationId, true), 64*Mib)
	if err != nil {
		t.Fatal(err)
	}
	return contractId
}

// The pair's relay carried byteCount more.
func (self *testingRelayedNetwork) carry(t testing.TB, ctx context.Context, byteCount ByteCount) {
	t.Helper()
	if open, err := AddRelayCarried(ctx, self.sourceId, self.destinationId, byteCount); err != nil || !open {
		t.Fatalf("carried bytes of an open contract aren't counted: %v, %v", open, err)
	}
}

// Both ends report byteCount and end the contract.
func (self *testingRelayedNetwork) end(t testing.TB, ctx context.Context, contractId server.Id, byteCount ByteCount) {
	t.Helper()
	connect.AssertEqual(t, nil, CloseContract(ctx, contractId, self.sourceId, byteCount, false))
	connect.AssertEqual(t, nil, CloseContract(ctx, contractId, self.destinationId, byteCount, false))
}

func TestRelayedStreamContractCountsWhatTheRelayCarried(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingRelayedSettings(t)
		for _, c := range []struct {
			name    string
			carried []ByteCount
			counted ByteCount
		}{
			// more than the contract's own bytes: some went twice
			{name: "relayed all the way", carried: []ByteCount{3000, 2500}, counted: 5000},
			{name: "direct all the way", counted: 0},
			{name: "relayed first and direct after", carried: []ByteCount{2000}, counted: 2000},
		} {
			network := newTestingRelayedNetwork(t, ctx, 1*Gib)
			contractId := network.onStream(t, ctx)
			for _, byteCount := range c.carried {
				network.carry(t, ctx, byteCount)
			}
			network.end(t, ctx, contractId, 5000)
			if counted := testingRelayedJournalTotal(t, ctx, contractId); counted != c.counted {
				t.Errorf("%s: counted %d, want %d", c.name, counted, c.counted)
			}
			// once: the contract is taken, and nothing is kept for a pair without an open one
			connect.AssertEqual(t, takeRelayCarried(ctx, contractId, network.sourceId, network.destinationId, 5000), ByteCount(0))
			open, err := AddRelayCarried(ctx, network.sourceId, network.destinationId, 1000)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, open, false)
			clock := sidecartest.NewFakeClock(server.NowUtc())
			_, err = FlushServiceDebits(ctx, ServiceDebitShard(network.balanceIds[0]), nil, clock)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, testingRelayedBalanceByteCount(ctx, network.balanceIds[0]), 1*Gib-c.counted)
		}
	})
}

// Contracts of one pair that overlap: none counts what was carried before it was created, and
// together they count no more than was carried.
func TestRelayedStreamContractsShareWhatWasCarried(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingRelayedSettings(t)
		network := newTestingRelayedNetwork(t, ctx, 1*Gib)
		first := network.onStream(t, ctx)
		network.carry(t, ctx, 4000)
		second := network.onStream(t, ctx)
		network.carry(t, ctx, 1000)
		third := network.onStream(t, ctx)
		network.end(t, ctx, third, 7000)
		network.end(t, ctx, second, 7000)
		network.end(t, ctx, first, 7000)
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, third), ByteCount(0))
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, second), ByteCount(1000))
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, first), ByteCount(4000))
	})
}

// A contract without a stream counts all of its bytes. What the relay carried of them while the
// pair's next contract had a stream isn't counted again for that one.
func TestRelayedBytesCountOnceOverTheBind(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingRelayedSettings(t)
		network := newTestingRelayedNetwork(t, ctx, 1*Gib)
		plain, _, err := network.reserve(ctx, 64*Mib)
		if err != nil {
			t.Fatal(err)
		}
		bound := network.onStream(t, ctx)
		network.carry(t, ctx, 3000)
		network.end(t, ctx, plain, 3000)
		network.end(t, ctx, bound, 5000)
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, plain), ByteCount(3000))
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, bound), ByteCount(0))
	})
}

// A contract that joins a stream after its creation counts what is carried from then on. With what
// was carried lost, nothing counts.
func TestRelayedStreamContractBoundLaterOrLost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingRelayedSettings(t)
		for _, isLost := range []bool{false, true} {
			network := newTestingRelayedNetwork(t, ctx, 1*Gib)
			contractId, _, err := network.reserve(ctx, 64*Mib)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, nil, SetContractStream(ctx, contractId, server.NewId(), nil))
			network.carry(t, ctx, 2000)
			counted := ByteCount(2000)
			if isLost {
				server.Redis(ctx, func(r server.RedisClient) {
					server.Raise(r.Del(ctx, relayCarriedKeys(network.sourceId, network.destinationId)...).Err())
				})
				counted = 0
			}
			network.end(t, ctx, contractId, 5000)
			connect.AssertEqual(t, testingRelayedJournal(t, ctx, contractId), map[server.Id]ByteCount{network.balanceIds[0]: counted})
			connect.AssertEqual(t, network.held(ctx), []ByteCount{0})
		}
	})
}

// Whether relayed bytes still have a balance to draw on: a Team's credit line is one until it is used
// up, debits that wait count, and balances that aren't read are no answer. An empty balance still gets
// its contract on a stream, whose bytes may all go direct and then cost nothing.
func TestRelayedBalanceHasRoom(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingRelayedSettings(t)
		check := func(name string, network *testingRelayedNetwork, want bool) {
			t.Helper()
			relayedDrawOrderBalances.forget(network.networkId)
			if hasRoom, err := RelayedBalanceHasRoom(ctx, network.networkId); err != nil || hasRoom != want {
				t.Errorf("%s: room %v, %v, want %v", name, hasRoom, err, want)
			}
		}
		use := func(balanceId server.Id, left ByteCount) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET balance_byte_count = $2 WHERE balance_id = $1`, balanceId, left))
			})
		}
		check("no balance", newTestingRelayedNetwork(t, ctx), false)

		network := newTestingRelayedNetwork(t, ctx, 5000)
		check("a balance", network, true)
		contractId := network.onStream(t, ctx)
		network.carry(t, ctx, 5000)
		network.end(t, ctx, contractId, 5000)
		check("a balance whose last debit waits", network, false)
		direct := network.onStream(t, ctx)
		network.end(t, ctx, direct, 5000)
		connect.AssertEqual(t, testingRelayedJournalTotal(t, ctx, direct), ByteCount(0))

		team := newTestingRelayedNetwork(t, ctx, 5000)
		use(team.balanceIds[0], 0)
		credit := string(GrantKindTeamCredit)
		now := server.NowUtc()
		line := testingInsertEscrowDrawBalance(t, ctx, team.networkId, 1*Gib, 0, &credit, now.Add(-time.Hour), now.Add(time.Hour))
		check("a Team on its credit line", team, true)
		use(line, -1)
		check("a Team whose credit line is used up", team, false)

		unread, cancel := context.WithCancel(ctx)
		cancel()
		relayedDrawOrderBalances.forget(network.networkId)
		if _, err := RelayedBalanceHasRoom(unread, network.networkId); err == nil {
			t.Error("balances that weren't read are an answer")
		}
	})
}
