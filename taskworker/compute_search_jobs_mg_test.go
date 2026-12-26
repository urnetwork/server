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
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// The compute jobs as the taskworker starts them, with nothing installed by the test, run web search's three jobs: a
// search's row whose minute is 73 hours old is gone after the purge's run and one of an hour ago stands, and the
// recovery holds a source for web search. Before, each run failed as not installed and the old row stayed.
func TestTheTaskworkerRunsWebSearchsJobs(t *testing.T) {
	if !server.SidecarMgC1Linked() || !server.SidecarMgC2Linked() {
		t.Fatal("this binary links no compute tables: build it under sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil)}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		coretest.SetGlobalEnv(tb, env)
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(tb.Context(), 60*time.Second)
		var lifetime sync.WaitGroup
		defer func() {
			cancel()
			lifetime.Wait()
		}()
		// released searches, which cost nothing, so no account stands behind them
		now := time.Now().UTC()
		search := func(startTime time.Time) server.Id {
			tb.Helper()
			opKey := server.NewId()
			if err := db.Tx(ctx, func(tx operator.DbTx) error {
				_, err := tx.Exec(ctx, `
					INSERT INTO compute_op (op_key, network_id, shard, state, kind, subject_ref, sidecar_id, provider,
						hold_nano_usd, reserve_nano_usd, start_time, projection_dropped)
					VALUES ($1, $2, 0, $3, $4, $5, $6, 0, 0, 0, $7, true)
				`, opKey, server.NewId(), int16(model.ComputeOpStateVoid), int16(model.ComputeChargeKindWebSearch), server.NewId(), server.NewId(), startTime)
				return err
			}); err != nil {
				tb.Fatal(err)
			}
			return opKey
		}
		old, recent := search(now.Add(-73*time.Hour)), search(now.Add(-time.Hour))

		startComputeJobsFromProcess(ctx, &lifetime)
		for _, name := range []string{work.ComputeJobSearchTickets, work.ComputeJobSearchPurge, work.ComputeJobSearchOutcomes} {
			job := work.RegisteredJob(name)
			if job == nil {
				tb.Fatalf("%s has no logic", name)
			}
			if _, err := job.Run(ctx, nil); err != nil {
				tb.Fatalf("%s: %v", name, err)
			}
		}
		stands := func(opKey server.Id) bool {
			tb.Helper()
			var count int
			if err := db.Db(ctx, func(conn operator.DbConn) error {
				rows, err := conn.Query(ctx, `SELECT count(*) FROM compute_op WHERE op_key = $1`, opKey)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					if err := rows.Scan(&count); err != nil {
						return err
					}
				}
				return rows.Err()
			}); err != nil {
				tb.Fatal(err)
			}
			return count != 0
		}
		if stands(old) || !stands(recent) {
			tb.Fatalf("after the purge the search of 73 hours ago stands %t, and the one of an hour ago %t", stands(old), stands(recent))
		}
		registered := func() (found bool) {
			defer func() { found = recover() != nil }()
			sidecarcontroller.RegisterComputeRecoverSource(model.ComputeChargeKindWebSearch, nil)
			return false
		}
		if !registered() {
			tb.Fatal("the recovery holds no source for web search")
		}
	})
}
