package controller_test

// A Gamma purchase whose transaction's COMMIT result is lost: the connection
// drops during COMMIT, or its reply times out, so the database may have
// committed the purchase or not. Its request was answered start_failed even
// when the purchase committed (with a key, a server error: the refusal could
// not be recorded over the purchase that the key's record holds), and the
// user, told that nothing was bought, bought again. Now whether it committed
// is read, and answered: the purchase when it committed, the answer of before
// when it did not, and that the outcome is unknown when it cannot be read.
//
// The fault is the driver's: a tracer on the fixture's pools
// (server.NewTestPgQueryScope) loses the reply of one real COMMIT, after the
// database committed or before the COMMIT reached it, as the database layer's
// own tests lose a commit reply. Nothing waits on time.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// Carries the fault the statements of a request meet (moneyTestLostCommit).
type moneyTestLostCommitKey struct{}

// Carries a statement's SQL from its start to its end, for the tracer.
type moneyTestLostCommitSqlKey struct{}

// The reply of a COMMIT lost on the way: a dropped connection.
var errMoneyTestCommitReplyLost = &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}

// A statement of a request after its COMMIT reply was lost, while the
// database is out of reach.
var errMoneyTestDatabaseUnreachable = errors.New("synthetic: the database is out of reach")

// One lost COMMIT reply, for the requests whose context carries it: the
// COMMIT of the transaction whose statement matched mark (one row, on the
// transaction's connection) loses its reply, once. With committed, the
// database commits and the reply is lost on its way back; without, the
// COMMIT is lost on its way there, and the transaction rolls back. With
// unreachable, every later statement of the requests fails too, but the
// transaction's own rollback, so nothing can read whether it committed.
type moneyTestLostCommit struct {
	mark        string
	committed   bool
	unreachable bool

	stateLock sync.Mutex
	marked    *pgx.Conn
	lost      bool
}

// Returns ctx whose requests meet fault.
func moneyTestLostCommitContext(ctx context.Context, fault *moneyTestLostCommit) context.Context {
	return context.WithValue(ctx, moneyTestLostCommitKey{}, fault)
}

func (self *moneyTestLostCommit) wasLost() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.lost
}

// The error a statement meets as it starts, nil for none.
func (self *moneyTestLostCommit) start(conn *pgx.Conn, sql string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lost {
		// the pool's ping is the pool's, not the request's
		if self.unreachable && sql != "rollback" && sql != "-- ping" {
			return errMoneyTestDatabaseUnreachable
		}
		return nil
	}
	if sql == "commit" && conn == self.marked && !self.committed {
		self.lost = true
		return errMoneyTestCommitReplyLost
	}
	return nil
}

// The error a statement meets as it ends, nil for none.
func (self *moneyTestLostCommit) end(conn *pgx.Conn, sql string, data pgx.TraceQueryEndData) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.lost || data.Err != nil {
		return nil
	}
	if strings.Contains(sql, self.mark) && data.CommandTag.RowsAffected() == 1 {
		self.marked = conn
		return nil
	}
	if sql == "commit" && conn == self.marked && self.committed {
		self.lost = true
		return errMoneyTestCommitReplyLost
	}
	return nil
}

// The tracer of the fixture's pools: it gives a statement the fault its
// context carries, and passes every other statement. A fault is raised as
// the driver's caller sees a failed round trip.
type moneyTestLostCommitTracer struct{}

func (self *moneyTestLostCommitTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	fault, ok := ctx.Value(moneyTestLostCommitKey{}).(*moneyTestLostCommit)
	if !ok {
		return ctx
	}
	if err := fault.start(conn, data.SQL); err != nil {
		panic(err)
	}
	return context.WithValue(ctx, moneyTestLostCommitSqlKey{}, data.SQL)
}

