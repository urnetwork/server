//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the harness leaves of a plan it takes back (worldEndPlanBalancesInTx), and the Redis key a payer's overdue
// contracts leave for the close to read (defaultCaseRedisFamilies): both met by a case only when its devices' own
// traffic falls just so.

package sidecare2e

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// A plan is taken back while a debit of its balance waits in the journal, as one does whenever a usage batch lands just
// before. The network is on Community at once, its later use finds no balance, and the debit that waited is applied to
// the balance it was made on, once.
func TestE2eWorldTakesBackAPlanWithADebitWaiting(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const waitingByteCount, lateByteCount = 4096, 512
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "plan"+networkId.String(), server.NewId())
		use := func(byteCount int64) {
			t.Helper()
			applied, err := model.ApplyUsageBatch(ctx, &sidecar.UsageBatch{
				BatchId: connect.NewId(), Producer: sidecar.QuotaProducerEvs, WindowStart: server.NowUtc().Add(-time.Minute),
				Events: []*sidecar.UsageEvent{{NetworkId: connect.Id(networkId), Meter: sidecar.QuotaMeterEvs, TransferByteCount: byteCount}},
			}, nil, server.NowUtc().Add(time.Second))
			if err != nil || !applied {
				t.Fatalf("journal a use of %d bytes: %t, %v", byteCount, applied, err)
			}
		}
		requireDebits := func(when string, waiting map[string]int64, applied map[string]int64) {
			t.Helper()
			journaled, err := worldJournaledServiceDebits(ctx, networkId)
			if err != nil {
				t.Fatal(err)
			}
			used, err := worldAppliedServiceUsage(ctx, networkId)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(journaled, waiting) || !maps.Equal(used, applied) {
				t.Fatalf("%s %v wait and %v are applied, want %v and %v", when, journaled, used, waiting, applied)
			}
		}
		owed := map[string]int64{sidecar.QuotaMeterEvs: waitingByteCount}

		if err := worldNameHostedStore(ctx, networkId, true); err != nil {
			t.Fatal(err)
		}
		use(waitingByteCount)
		requireDebits("on the plan", owed, map[string]int64{})
		if err := worldNameHostedStore(ctx, networkId, false); err != nil {
			t.Fatalf("take back a plan whose balance owes a debit: %v", err)
		}
		if tier := model.NetworkTierOfFresh(ctx, networkId); tier != model.NetworkTierFree {
			t.Fatalf("without its plan the network is on %s", tier)
		}
		if ledger, err := worldNetworkLedger(ctx, networkId); err != nil || ledger.StartBalanceByteCount != 0 || ledger.BalanceByteCount != 0 {
			t.Fatalf("without its plan the network holds %+v, %v", ledger, err)
		}
		use(lateByteCount)
		requireDebits("after the plan", owed, map[string]int64{})
		for range 2 {
			if err := worldFlushServiceDebits(ctx); err != nil {
				t.Fatalf("apply the debit of the plan that went: %v", err)
			}
			requireDebits("after a flush", map[string]int64{}, owed)
		}
		var debited int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT SUM(start_balance_byte_count - balance_byte_count)::bigint FROM transfer_balance WHERE network_id = $1
			`, networkId).Scan(&debited))
		})
		if debited != waitingByteCount {
			t.Fatalf("the plan's balance fell by %d bytes for a debit of %d", debited, waitingByteCount)
		}
	})
}

// A network whose overdue contracts hold its data asks for their close, at most once in two minutes, by a key of its own
// in Redis. The close knows that key.
func TestE2eCaseRedisFamiliesNameAPayersOverdueClose(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		before, err := sidecart3.RedisKeyNames(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !model.RequestPayerDueContractClose(ctx, server.NewId()) {
			t.Fatal("the first request of a network was held back")
		}
		after, err := sidecart3.RedisKeyNames(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		asked := slices.DeleteFunc(after, func(key string) bool { return slices.Contains(before, key) })
		if len(asked) == 0 {
			t.Fatal("the request left no key in Redis")
		}
		families := defaultCaseRedisFamilies()
		for _, key := range asked {
			if !slices.ContainsFunc(families, func(family *sidecartest.CaseRedisFamily) bool { return family.Pattern.MatchString(key) }) {
				t.Errorf("the close knows no family of %s", key)
			}
		}
	})
}
