package controller

// The purchases' reuse slots (purchase_reuse_schema.go) in a Gamma purchase's
// recording transaction (gammaPurchaseStart.issue): the unique index keeps one
// open intent per purchase when two copies both looked in their recording
// transactions before either inserted. Needs the test database and pro.yml;
// the helpers are gamma_purchase_reuse_race_db_test.go's.

import (
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The two copies both look in their recording transactions, and find nothing
// open, before either inserts: the first is held after its look, before its
// insert, while the second runs whole. The first's insert then conflicts on
// the purchase's reuse slot (gamma_payment_intent_reusable), after the
// second committed, and the first hands out the second's intent. One intent,
// which the deposit pays once.
func TestGammaPurchaseCopyThatFindsItsSlotTakenHandsOutTheOther(t *testing.T) {
	skipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammareuseslot")
		f.run()
		view, refusal := gammaPurchaseView(clientSession)
		if refusal != nil {
			t.Fatalf("gamma is not selling: %+v", refusal.Error)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var stateLock sync.Mutex
		calls := 0
		gammaIssueBeforeInsert = func() {
			call := func() int {
				stateLock.Lock()
				defer stateLock.Unlock()
				calls += 1
				return calls
			}()
			if call == 1 {
				close(entered)
				<-release
			}
		}
		t.Cleanup(func() {
			gammaIssueBeforeInsert = nil
		})

		firstStart, refusal := gammaStartPurchase(clientSession, view, gammaReuseTestPurchase(t))
		if refusal != nil {
			t.Fatalf("the purchase was refused: %+v", refusal.Error)
		}
		type issued struct {
			result *GammaPaymentIntentResult
			err    error
		}
		first := make(chan issued, 1)
		go func() {
			result, err := gammaReuseTestIssue(clientSession, firstStart)
			first <- issued{result: result, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(time.Minute):
			t.Fatal("the first copy never reached its insert")
		}

		secondStart, refusal := gammaStartPurchase(clientSession, view, gammaReuseTestPurchase(t))
		if refusal != nil {
			t.Fatalf("the purchase was refused: %+v", refusal.Error)
		}
		if secondStart.open != nil {
			t.Fatal("an open purchase existed before either copy recorded")
		}
		second, secondErr := gammaReuseTestIssue(clientSession, secondStart)
		close(release)
		firstIssued := <-first
		if firstIssued.err != nil || secondErr != nil {
			t.Fatalf("a copy failed: %v / %v", firstIssued.err, secondErr)
		}
		firstResult := firstIssued.result
		if firstResult.Error != nil || second.Error != nil {
			t.Fatalf("a copy was refused: %+v / %+v", firstResult.Error, second.Error)
		}
		if firstResult.IntentId != second.IntentId {
			t.Errorf("two copies of one purchase recorded two intents (%s, %s)", firstResult.IntentId, second.IntentId)
		}
		if count := gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, networkId); count != 1 {
			t.Fatalf("two copies of one purchase recorded %d intents, want one", count)
		}
		gammaReuseTestChargedOnce(t, f, clientSession, second)
	})
}
