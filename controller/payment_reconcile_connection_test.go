package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type paymentReconcileConnectionKey struct{}
type paymentReconcileConnectionQuery struct{ acquire, release bool }
type paymentReconcileConnectionState struct {
	mutex                      sync.Mutex
	owner                      *pgx.Conn
	acquisitions, transactions int
	// the acquisitions counted when the run lock was released
	runAcquisitions int
	cancel          context.CancelCauseFunc
}

// Refuse a second acquisition at its entry, before a singleton pool can wait
// on itself. Each run carries its own state, so concurrent webhook fixtures
// remain independent. This guard also covers the existing store/race tests.
type paymentReconcileConnectionTracer struct{ t testing.TB }

func (self *paymentReconcileConnectionTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	if state, ok := ctx.Value(paymentReconcileConnectionKey{}).(*paymentReconcileConnectionState); ok {
		state.mutex.Lock()
		defer state.mutex.Unlock()
		state.acquisitions++
		if state.owner != nil {
			self.t.Error("payment reconciliation reacquired PostgreSQL while retaining its run lock")
			state.cancel(errors.New("synthetic nested payment reconciliation acquisition"))
		}
	}
	return ctx
}

func (*paymentReconcileConnectionTracer) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {
}

func (self *paymentReconcileConnectionTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	state, ok := ctx.Value(paymentReconcileConnectionKey{}).(*paymentReconcileConnectionState)
	if !ok {
		return ctx
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.owner != nil && state.owner != conn {
		self.t.Error("payment reconciliation changed its PostgreSQL session while retaining its run lock")
	}
	if state.owner != nil && strings.HasPrefix(strings.ToLower(data.SQL), "begin") {
		state.transactions++
	}
	if len(data.Args) == 1 && data.Args[0] == paymentReconcileRunLockKey {
		query := paymentReconcileConnectionQuery{
			acquire: strings.Contains(data.SQL, "pg_try_advisory_lock("),
			release: strings.Contains(data.SQL, "pg_advisory_unlock("),
		}
		return context.WithValue(ctx, paymentReconcileConnectionQuery{}, query)
	}
	return ctx
}

func (*paymentReconcileConnectionTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	state, ok := ctx.Value(paymentReconcileConnectionKey{}).(*paymentReconcileConnectionState)
	if !ok || data.Err != nil {
		return
	}
	query, _ := ctx.Value(paymentReconcileConnectionQuery{}).(paymentReconcileConnectionQuery)
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if query.acquire {
		state.owner = conn
	}
	if query.release {
		state.owner = nil
		state.runAcquisitions = state.acquisitions
	}
}

func guardPaymentReconciliationConnections(t testing.TB) func() {
	t.Helper()
	scope, err := server.NewTestPgQueryScope(t.Context(), &paymentReconcileConnectionTracer{t: t})
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
	}
}

// Even a no-credential run writes per-store disposition and a heartbeat. The
// old run held the only connection and tried to acquire another for that first
// audit write. The tracer makes that failure immediate, without a timeout race.
//
// Every store commits once on the run's session, and the heartbeat once: a
// store without credentials its skip, and a store whose leg ran its watermark.
// The x402 leg and the crypto rails' need no credentials, so they run in every
// environment (TAO, Bitcoin and ETH since 2026-11-10); with nothing to check
// they write no event. The x402 leg commits twice: it takes up agents' payments
// without a receipt before it reads its queue.
//
// The compute sweeps follow the run on connections of their own, its lock and
// session released before the first of them, and nothing else does.
func TestPaymentReconciliationUsesOneSessionWithSingletonPools(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		pop := server.Config.PushSimpleResource(server.DefaultPgConfigResourceName, []byte("min_connections: 0\nmax_connections: 1\n"))
		popMaintenance := server.Config.PushSimpleResource(server.MaintenancePgConfigResourceName, []byte("min_connections: 0\nmax_connections: 1\n"))
		server.PgReset()
		defer func() { popMaintenance(); pop(); server.PgReset() }()
		defer disableAllReconcileStores(t)()
		alwaysRun := []string{
			model.SubscriptionMarketX402,
			model.SubscriptionMarketMonero,
			model.SubscriptionMarketZcash,
			model.SubscriptionMarketBittensor,
			model.SubscriptionMarketBitcoin,
			model.SubscriptionMarketEthereum,
		}
		for _, c := range []struct {
			name    string
			skipped []string
			ran     []string
		}{
			{"no store has credentials", model.PaymentReconcileStores, nil},
			{"the legs that need no credentials", []string{
				model.SubscriptionMarketStripe,
				model.SubscriptionMarketApple,
				model.SubscriptionMarketGoogle,
				model.SubscriptionMarketSolana,
			}, alwaysRun},
		} {
			legsRun := 0 < len(c.ran)
			x402ReconcileHasCredentials = func() bool { return legsRun }
			moneroReconcileHasCredentials = func() bool { return legsRun }
			zcashReconcileHasCredentials = func() bool { return legsRun }
			cryptoRailReconcileHasCredentials = func() bool { return legsRun }

			owner := reconcileTestSession(t, t.Context())
			result, err := RunPaymentReconciliation(owner)
			if err != nil || result == nil || result.Errors != 0 || !slices.Equal(result.SkippedStores, c.skipped) {
				t.Fatal(c.name, "single-session reconciliation failed", result, err)
			}
			state := owner.Ctx.Value(paymentReconcileConnectionKey{}).(*paymentReconcileConnectionState)
			state.mutex.Lock()
			acquisitions, transactions, retained := state.runAcquisitions, state.transactions, state.owner != nil
			allAcquisitions := state.acquisitions
			state.mutex.Unlock()
			wantTransactions := len(model.PaymentReconcileStores) + 1
			if legsRun {
				// the x402 leg first takes up the agents' payments whose receipt was lost
				wantTransactions += 1
			}
			if acquisitions != 1 || transactions != wantTransactions || retained {
				t.Fatal(c.name, "run did not reuse and release its single session", acquisitions, transactions, retained)
			}
			sweeps := reconcileTestSession(t, t.Context())
			CryptoComputeLotSweep(sweeps.Ctx)
			X402ComputeLotSweep(sweeps.Ctx)
			sweepState := sweeps.Ctx.Value(paymentReconcileConnectionKey{}).(*paymentReconcileConnectionState)
			sweepState.mutex.Lock()
			sweepAcquisitions := sweepState.acquisitions
			sweepState.mutex.Unlock()
			if allAcquisitions != acquisitions+sweepAcquisitions {
				t.Fatal(c.name, "more than the compute sweeps followed the run", allAcquisitions, acquisitions, sweepAcquisitions)
			}
			events := model.GetPaymentReconciliationEvents(t.Context(), result.RunId)
			if len(events) != len(c.skipped)+1 {
				t.Fatal(c.name, "run acknowledged missing audit commits", len(events))
			}
			for _, store := range c.skipped {
				if countReconcileEvents(events, store, model.PaymentReconcileActionSkippedStore) != 1 {
					t.Fatal(c.name, "a store without credentials left no skip", store)
				}
			}
			if countReconcileEvents(events, model.PaymentReconcileStoreAll, model.PaymentReconcileActionHeartbeat) != 1 {
				t.Fatal(c.name, "run left no heartbeat")
			}
			for _, store := range model.PaymentReconcileStores {
				_, watermarked := model.GetPaymentReconcileWatermark(t.Context(), store)
				if watermarked != slices.Contains(c.ran, store) {
					t.Fatal(c.name, "a store's watermark does not say whether its leg ran", store, watermarked)
				}
			}
		}
	})
}
