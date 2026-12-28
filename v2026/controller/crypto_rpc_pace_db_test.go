package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The chain leg's place in the database: a run the source stops after two
// reads leaves it, the next run (another process: nothing is kept in memory)
// goes on from it, and the run that has read all of them ends it. Every open
// intent is read within three runs of two.
func TestSolanaChainLegGoesOnFromItsStoredPlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "solanachainplace")
		now := server.NowUtc()
		references := []string{}
		for i := range 5 {
			reference := solanaSyntheticReference(fmt.Sprintf("stored-place-%d", i))
			references = append(references, reference)
			connect.AssertEqual(t, model.CreateSolanaPaymentIntent(reference, 5.0, model.SolanaPlanMonthly, clientSession), nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE solana_payment_intent
					SET created_at = $2, expires_at = $3
					WHERE payment_reference = $1
				`, reference, now.Add(-time.Duration(20+i)*time.Minute), now.Add(time.Hour)))
			})
		}

		// the leg's seams, its reads and its event as on Main
		listOpen := solanaChainOpenReferences
		checkpointOf := solanaChainLegCheckpointOf
		addEvent := addPaymentReconciliationEvent
		newSolanaChainLegTest(t)
		solanaChainOpenReferences = listOpen
		solanaChainLegCheckpointOf = checkpointOf
		addPaymentReconciliationEvent = addEvent

		runOnce := func(allowance int) []string {
			rpc := &pacedTestSolanaRpc{perSecond: 1 << 20, allowance: allowance}
			solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
			run := solanaChainLegTestRun(false)
			run.clientSession.Ctx = ctx
			run.now = now
			reconcileSolanaChainReferences(run)
			return rpc.read
		}
		connect.AssertEqual(t, runOnce(2), references[0:2])
		connect.AssertEqual(t, runOnce(2), references[2:4])
		connect.AssertEqual(t, runOnce(2), []string{references[4], references[0]})
		connect.AssertEqual(t, runOnce(0), []string{references[1], references[2], references[3], references[4], references[0]})
		_, ok := model.GetPaymentReconcileCheckpointInConn(nil, ctx, model.SubscriptionMarketSolana, solanaChainLegName)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, runOnce(0), references)
	})
}