func (self *moneyTestLostCommitTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	fault, ok := ctx.Value(moneyTestLostCommitKey{}).(*moneyTestLostCommit)
	if !ok {
		return
	}
	sql, _ := ctx.Value(moneyTestLostCommitSqlKey{}).(string)
	if err := fault.end(conn, sql, data); err != nil {
		panic(err)
	}
}

// Puts the tracer on the fixture's pools until the returned function runs,
// which the test defers in its environment's callback.
func moneyTestLostCommitScope(t testing.TB, ctx context.Context) (closeScope func()) {
	t.Helper()
	scope, err := server.NewTestPgQueryScope(ctx, &moneyTestLostCommitTracer{})
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
	}
}

// The ids of the network's Gamma purchases.
func moneyTestGammaPurchaseIds(t testing.TB, ctx context.Context, networkId server.Id) []string {
	t.Helper()
	intentIds := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT intent_id FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase' ORDER BY intent_id`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var intentId server.Id
				server.Raise(result.Scan(&intentId))
				intentIds = append(intentIds, intentId.String())
			}
		})
	})
	return intentIds
}

// The keys of a request, by case: a key, and none.
func moneyTestLostCommitKeys() []string {
	return []string{server.NewId().String(), ""}
}

// The root cause: a code purchase whose COMMIT reply was lost after the
// database committed it was answered start_failed (with a key, a server
// error), and the user who tried again bought a second code. It is answered
// the purchase, and a repeat of its key gets the same answer from the key's
// record. With a key and without.
func TestGammaCodeIntentWhoseCommitReplyIsLostAfterItCommittedAnswersThePurchase(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		gamma.Run()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		for _, key := range moneyTestLostCommitKeys() {
			f := newMoneyRouteFixture(t, ctx)
			fault := &moneyTestLostCommit{mark: "INSERT INTO gamma_payment_intent", committed: true}
			lostW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gamma/intent", f.bearer(), key, body)
			if !fault.wasLost() {
				t.Fatalf("key %q: no commit reply was lost", key)
			}
			if lostW.Code != http.StatusOK {
				t.Fatalf("key %q: a purchase that committed was answered %d %s", key, lostW.Code, lostW.Body.String())
			}
			lost := moneyTestAnswer[moneyTestGammaIntent](t, "the purchase whose commit reply was lost", lostW)
			intentIds := moneyTestGammaPurchaseIds(t, ctx, f.networkId)
			if lost.Error != nil || len(intentIds) != 1 || lost.IntentId != intentIds[0] {
				t.Fatalf("key %q: a purchase that committed (%v) was answered %s", key, intentIds, lostW.Body.String())
			}
			if key != "" {
				repeatW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
				if repeatW.Code != http.StatusOK || repeatW.Body.String() != lostW.Body.String() {
					t.Errorf("key %q: its repeat was answered %d %s, not the purchase %s", key, repeatW.Code, repeatW.Body.String(), lostW.Body.String())
				}
				if count := len(moneyTestGammaPurchaseIds(t, ctx, f.networkId)); count != 1 {
					t.Errorf("key %q: the purchase and its repeat made %d purchases, want one", key, count)
				}
			}
		}
	})
}

// A code purchase whose COMMIT was lost before it reached the database
// committed nothing, and is answered as before: start_failed, which a key
// records for its repeats. Nothing was bought. With a key and without.
func TestGammaCodeIntentWhoseCommitIsLostBeforeItCommittedAnswersStartFailed(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		gamma.Run()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		for _, key := range moneyTestLostCommitKeys() {
			f := newMoneyRouteFixture(t, ctx)
			fault := &moneyTestLostCommit{mark: "INSERT INTO gamma_payment_intent", committed: false}
			lostW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gamma/intent", f.bearer(), key, body)
			if !fault.wasLost() {
				t.Fatalf("key %q: no commit was lost", key)
			}
			lost := moneyTestAnswer[moneyTestGammaIntent](t, "the purchase whose commit was lost", lostW)
			if lost.Error == nil || lost.Error.Code != controller.PurchaseErrorCodeStartFailed || lost.IntentId != "" {
				t.Fatalf("key %q: a purchase that committed nothing was answered %s, not start_failed", key, lostW.Body.String())
			}
			if intentIds := moneyTestGammaPurchaseIds(t, ctx, f.networkId); len(intentIds) != 0 {
				t.Fatalf("key %q: a purchase whose commit was lost made %v", key, intentIds)
			}
			if key != "" {
				repeatW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
				if repeatW.Code != http.StatusOK || repeatW.Body.String() != lostW.Body.String() {
					t.Errorf("key %q: its repeat was answered %d %s, not %s", key, repeatW.Code, repeatW.Body.String(), lostW.Body.String())
				}
			}
		}
	})
}

