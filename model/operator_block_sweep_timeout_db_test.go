package model

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A statement of the traffic rollup that does not end is ended after its
// timeout: the run fails and moves no cursor, and the next run reads the same
// sweeps. The statement is held here by a lock on the contract table.
func TestOperatorBlockTrafficEndsAStatementAtItsTimeout(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		block := int64(SubnetBlockNumber(server.NowUtc())) - 1
		blockStart := operatorBlockStart(block)
		blockEnd := blockStart.Add(SubnetBlockDuration)
		useOperatorBlockPointsTransition(t, blockStart)
		gib := ByteCount(1024 * 1024 * 1024)
		swept := blockStart.Add(24 * time.Hour)
		payer := newOperatorBlockPointsPayer(t, ctx)
		providerNetwork, providerClient := operatorBlockPointsProvider(ctx)
		operatorBlockTrafficContract(t, ctx, payer, providerNetwork, providerClient, ContractOutcomeSettled, swept, &swept, gib, nil)
		now := blockEnd.Add(OperatorBlockPointsSettleTime).Add(time.Minute)

		func() {
			conn := acquireContractLifecycleTestConnection(t, ctx)
			defer conn.Release()
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(ctx)
			server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE transfer_contract IN ACCESS EXCLUSIVE MODE`))

			settings := operatorBlockTrafficTestSettings()
			settings.StatementTimeout = 500 * time.Millisecond
			// ends a run whose statement has no timeout of its own
			runCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			chunkCount, err := AdvanceOperatorBlockTrafficRollup(runCtx, settings, now)
			if runCtx.Err() != nil {
				t.Fatal("the statement ran on past its timeout")
			}
			if err == nil || chunkCount != 0 {
				t.Fatalf("a run whose first statement timed out read %d statements: %v", chunkCount, err)
			}
		}()
		if readThrough := operatorBlockTrafficTestReadThrough(t, ctx, block); readThrough != nil {
			t.Fatalf("the failed run moved the cursor to %s", readThrough)
		}

		if _, err := AdvanceOperatorBlockTrafficRollup(ctx, operatorBlockTrafficTestSettings(), now); err != nil {
			t.Fatal(err)
		}
		if got := operatorBlockTrafficTestRows(t, ctx, block); !maps.Equal(got, map[server.Id]ByteCount{providerNetwork: gib}) {
			t.Fatalf("the next run counted %v bytes, want %d of %s", got, gib, providerNetwork)
		}
	})
}
