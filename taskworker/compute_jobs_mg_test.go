//go:build sidecar_pending

package taskworker

import (
	"context"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// Runs callback on a database with the compute groups' tables, the process's Env over it. start begins the compute jobs
// as the taskworker does and answers the named one's logic; they end before the database does.
func runTestComputeTables(t *testing.T, callback func(tb testing.TB, ctx context.Context, env operator.Env, start func(name string) *work.Job)) {
	t.Helper()
	if !server.SidecarMgC1Linked() || !server.SidecarMgC2Linked() {
		t.Fatal("this binary links no compute tables: build it under sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Metrics: sidecarhost.NewMetrics()}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		coretest.SetGlobalEnv(tb, env)
		ctx, cancel := context.WithTimeout(tb.Context(), 60*time.Second)
		var lifetime sync.WaitGroup
		defer func() {
			cancel()
			lifetime.Wait()
		}()
		callback(tb, ctx, env, func(name string) *work.Job {
			startComputeJobsFromProcess(ctx, &lifetime)
			job := work.RegisteredJob(name)
			if job == nil {
				tb.Fatalf("%s has no logic", name)
			}
			return job
		})
	})
}

// The daily rollup deletes our calls' requests on a provider's account 90 days after they settled or were released. An
// open one stays, as does a served one the provider's balance has not shown, a newer one, and the account with its
// balance.
func TestTheDailyRollupDeletesOldProviderRequests(t *testing.T) {
	runTestComputeTables(t, func(tb testing.TB, ctx context.Context, env operator.Env, start func(name string) *work.Job) {
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		account := model.ComputeUsdcAccountRef{
			Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: "test-usdc-account", UnitId: "test-unit",
		}
		now := time.Now().UTC()
		if err := model.ComputeUsdcObserveBalance(env, ctx, account, model.ComputeUsdcBalance{Units: 1000, ReadTime: now}, nil); err != nil {
			tb.Fatal(err)
		}
		old, recent := now.AddDate(0, 0, -91), now.AddDate(0, 0, -89)
		const held, served, released = 1, 2, 3
		type request struct {
			name      string
			state     int16
			settled   *time.Time
			reflected *time.Time
			kept      bool
		}
		requests := []request{
			{name: "released", state: released, settled: &old},
			{name: "served", state: served, settled: &old, reflected: &old},
			{name: "open", state: held, kept: true},
			{name: "unreflected", state: served, settled: &old, kept: true},
			{name: "recent", state: released, settled: &recent, kept: true},
		}
		requestIds := map[string]operator.Id{}
		for _, request := range requests {
			requestId := sidecar.NewId()
			requestIds[request.name] = requestId
			var scope, billed *string
			if request.state == served {
				scope, billed = &request.name, &request.name
			}
			if err := db.Tx(ctx, func(tx operator.DbTx) error {
				_, err := tx.Exec(ctx, `
					INSERT INTO compute_usdc_request (request_id, provider, account_id, unit_id, held_units, state, billing_scope,
						provider_request_id, reserve_time, settle_time, reflected_time)
					VALUES ($1, $2, $3, $4, 8, $5, $6, $7, $8, $9, $10)
				`, requestId, account.Provider, account.AccountId, account.UnitId, request.state, scope, billed, old, request.settled, request.reflected)
				return err
			}); err != nil {
				tb.Fatalf("%s: %v", request.name, err)
			}
		}

		if _, err := start(work.ComputeJobRollupDay).Run(ctx, nil); err != nil {
			tb.Fatal(err)
		}
		count := func(query string, args ...any) int {
			counted := 0
			if err := db.Db(ctx, func(conn operator.DbConn) error {
				result, err := conn.Query(ctx, query, args...)
				if err != nil {
					return err
				}
				defer result.Close()
				for result.Next() {
					if err := result.Scan(&counted); err != nil {
						return err
					}
				}
				return result.Err()
			}); err != nil {
				tb.Fatal(err)
			}
			return counted
		}
		for _, request := range requests {
			if kept := count(`SELECT count(*)::int FROM compute_usdc_request WHERE request_id = $1`, requestIds[request.name]) == 1; kept != request.kept {
				tb.Errorf("the %s request is kept: %t, want %t", request.name, kept, request.kept)
			}
		}
		if count(`SELECT count(*)::int FROM compute_usdc_account WHERE account_id = $1`, account.AccountId) != 1 {
			tb.Error("the account went with its requests")
		}
	})
}