// A code purchase whose COMMIT reply was lost after it committed, with the
// database then out of reach, so that nothing tells whether it committed, is
// answered that its outcome is unknown: 409 idempotency_outcome_unknown, the
// record's own answer to an operation that may have completed, which the
// clients report as failed and possibly made. Before, it was answered
// start_failed (with a key, a server error). Once the database is back, a
// repeat of its key gets the purchase from the key's record. With a key and
// without.
func TestGammaCodeIntentWhoseCommitOutcomeCannotBeReadAnswersOutcomeUnknown(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		gamma.Run()
		body := map[string]any{"item_id": controller.StripeItemData1Tib, "delivery": model.CryptoDeliveryCode}

		for _, key := range moneyTestLostCommitKeys() {
			f := newMoneyRouteFixture(t, ctx)
			fault := &moneyTestLostCommit{mark: "INSERT INTO gamma_payment_intent", committed: true, unreachable: true}
			lostW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gamma/intent", f.bearer(), key, body)
			if !fault.wasLost() {
				t.Fatalf("key %q: no commit reply was lost", key)
			}
			var refusal struct {
				Code string `json:"code"`
			}
			if lostW.Code != http.StatusConflict || json.Unmarshal(lostW.Body.Bytes(), &refusal) != nil || refusal.Code != "idempotency_outcome_unknown" {
				t.Fatalf("key %q: a purchase whose outcome could not be read was answered %d %s, not outcome unknown", key, lostW.Code, lostW.Body.String())
			}
			intentIds := moneyTestGammaPurchaseIds(t, ctx, f.networkId)
			if len(intentIds) != 1 {
				t.Fatalf("key %q: the purchase that committed made %v", key, intentIds)
			}
			if key != "" {
				repeatW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
				repeat := moneyTestAnswer[moneyTestGammaIntent](t, "the repeat", repeatW)
				if repeat.Error != nil || repeat.IntentId != intentIds[0] {
					t.Errorf("key %q: its repeat was answered %s, not the purchase %s", key, repeatW.Body.String(), intentIds[0])
				}
				if count := len(moneyTestGammaPurchaseIds(t, ctx, f.networkId)); count != 1 {
					t.Errorf("key %q: the purchase and its repeat made %d purchases, want one", key, count)
				}
			}
		}
	})
}

