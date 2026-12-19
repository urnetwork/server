// The final readout of the closed Burner and Bot beta is an explicit
// operator release (Q-SB-20, QD-2212). Neither a daily job nor a task
// argument can declare it. Only the retired cohort's account rows expire.
package model

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// A scheduled wake-up. The worker must independently establish every field.
type EarlyAccessReadout struct {
	Program      string    `json:"program"`
	Readout      time.Time `json:"readout"`
	Due          time.Time `json:"due"`
	ConfigDigest string    `json:"config_digest"`
}

// Aggregate evidence only. A stale or revoked task has no completed sweep.
type EarlyAccessRetentionResult struct {
	Completed bool  `json:"completed"`
	Waiting   int64 `json:"waiting_removed"`
	Admitted  int64 `json:"admitted_removed"`
	// Manual is a subset of Admitted.
	Manual int64 `json:"manual_removed"`
}

// A process with the program open, missing or only temporarily off has
// no final readout. A future timestamp cannot record an event yet to occur.
func (self *EarlyAccessConfig) readout(now time.Time) *EarlyAccessReadout {
	program := self.Program(EarlyAccessProgramSidecar)
	if program == nil || program.Program != EarlyAccessProgramSidecar || program.Mode != EarlyAccessModeOff ||
		program.finalReadoutUtc.IsZero() || program.finalReadoutUtc.After(now) || program.Digest() == "" {
		return nil
	}
	return &EarlyAccessReadout{
		Program:      EarlyAccessProgramSidecar,
		Readout:      program.finalReadoutUtc,
		Due:          program.finalReadoutUtc.Add(DefaultEarlyAccessSettings().ReadoutRetention),
		ConfigDigest: program.Digest(),
	}
}

// The deployed, operator-controlled resource must agree with this process.
// A local override, including a testing fixture, cannot authorize deletion.
func CurrentEarlyAccessReadout() *EarlyAccessReadout {
	if earlyAccessConfigOverride.Load() != nil {
		return nil
	}
	now := server.NowUtc()
	active := earlyAccessConfig().readout(now)
	if active == nil {
		return nil
	}
	// A fresh config resolver has no pushed in-process resources.
	resource, err := server.NewResolver(server.MOUNT_TYPE_CONFIG).SimpleResource(EarlyAccessConfigFileName)
	if err != nil {
		return nil
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil
	}
	return verifiedEarlyAccessReadout(active, data, now)
}

// Missing, partially parsed or changed operator data invalidates the wake-up.
func verifiedEarlyAccessReadout(active *EarlyAccessReadout, data []byte, now time.Time) *EarlyAccessReadout {
	config, err := ParseEarlyAccessConfig(data, DefaultEarlyAccessSettings())
	if err != nil || active == nil {
		return nil
	}
	actual := config.readout(now)
	if actual == nil || *actual != *active {
		return nil
	}
	return actual
}

// Called only by the independent retention worker. No caller-supplied clock,
// program state or operator digest can replace the approved release.
func RetireEarlyAccess(ctx context.Context, wake *EarlyAccessReadout) (*EarlyAccessRetentionResult, error) {
	return retireEarlyAccess(ctx, wake, CurrentEarlyAccessReadout, server.NowUtc)
}

// A readout withdrawn after row locks were taken rolls the deletion back.
var errEarlyAccessReadoutChanged = errors.New("early access: final readout is no longer current")

// Recheck after acquiring the join and admission lock in read committed
// isolation. The savepoint lets a concurrently withdrawn release cancel
// the whole deletion without a partial receipt or a committed side effect.
func retireEarlyAccess(ctx context.Context, wake *EarlyAccessReadout, current func() *EarlyAccessReadout, now func() time.Time) (*EarlyAccessRetentionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := &EarlyAccessRetentionResult{}
	if wake == nil || wake.Program != EarlyAccessProgramSidecar || wake.Readout.IsZero() ||
		wake.Due != wake.Readout.Add(DefaultEarlyAccessSettings().ReadoutRetention) || wake.ConfigDigest == "" {
		return result, nil
	}
	due := func() bool {
		approved := current()
		return approved != nil && *approved == *wake && !now().Before(approved.Due)
	}
	if !due() {
		return result, nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		*result = EarlyAccessRetentionResult{}
		lockEarlyAccessProgramInTx(ctx, tx, EarlyAccessProgramSidecar)
		if !due() {
			return
		}
		var removed EarlyAccessRetentionResult
		err := pgx.BeginFunc(ctx, tx, func(cleanup pgx.Tx) error {
			// Both event times must be within the retired cohort. In
			// particular, a later admission retains its earlier request.
			err := cleanup.QueryRow(ctx, `
				WITH removed AS (
					DELETE FROM network_early_access
					WHERE program = $1 AND (
						(state = 'waitlisted' AND request_time <= $2 AND isfinite(request_time))
						OR (state = 'admitted' AND admit_time <= $2 AND isfinite(admit_time)
							AND (
								(admit_path = 'manual' AND request_time IS NULL)
								OR (admit_path IN ('daily_fifo', 'daily_random')
									AND request_time <= $2 AND isfinite(request_time))
							)
						)
					)
					RETURNING state, admit_path
				)
				SELECT count(*) FILTER (WHERE state = 'waitlisted'),
					count(*) FILTER (WHERE state = 'admitted'),
					count(*) FILTER (WHERE admit_path = 'manual')
				FROM removed
			`, EarlyAccessProgramSidecar, wake.Readout).Scan(&removed.Waiting, &removed.Admitted, &removed.Manual)
			if err != nil {
				return err
			}
			if !due() {
				return errEarlyAccessReadoutChanged
			}
			return ctx.Err()
		})
		if errors.Is(err, errEarlyAccessReadoutChanged) {
			return
		}
		server.Raise(err)
		server.Raise(ctx.Err())
		removed.Completed = true
		*result = removed
	}, server.TxReadCommitted)
	if result.Completed {
		earlyAccessWaitingCache.invalidate(EarlyAccessProgramSidecar)
	}
	return result, nil
}
