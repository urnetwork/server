//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// PAY-1: the ledger's database fails over in the middle of a charge's write, and the charge is stored once whatever is
// sent again.

package sidecare2e

import (
	"context"
	"errors"
	"sync"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
)

// Holds the network's ledger fence, runs launch, and answers once count sessions wait on the fence.
func holdUserPayFence(ctx context.Context, tx operator.DbTx, env operator.Env, networkId sidecar.Id, count int, launch func()) error {
	if err := computemodel.ComputeFenceInTx(env, ctx, tx, networkId); err != nil {
		return err
	}
	launch()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		rows, err := tx.Query(ctx, `
			SELECT count(DISTINCT waiter.pid)
			FROM pg_locks AS holder
			JOIN pg_locks AS waiter
			  ON (waiter.locktype, waiter.database, waiter.classid, waiter.objid, waiter.objsubid)
			   = (holder.locktype, holder.database, holder.classid, holder.objid, holder.objsubid)
			WHERE holder.pid = pg_backend_pid() AND holder.locktype = 'advisory'
			  AND holder.granted AND NOT waiter.granted
		`)
		if err != nil {
			return err
		}
		var waiting int
		if rows.Next() {
			err = rows.Scan(&waiting)
		}
		rows.Close()
		if err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if waiting == count {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// Drops every database session while write waits inside its transaction, as a failover does, then sends the same report
// until it is answered and once more. write answers whether it stored the charge: exactly one of them does.
func writeUserPayAcrossFailover(ctx context.Context, world *computeLedgerStripeFixture, networkId sidecar.Id, write func(context.Context) (bool, error)) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var written bool
	var writeErr error
	cut := false
	restart := sidecart3.NewPostgresRestart(nil)
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		if err := holdUserPayFence(ctx, tx, world.env, networkId, 1, func() {
			group.Go(func() { written, writeErr = write(ctx) })
		}); err != nil {
			return err
		}
		if err := restart.Disrupt(ctx); err != nil {
			return err
		}
		cut = true
		return errors.New("the failover ended this session")
	}, operator.DbIsolationReadCommitted, operator.DbRetryNone)
	if !cut {
		cancel()
	}
	group.Wait()
	if !cut {
		t.Fatalf("fail the database over during a settlement: %v", err)
	}
	count := 0
	if writeErr == nil && written {
		count++
	}
	// the host reports until it is answered, since each session the failover took fails the report that meets it, and
	// then as a late repeat
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for answered := 0; answered < 2; {
		written, err := write(ctx)
		if err != nil {
			if server.IsDependencyUnavailable(err) {
				select {
				case <-tick.C:
					continue
				case <-ctx.Done():
				}
			}
			t.Fatalf("report the charge after the failover (first answer %v): %v", writeErr, err)
		}
		answered++
		if written {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the charge was stored %d times across a database failover, first answer %t, %v", count, written, writeErr)
	}
	t.Logf("the database failed over during the settlement: first answer %t, %v", written, writeErr)
}