// A purchase for the account is handed its open intent again with a new
// status token, in a transaction of its own. Its COMMIT reply lost after the
// database committed it was answered a server error; it is answered the
// open purchase, whose new token reads its status, and a repeat of its key
// gets the same answer.
func TestGammaAccountIntentHandedOutAgainWhoseCommitReplyIsLostAnswersThePurchase(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		gamma.Run()
		f := newMoneyRouteFixture(t, ctx)
		body := map[string]any{"item_id": controller.StripeItemData1Tib}

		first := moneyTestAnswer[moneyTestGammaIntent](t, "the account purchase", f.post(ctx, "/pay/gamma/intent", f.bearer(), server.NewId().String(), body))
		if first.Error != nil {
			t.Fatalf("the account purchase was refused: %+v", first.Error)
		}
		// a second operation is handed the open purchase again
		key := server.NewId().String()
		fault := &moneyTestLostCommit{mark: "SET extra_status_token_hashes = array_append", committed: true}
		againW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gamma/intent", f.bearer(), key, body)
		if !fault.wasLost() {
			t.Fatal("no commit reply was lost")
		}
		if againW.Code != http.StatusOK {
			t.Fatalf("an open purchase handed out again that committed was answered %d %s", againW.Code, againW.Body.String())
		}
		again := moneyTestAnswer[moneyTestGammaIntent](t, "the open purchase handed out again", againW)
		if again.Error != nil || again.IntentId != first.IntentId || again.StatusToken == "" || again.StatusToken == first.StatusToken {
			t.Fatalf("the open purchase %s handed out again was answered %s", first.IntentId, againW.Body.String())
		}
		statusW := f.post(ctx, "/pay/gamma/status", "", "", map[string]any{"intent_id": again.IntentId, "status_token": again.StatusToken})
		var status struct {
			Status string `json:"status"`
		}
		if statusW.Code != http.StatusOK || json.Unmarshal(statusW.Body.Bytes(), &status) != nil || status.Status == "" || status.Status == "unknown" {
			t.Errorf("the new status token read %d %s", statusW.Code, statusW.Body.String())
		}
		repeatW := f.post(ctx, "/pay/gamma/intent", f.bearer(), key, body)
		if repeatW.Code != http.StatusOK || repeatW.Body.String() != againW.Body.String() {
			t.Errorf("its repeat was answered %d %s, not %s", repeatW.Code, repeatW.Body.String(), againW.Body.String())
		}
		if intentIds := moneyTestGammaPurchaseIds(t, ctx, f.networkId); len(intentIds) != 1 {
			t.Fatalf("an account purchase and its second operation made %v, want one", intentIds)
		}
	})
}

type moneyTestGiftGammaIntent struct {
	IntentId string          `json:"intent_id"`
	OrderId  string          `json:"order_id"`
	Error    *moneyTestError `json:"error"`
}

// A gift order paid with Gamma records its purchase in the same function as
// POST /pay/gamma/intent: the intent and the order's link, in one
// transaction. Its COMMIT reply lost after the database committed it was
// answered start_failed; it is answered the order, and a repeat of its key
// gets the same answer.
func TestGiftGammaIntentWhoseCommitReplyIsLostAnswersTheOrder(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer moneyTestLostCommitScope(t, ctx)()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		key := server.NewId().String()
		body := map[string]any{
			"quantity":  2,
			"delivery":  model.GiftDeliveryMe,
			"email":     "buyer@synthetic.example",
			"message":   "Synthetic gift.",
			"signature": "Sam",
		}

		fault := &moneyTestLostCommit{mark: "INSERT INTO gamma_payment_intent", committed: true}
		lostW := f.post(moneyTestLostCommitContext(ctx, fault), "/pay/gift/gamma-intent", f.bearer(), key, body)
		if !fault.wasLost() {
			t.Fatal("no commit reply was lost")
		}
		lost := moneyTestAnswer[moneyTestGiftGammaIntent](t, "the gift order whose commit reply was lost", lostW)
		if lost.Error != nil || lost.OrderId == "" || lost.IntentId == "" {
			t.Fatalf("a gift order whose purchase committed was answered %s", lostW.Body.String())
		}
		if count := moneyTestCount(t, ctx, `SELECT COUNT(*) FROM gift_order WHERE gamma_intent_id::text = $1 AND gift_order_id::text = $2`, lost.IntentId, lost.OrderId); count != 1 {
			t.Fatalf("the answer's order %s is not paid by its intent %s", lost.OrderId, lost.IntentId)
		}
		repeatW := f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), key, body)
		if repeatW.Code != http.StatusOK || repeatW.Body.String() != lostW.Body.String() {
			t.Errorf("its repeat was answered %d %s, not %s", repeatW.Code, repeatW.Body.String(), lostW.Body.String())
		}
	})
}
