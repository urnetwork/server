package model

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// A statement of the traffic rollup that does not end is ended after its
// timeout: the run keeps what it read before and fails, and the next run reads
// on from there. A run whose first statement does not end moves no cursor. The
// gauge shows where the rollup stands after each. The statement is held here
// by a lock on the contract table.
func TestOperatorBlockTrafficEndsAStatementAtItsTimeout(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		block := int64(SubnetBlockNumber(server.NowUtc())) - 1
		blockStart := operatorBlockStart(block)
		blockEnd := blockStart.Add(SubnetBlockDuration)
		useOperatorBlockPointsTransition(t, blockStart)
		gib := ByteCount(1024 * 1024 * 1024)
		payer := newOperatorBlockPointsPayer(t, ctx)
		providerNetwork, providerClient := operatorBlockPointsProvider(ctx)
		// one sweep in the block's first statement and one in its second
		firstEnd := blockStart.Add(operatorBlockTrafficTestSettings().ChunkDuration)
		for swept, byteCount := range map[time.Time]ByteCount{firstEnd.Add(-time.Hour): gib, firstEnd.Add(time.Hour): 2 * gib} {
			operatorBlockTrafficContract(t, ctx, payer, providerNetwork, providerClient, ContractOutcomeSettled, swept, &swept, byteCount, nil)
		}
		now := blockEnd.Add(OperatorBlockPointsSettleTime).Add(time.Minute)

		// a run with the contract table locked after its first `readCount`
		// statements
		runLockedAfter := func(readCount int) {
			t.Helper()
			conn := acquireContractLifecycleTestConnection(t, ctx)
			defer conn.Release()
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(ctx)
			lock := func() {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE transfer_contract IN ACCESS EXCLUSIVE MODE`))
			}
			reads := 0
			testingBoundedReadDone = func(string) {
				reads += 1
				if reads == readCount {
					lock()
				}
			}
			defer func() {
				testingBoundedReadDone = nil
			}()
			if readCount == 0 {
				lock()
			}

			settings := operatorBlockTrafficTestSettings()
			settings.StatementTimeout = 2 * time.Second
			// ends a run whose statement has no timeout of its own
			runCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			chunkCount, err := AdvanceOperatorBlockTrafficRollup(runCtx, settings, now)
			if runCtx.Err() != nil {
				t.Fatal("the statement ran on past its timeout")
			}
			if err == nil || chunkCount != readCount {
				t.Fatalf("a run locked after %d statements read %d: %v", readCount, chunkCount, err)
			}
		}
		requireReadThrough := func(readThrough time.Time) {
			t.Helper()
			if got := testutil.ToFloat64(operatorBlockTrafficReadThroughGauge); got != float64(readThrough.Unix()) {
				t.Fatalf("the gauge shows %s, want %s", time.Unix(int64(got), 0).UTC(), readThrough)
			}
		}

		runLockedAfter(0)
		if readThrough := operatorBlockTrafficTestReadThrough(t, ctx, block); readThrough != nil {
			t.Fatalf("a run that read nothing moved the cursor to %s", readThrough)
		}
		requireReadThrough(blockStart)

		runLockedAfter(1)
		if readThrough := operatorBlockTrafficTestReadThrough(t, ctx, block); readThrough == nil || !readThrough.Equal(firstEnd) {
			t.Fatalf("a run that read one statement moved the cursor to %v, want %s", readThrough, firstEnd)
		}
		if got := operatorBlockTrafficTestRows(t, ctx, block); !maps.Equal(got, map[server.Id]ByteCount{providerNetwork: gib}) {
			t.Fatalf("a run that read one statement counted %v bytes, want %d", got, gib)
		}
		requireReadThrough(firstEnd)

		if _, err := AdvanceOperatorBlockTrafficRollup(ctx, operatorBlockTrafficTestSettings(), now); err != nil {
			t.Fatal(err)
		}
		if got := operatorBlockTrafficTestRows(t, ctx, block); !maps.Equal(got, map[server.Id]ByteCount{providerNetwork: 3 * gib}) {
			t.Fatalf("the next run counted %v bytes, want %d", got, 3*gib)
		}
		// the block is read through, and the next one up to the settled time
		requireReadThrough(now.Add(-OperatorBlockPointsSettleTime))
	})
}
