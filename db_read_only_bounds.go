package server

// Bounds a read-only operator process's statements and transactions on the
// primary with startup parameters of its own sessions, whatever its role's
// defaults are. A read-only process connects straight to PostgreSQL with the
// maintenance resource (RequirePgReadOnly), where no transaction pooler can
// refuse the parameters or carry them to another client. A settlement v2
// shadow close sets them, so that no read it makes holds a snapshot on Main
// past the bound (incident 2026-11-04: a dump's twelve-hour snapshot stalled
// autovacuum and the task worker).

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/urnetwork/glog"
)

// PgReadOnlyBounds are the bounds SetPgReadOnlyBounds gives every session of a
// read-only process. Zero leaves a setting at its default.
type PgReadOnlyBounds struct {
	// statement_timeout: the longest one statement may run.
	StatementTimeout time.Duration
	// transaction_timeout: the longest one transaction, explicit or the
	// implicit one around a statement, may run.
	TransactionTimeout time.Duration
	// idle_in_transaction_session_timeout: the longest a session may sit idle
	// inside a transaction.
	IdleInTransactionTimeout time.Duration
	// Turns jit off, for a process that runs many short statements with large
	// plans: compiling each plan would cost more than it saves.
	NoJit bool
}

var pgReadOnlyBounds atomic.Pointer[PgReadOnlyBounds]

// SetPgReadOnlyBounds bounds every session of this process once it is read
// only (RequirePgReadOnly); an ordinary process's sessions are unchanged. Pools
// opened earlier are reset.
func SetPgReadOnlyBounds(bounds PgReadOnlyBounds) {
	copied := bounds
	pgReadOnlyBounds.Store(&copied)
	PgReset()
}

// The bounds as startup parameters, in milliseconds, for a read-only process
// that set them.
func configurePgPoolReadOnlyBounds(config *pgxpool.Config) {
	bounds := pgReadOnlyBounds.Load()
	if !pgReadOnly.Load() || bounds == nil {
		return
	}
	set := func(name string, bound time.Duration) {
		if 0 < bound {
			config.ConnConfig.RuntimeParams[name] = fmt.Sprintf("%d", bound.Milliseconds())
			glog.Infof("[db]read-only process: %s = %s\n", name, bound)
		}
	}
	set("statement_timeout", bounds.StatementTimeout)
	set("transaction_timeout", bounds.TransactionTimeout)
	set("idle_in_transaction_session_timeout", bounds.IdleInTransactionTimeout)
	if bounds.NoJit {
		config.ConnConfig.RuntimeParams["jit"] = "off"
		glog.Infof("[db]read-only process: jit = off\n")
	}
}

// PgReadOnly reports whether this process is read only (RequirePgReadOnly), so
// that a cache it would fill on the way, which PostgreSQL would refuse, is
// left as it is: its next ordinary reader fills it.
func PgReadOnly() bool {
	return pgReadOnly.Load()
}
