// Business ownership and its transaction share one direct PostgreSQL session.
// Admission waits outside a transaction; a disconnected owner cannot leave a
// still-running transaction on another backend. Every conflicting writer must
// use the same canonical resource domain and identity before taking row locks.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const PgOwnershipAdmissionTimeout = 5 * time.Second
const pgOwnershipPollPeriod = 25 * time.Millisecond
const pgOwnershipQueryLimit = 64

// Comparable opaque keys use the two-integer PostgreSQL advisory namespace.
// Hash collisions conservatively serialize additional resources. They never
// allow two writers of the same canonical identity to enter together.
type PgOwnershipKey struct {
	first  int32
	second int32
}

// The domain names the actual shared resource, independently of the calling
// target or service. For example, all account-balance writers use the domain
// "account_balance" and the row's network id, including paid/provided writers.
func NewPgOwnershipKey(domain string, id Id) PgOwnershipKey {
	if domain == "" || strings.ContainsRune(domain, '\x00') || id == (Id{}) {
		panic(errors.New("invalid database ownership identity"))
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte("urnetwork:business-owner:v1\x00"))
	_, _ = hash.Write([]byte(domain))
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write(id[:])
	sum := hash.Sum(nil)
	return PgOwnershipKey{first: int32(binary.BigEndian.Uint32(sum[:4])), second: int32(binary.BigEndian.Uint32(sum[4:8]))}
}

type PgOwnershipEventKind uint8

const (
	PgOwnershipWaiting PgOwnershipEventKind = iota
	PgOwnershipAdmitted
	PgOwnershipReleased
	PgOwnershipRefused
	PgOwnershipUncertain
)

// Optional per-call observation carries opaque keys and the actual backend.
// Observers must bound their own work. Released follows actual cleanup; another
// session may have admitted before its callback runs, so event intervals alone
// cannot establish global exclusion. Unknown cleanup emits Uncertain instead.
type PgOwnershipEvent struct {
	Kind              PgOwnershipEventKind
	BackendPid        uint32
	Keys              []PgOwnershipKey
	TransactionScoped bool
}

type PgOwnershipObservation struct {
	Observe func(PgOwnershipEvent)
}

// The test observer follows the real entry point through model/task adapters.
// Production contexts carry no hook. It may hold admission to force a causal
// schedule; the caller remains responsible for a finite context and release.
type pgOwnershipObservationKey struct{}

func Testing_WithPgOwnershipObservation(ctx context.Context, observe func(PgOwnershipEvent)) context.Context {
	return context.WithValue(ctx, pgOwnershipObservationKey{}, &PgOwnershipObservation{Observe: observe})
}

// This option is private: only ownership admission can donate a connection to
// the ordinary transaction engine. Its sole caller owns all lifecycle fields.
type pgOwnedConnection struct {
	conn        PgConn
	keys        []PgOwnershipKey
	observation *PgOwnershipObservation
	backendPid  uint32
	admitted    bool
	entered     bool
	released    bool
	discard     bool
	// A retained caller owns the connection and supplies exact-scope cleanup.
	// Ordinary OwnedTx leaves this nil and retains its existing pool lifecycle.
	releaseScope func(context.Context) error
}

// Admit the complete key set before BEGIN, then reuse the normal transaction
// wrapper, commit observations, detached cleanup and post-commit publications.
// No callback/commit/connection error reruns this transaction. A known busy
// admission releases its partial keys before waiting; it has executed no
// business transaction. Key-count work is proportional to the complete set,
// with bounded SQL chunks and a finite admission context, never a fallback.
func OwnedTx(ctx context.Context, keys []PgOwnershipKey, callback func(PgTx), options ...any) {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	ownedTxWithResource(ctx, keys, requirePgOwnershipResource(), AcquireMaintenanceDbConn, callback, options...)
}

// Probe once on the same direct maintenance route. False means a known busy
// key set whose partial locks and checkout have already been released. Every
// route, acquisition, protocol, callback or commit failure still propagates.
func TryOwnedTx(ctx context.Context, keys []PgOwnershipKey, callback func(PgTx), options ...any) bool {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	return ownedTxWithResourcePolicy(ctx, keys, requirePgOwnershipResource(), AcquireMaintenanceDbConn, false, callback, options...)
}

// Admit one key as TryOwnedTx does, except that a held key is waited for:
// the probe's session joins PostgreSQL's lock queue for the key for at most
// wait. A probe never queues, and PostgreSQL refuses a probe while a
// conflicting request waits, so the holder's release admits this waiter ahead
// of any owner that probes after it, however closely that owner follows. An
// owner whose turns follow each other with no gap would otherwise refuse
// every probe. The wait holds only this checkout, no key or row; the queue
// is the only blocking acquisition of an ownership key. False means the key
// stayed held for the whole wait: PostgreSQL's lock bound ended it, the
// checkout is released and no business transaction ran. Every route,
// acquisition, protocol, callback or commit failure still propagates.
func QueuedOwnedTx(ctx context.Context, key PgOwnershipKey, wait time.Duration, callback func(PgTx), options ...any) bool {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	return ownedTxWithResourceAdmission(ctx, []PgOwnershipKey{key}, requirePgOwnershipResource(), AcquireMaintenanceDbConn, false, wait, callback, options...)
}

// Admits one key as QueuedOwnedTx does, queued for at most wait (a wait of 0
// probes once), and keeps it while run runs: the admitted session holds the
// key from the admission until run returns or panics, and each Tx of the
// PgOwnedRun is one business transaction on that session. Between them the
// session holds the key and no transaction or row lock, so run can do other
// I/O there while no other owner of the key is admitted. A caller whose
// transactions would otherwise each admit the key again behind owners that
// follow each other with no gap waits for one of them, not one per
// transaction. False means the key stayed held: run did not run and the
// checkout is released. Every route, acquisition, protocol, callback or
// commit failure still propagates.
func QueuedOwnedRun(ctx context.Context, key PgOwnershipKey, wait time.Duration, run func(*PgOwnedRun), options ...any) bool {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	return ownedWithResourceAdmission(ctx, []PgOwnershipKey{key}, requirePgOwnershipResource(), AcquireMaintenanceDbConn, false, max(0, wait),
		func(owner *pgOwnedConnection) { run(&PgOwnedRun{owner: owner}) }, options...)
}

// Admits the key set as TryOwnedTx does, with one probe and no wait, and keeps
// it while run runs, as QueuedOwnedRun keeps its one key: each Tx of the
// PgOwnedRun is one business transaction on the admitted session, which holds
// every key, and no transaction or row lock, between them. An owner can so
// end its business transaction and go on with other work under the same keys
// without another admission, which a competitor could take first. False means
// a known busy key set: run did not run and the checkout is released. Every
// route, acquisition, protocol, callback or commit failure still propagates.
func TryOwnedRun(ctx context.Context, keys []PgOwnershipKey, run func(*PgOwnedRun), options ...any) bool {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	return ownedWithResourceAdmission(ctx, keys, requirePgOwnershipResource(), AcquireMaintenanceDbConn, false, 0,
		func(owner *pgOwnedConnection) { run(&PgOwnedRun{owner: owner}) }, options...)
}

// The admitted session of a QueuedOwnedRun or a TryOwnedRun, valid until the
// run returns. It runs one transaction at a time and is not safe for
// concurrent use. A transaction that leaves the session uncertain (not idle,
// closed or discarded) ends the run's use of it: later transactions refuse,
// and the session is discarded instead of returned when the run ends. A
// transaction that fails and rolls back cleanly leaves the run usable.
type PgOwnedRun struct {
	owner     *pgOwnedConnection
	entered   bool
	uncertain error
}

// One business transaction on the run's admitted session, as an owned
// transaction's callback runs: read committed when the options say so, never
// retried, the session's backend proven before the callback, and the run's
// key owned by the transaction (TxOwnsKeys). Its options carry its own phase
// observation. The key stays held after it ends, so, unlike an owned
// transaction's, its post-commit publications run while the key is held.
func (self *PgOwnedRun) Tx(ctx context.Context, callback func(PgTx), options ...any) {
	dbPhaseObservation(options).enter(DbOperationOwnershipConfiguration)
	checkPostgresAllowed(ctx)
	if self.entered {
		panic(errors.New("database ownership run is already in use"))
	}
	Raise(self.uncertain)
	if self.owner.released || !self.owner.admitted {
		panic(errors.New("database ownership run has ended"))
	}
	self.entered = true
	defer func() { self.entered = false }()
	// A view of the admitted session for this one transaction. Its release
	// keeps the key and the checkout, which the run's owner releases when the
	// run ends, and checks the session the transaction leaves behind.
	view := &pgOwnedConnection{conn: self.owner.conn, keys: self.owner.keys, backendPid: self.owner.backendPid, admitted: true}
	view.releaseScope = func(context.Context) error {
		if view.discard || self.owner.conn.Conn().IsClosed() || self.owner.conn.Conn().PgConn().TxStatus() != 'I' {
			self.uncertain = errors.New("database ownership run ended a transaction on an uncertain session")
			self.owner.discard = true
		}
		return self.uncertain
	}
	ownedSessionTx(ctx, view, dbPhaseObservation(options), callback, options...)
}

// The production caller supplies only the explicit direct resource/acquirer.
// A private transport seam exercises actual pgx replies without global pools.
func ownedTxWithResource(ctx context.Context, keys []PgOwnershipKey, resource pgOwnershipResource,
	acquire func(context.Context) (PgConn, error), callback func(PgTx), options ...any) {
	ownedTxWithResourcePolicy(ctx, keys, resource, acquire, true, callback, options...)
}

// Both policies share authority checks, transaction custody and acknowledged
// cleanup. Only a known pre-BEGIN refusal can return without business work.
func ownedTxWithResourcePolicy(ctx context.Context, keys []PgOwnershipKey, resource pgOwnershipResource,
	acquire func(context.Context) (PgConn, error), wait bool, callback func(PgTx), options ...any) bool {
	return ownedTxWithResourceAdmission(ctx, keys, resource, acquire, wait, 0, callback, options...)
}

// A positive queue makes a refused probe of its one key wait in the key's lock
// queue for at most that long (QueuedOwnedTx) before it is a refusal; it never
// polls. The admission budget grows by the queue, so PostgreSQL's lock bound,
// not the budget, ends a wait.
func ownedTxWithResourceAdmission(ctx context.Context, keys []PgOwnershipKey, resource pgOwnershipResource,
	acquire func(context.Context) (PgConn, error), wait bool, queue time.Duration, callback func(PgTx), options ...any) bool {
	phase := dbPhaseObservation(options)
	return ownedWithResourceAdmission(ctx, keys, resource, acquire, wait, queue, func(owner *pgOwnedConnection) {
		ownedSessionTx(ctx, owner, phase, callback, options...)
	}, options...)
}

// One business transaction on an admitted session. The transaction engine
// enters owner once, instead of acquiring a connection, and releases it when
// the transaction ends; the callback runs with the session's backend proven
// and the keys owned by the transaction.
func ownedSessionTx(ctx context.Context, owner *pgOwnedConnection, phase *DbPhaseObservation, callback func(PgTx), options ...any) {
	ownedOptions := append(append([]any{}, options...), owner, OptNoRetry())
	Tx(ctx, func(tx PgTx) {
		// Session validation precedes the admitted business callback.
		phase.enter(DbOperationBegin)
		var backendPid uint32
		Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&backendPid))
		if backendPid != owner.backendPid {
			owner.discard = true
			panic(errors.New("database ownership backend changed before transaction"))
		}
		transaction := tx.(*postCommitPgTx)
		transaction.ownershipAllowed = false
		transaction.ownershipKeys = owner.keys
		phase.enter(DbOperationCallback)
		callback(tx)
	}, ownedOptions...)
}

// Admits the key set and runs body with the admitted owner: an owned
// transaction (ownedSessionTx) or a run of them (QueuedOwnedRun). The owner is
// released when body returns or panics, unless body's transaction already
// released it.
func ownedWithResourceAdmission(ctx context.Context, keys []PgOwnershipKey, resource pgOwnershipResource,
	acquire func(context.Context) (PgConn, error), wait bool, queue time.Duration, body func(*pgOwnedConnection), options ...any) bool {
	phase := dbPhaseObservation(options)
	keys = normalizePgOwnershipKeys(keys)
	if len(keys) == 0 {
		panic(errors.New("database ownership requires at least one key"))
	}
	if 0 < queue && (wait || len(keys) != 1) {
		panic(errors.New("queued database ownership admits exactly one key and does not poll"))
	}
	observation, _ := ctx.Value(pgOwnershipObservationKey{}).(*PgOwnershipObservation)
	var timing *DbTiming
	for _, option := range options {
		switch value := option.(type) {
		case *PgOwnershipObservation:
			observation = value
		case *DbTiming:
			timing = value
		}
	}
	admissionCtx, cancel := context.WithTimeout(ctx, PgOwnershipAdmissionTimeout+max(0, queue))
	defer cancel()
	for {
		phase.enter(DbOperationOwnershipAcquire)
		started := timing.start()
		conn, err := acquire(admissionCtx)
		timing.finish(DbTimingAcquire, started)
		if err != nil {
			if admissionCtx.Err() != nil {
				err = dbContextDoneCause(admissionCtx, err)
			}
			panic(err)
		}
		owner := &pgOwnedConnection{conn: conn, keys: keys, observation: observation, backendPid: conn.Conn().PgConn().PID(), discard: true}
		admitted := false
		func() {
			defer owner.release(ctx)
			phase.enter(DbOperationAdmission)
			phase.enterAdmission(DbAdmissionPrecheck)
			Raise(resource.validate(conn))
			var err error
			admitted, err = tryPgOwnershipKeys(admissionCtx, conn, keys, false, owner.backendPid, phase)
			if err == nil && !admitted && 0 < queue {
				// A refused probe of one key holds nothing: the session waits
				// in the queue with no key and outside any transaction.
				if bound := pgOwnershipQueueBound(admissionCtx, queue); 0 < bound {
					owner.observe(PgOwnershipWaiting)
					phase.enterAdmission(DbAdmissionProbe)
					admitted, err = queuePgOwnershipKey(admissionCtx, conn, keys[0], bound, owner.backendPid)
				}
			}
			if err != nil {
				if admissionCtx.Err() != nil {
					err = dbContextDoneCause(admissionCtx, err)
				}
				panic(err)
			}
			owner.discard = false
			if !admitted {
				// Return pool capacity before observing or waiting. A crowded
				// resource cannot retain every slot needed by unrelated work.
				phase.enterAdmission(DbAdmissionCleanup)
				Raise(owner.release(ctx))
				if wait {
					phase.enterAdmission(DbAdmissionAcknowledgedBusyWait)
					owner.observe(PgOwnershipWaiting)
				} else {
					owner.observe(PgOwnershipRefused)
				}
				return
			}
			owner.admitted = true
			owner.observe(PgOwnershipAdmitted)
			body(owner)
		}()
		if admitted || !wait {
			return admitted
		}
		select {
		case <-admissionCtx.Done():
			panic(admissionCtx.Err())
		case <-time.After(pgOwnershipPollPeriod):
		}
	}
}

func normalizePgOwnershipKeys(keys []PgOwnershipKey) []PgOwnershipKey {
	keys = slices.Clone(keys)
	slices.SortFunc(keys, comparePgOwnershipKeys)
	return slices.Compact(keys)
}

func comparePgOwnershipKeys(a, b PgOwnershipKey) int {
	if a.first < b.first || a.first == b.first && a.second < b.second {
		return -1
	}
	if a == b {
		return 0
	}
	return 1
}

// A session owner never silently inherits the ordinary transaction-pool route.
// Validate both the explicit authority and the checked-out pool's immutable
// connection configuration, including an already-open pool from an older scope.
type pgOwnershipResource struct {
	host     string
	port     uint16
	database string
	user     string
}

// A validated maintenance authority, and the environment its templates read
// when it was interpolated.
type pgOwnershipResourceLoad struct {
	resource    pgOwnershipResource
	environment templateEnvironment
}

// Every owned transaction and task claim validates its checkout against the
// maintenance resource, so the authority is parsed once per resource version
// and environment rather than reparsed, and its interpolation logged, per use.
var pgOwnershipResourceCache ResourceValueCache[ResourceVersion, pgOwnershipResourceLoad]

func requirePgOwnershipResource() pgOwnershipResource {
	resource, err := Vault.SimpleResource(MaintenancePgVaultResourceName)
	if err != nil {
		panic(errors.New("database ownership requires an explicit direct maintenance resource"))
	}
	// an invalid resource panics on every use, as before, and is never stored
	load := pgOwnershipResourceCache.Get(resource.Version(), func(load pgOwnershipResourceLoad) bool {
		return load.environment.current()
	}, func() (load pgOwnershipResourceLoad, reusable bool) {
		// Pool construction resolves singleton lists and environment templates.
		// Validate that same authority without exposing parser input on failure.
		defer func() {
			if recover() != nil {
				panic(errors.New("invalid database ownership maintenance resource"))
			}
		}()
		// read before interpolating: a change after this is derived again
		templates := []string{}
		for _, name := range []string{"authority", "db", "user"} {
			var values []string
			getAll(resource.Parse(), []string{name}, &values)
			templates = append(templates, values...)
		}
		load.environment = readTemplateEnvironment(templates...)
		value := func(name string) string {
			values := resource.String(name)
			if len(values) != 1 {
				panic(errors.New("invalid database ownership maintenance resource"))
			}
			return values[0]
		}
		authority := value("authority")
		database := value("db")
		user := value("user")
		parsed, err := url.Parse("postgres://" + authority)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || database == "" || user == "" {
			panic(errors.New("invalid database ownership maintenance resource"))
		}
		port := uint64(5432)
		if parsed.Port() != "" {
			port, err = strconv.ParseUint(parsed.Port(), 10, 16)
			if err != nil || port == 0 {
				panic(errors.New("invalid database ownership maintenance resource"))
			}
		}
		load.resource = pgOwnershipResource{host: parsed.Hostname(), port: uint16(port), database: database, user: user}
		return load, true
	})
	return load.resource
}

func (self pgOwnershipResource) validate(conn PgConn) error {
	config := conn.Conn().Config()
	if !strings.EqualFold(config.Host, self.host) || config.Port != self.port || config.Database != self.database || config.User != self.user {
		return errors.New("database ownership checkout does not match its explicit maintenance resource")
	}
	return nil
}

// Both variants acquire the same key space. The transaction-scoped variant is
// for a caller that already owns BEGIN; a false result requires ending that
// attempt before any shared-resource row lock/write. Private intent locks may
// precede admission. Partial keys live until that transaction ends. The helper
// requires a read-committed server transaction with OptNoRetry and one complete
// key-set probe before any savepoint. A repeatable-read snapshot can predate a
// prior owner's commit even when its advisory key is now free. An admitted
// subset returns true without a new query or interval; extra keys fail closed.
func TryTxOwnership(ctx context.Context, tx PgTx, keys []PgOwnershipKey) (bool, error) {
	return tryTxOwnership(ctx, tx, keys, false)
}

// The bounded cohort uses one unnamed extended-protocol admission exchange.
// Its integer arrays need no server-side prepare to establish argument types;
// the returned rows also identify the actual transaction-pinned backend.
func TryTxOwnershipExec(ctx context.Context, tx PgTx, keys []PgOwnershipKey) (bool, error) {
	return tryTxOwnership(ctx, tx, keys, true)
}

// Execution mode changes protocol preparation only. Admission, ownership
// events and the real transaction's commit/rollback custody stay shared.
func tryTxOwnership(ctx context.Context, tx PgTx, keys []PgOwnershipKey, exec bool) (bool, error) {
	keys = normalizePgOwnershipKeys(keys)
	if len(keys) == 0 {
		return false, errors.New("database ownership requires at least one key")
	}
	if TxOwnsKeys(tx, keys) {
		return true, nil
	}
	owner, ok := tx.(*postCommitPgTx)
	if !ok || !owner.ownershipAllowed || owner.ownership != nil {
		return false, errors.New("transaction ownership requires a fresh read-committed no-retry server transaction")
	}
	observation, _ := ctx.Value(pgOwnershipObservationKey{}).(*PgOwnershipObservation)
	owner.ownership = &pgTransactionOwnership{keys: keys, observation: observation}
	admitted, backendPid, err := tryPgOwnershipKeyReplies(ctx, tx, keys, true, 0, exec)
	if err != nil {
		return false, err
	}
	if exec {
		owner.ownership.backendPid = backendPid
	} else {
		// Keep the existing callers' route observation. The bounded cohort
		// already validated this actual PID in every admission reply above.
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&owner.ownership.backendPid); err != nil {
			return false, err
		}
	}
	owner.ownership.admitted = admitted
	if admitted {
		owner.ownershipKeys = keys
		owner.ownership.observe(PgOwnershipAdmitted)
	} else {
		owner.ownership.observe(PgOwnershipRefused)
	}
	return admitted, nil
}

// Validate a subset of this live server transaction's complete admitted set.
// This is read-only and never acquires locks, expands authority or adds events.
// Raw/savepoint wrappers cannot borrow the outer owner's authority. Callers
// must establish transaction-scoped admission before any SQL savepoint that
// could otherwise roll its locks back before the enclosing transaction ends.
func TxOwnsKeys(tx PgTx, keys []PgOwnershipKey) bool {
	owner, ok := tx.(*postCommitPgTx)
	if !ok || len(keys) == 0 || len(owner.ownershipKeys) == 0 {
		return false
	}
	for _, key := range keys {
		if _, found := slices.BinarySearchFunc(owner.ownershipKeys, key, comparePgOwnershipKeys); !found {
			return false
		}
	}
	return true
}

// Transaction-scoped ownership ends at the real commit/rollback reply. An
// unknown reply emits uncertainty, never an invented successful release.
type pgTransactionOwnership struct {
	keys        []PgOwnershipKey
	observation *PgOwnershipObservation
	backendPid  uint32
	admitted    bool
	finished    bool
}

func (self *postCommitPgTx) Commit(ctx context.Context) (returnErr error) {
	returned := false
	defer func() { self.finishOwnership(returned, returnErr) }()
	returnErr = self.PgTx.Commit(ctx)
	returned = true
	return
}

func (self *postCommitPgTx) Rollback(ctx context.Context) (returnErr error) {
	returned := false
	defer func() { self.finishOwnership(returned, returnErr) }()
	returnErr = self.PgTx.Rollback(ctx)
	returned = true
	return
}

func (self *postCommitPgTx) finishOwnership(returned bool, err error) {
	self.ownershipKeys = nil
	ownership := self.ownership
	if ownership == nil || ownership.finished {
		return
	}
	ownership.finished = true
	kind := PgOwnershipUncertain
	if returned && (err == nil || errors.Is(err, pgx.ErrTxCommitRollback)) {
		kind = PgOwnershipReleased
	} else if returned && !self.PgTx.Conn().IsClosed() && self.PgTx.Conn().PgConn().TxStatus() == 'I' {
		kind = PgOwnershipReleased
	}
	// A refused partial probe has no admitted interval to close. Its partial
	// transaction keys still follow the actual transaction end above.
	if ownership.admitted || kind == PgOwnershipUncertain {
		func() {
			defer func() { _ = recover() }()
			ownership.observe(kind)
		}()
	}
}

func (self *pgTransactionOwnership) observe(kind PgOwnershipEventKind) {
	if self.observation != nil && self.observation.Observe != nil {
		self.observation.Observe(PgOwnershipEvent{Kind: kind, BackendPid: self.backendPid, Keys: slices.Clone(self.keys), TransactionScoped: true})
	}
}

// Nonblocking probes are explicitly bounded per statement. Every returned key
// comes from a supplied array; no advisory function runs on a queue scan or an
// expression whose LIMIT could be evaluated after acquiring additional locks.
func tryPgOwnershipKeys(ctx context.Context, query PgCanQuery, keys []PgOwnershipKey, transactional bool, backendPid uint32, phases ...*DbPhaseObservation) (bool, error) {
	admitted, _, err := tryPgOwnershipKeyReplies(ctx, query, keys, transactional, backendPid, false, phases...)
	return admitted, err
}

// The direct execution variant retains a nonzero backend identity from every
// row and chunk. No startup PID or earlier pooled connection supplies proof.
func tryPgOwnershipKeyReplies(ctx context.Context, query PgCanQuery, keys []PgOwnershipKey, transactional bool, backendPid uint32, exec bool, phases ...*DbPhaseObservation) (bool, uint32, error) {
	var phase *DbPhaseObservation
	if len(phases) != 0 {
		phase = phases[0]
	}
	function := "pg_try_advisory_lock"
	if transactional {
		function = "pg_try_advisory_xact_lock"
	}
	for offset := 0; offset < len(keys); offset += pgOwnershipQueryLimit {
		if err := ctx.Err(); err != nil {
			return false, backendPid, err
		}
		page := keys[offset:min(offset+pgOwnershipQueryLimit, len(keys))]
		firsts, seconds := make([]int32, len(page)), make([]int32, len(page))
		for index, key := range page {
			firsts[index], seconds[index] = key.first, key.second
		}
		args := []any{firsts, seconds}
		if exec {
			args = append([]any{pgx.QueryExecModeExec}, args...)
		}
		phase.enterAdmission(DbAdmissionProbe)
		rows, err := query.Query(ctx, `SELECT pg_backend_pid(),`+function+`(owner.first,owner.second)
			FROM unnest($1::integer[],$2::integer[]) AS owner(first,second)`, args...)
		if err != nil {
			return false, backendPid, err
		}
		admitted, count := true, 0
		for rows.Next() {
			var acquired bool
			var observedBackendPid uint32
			if err := rows.Scan(&observedBackendPid, &acquired); err != nil {
				rows.Close()
				return false, backendPid, err
			}
			if exec && observedBackendPid == 0 {
				rows.Close()
				return false, backendPid, errors.New("database ownership reply has no backend identity")
			}
			if exec && backendPid == 0 {
				backendPid = observedBackendPid
			}
			if backendPid != 0 && observedBackendPid != backendPid {
				rows.Close()
				return false, backendPid, errors.New("database ownership requires a direct backend session")
			}
			admitted = admitted && acquired
			count++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, backendPid, err
		}
		if count != len(page) {
			return false, backendPid, errors.New("database ownership reply count mismatch")
		}
		if !admitted {
			return false, backendPid, nil
		}
	}
	return true, backendPid, nil
}

// A queued wait keeps this much of its admission budget, so the lock bound
// ends the wait well before the budget would cancel it on the wire.
const pgOwnershipQueueReserve = 500 * time.Millisecond

// The queued wait the admission budget still allows; zero when none is left.
func pgOwnershipQueueBound(ctx context.Context, queue time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		queue = min(queue, time.Until(deadline)-pgOwnershipQueueReserve)
	}
	if queue < time.Millisecond {
		return 0
	}
	return queue
}

// Waits in key's lock queue on the idle direct session for at most wait. The
// lock is session-level, as a probe's is, so it outlives the transaction that
// only scopes the bound; a lock timeout (55P03) rolls that transaction back
// and leaves the session idle, holding nothing. The statement bound sits above
// the lock bound, so a shorter session default cannot end the wait first. Any
// other reply is an unknown outcome for the caller to discard with the session.
func queuePgOwnershipKey(ctx context.Context, conn PgConn, key PgOwnershipKey, wait time.Duration, backendPid uint32) (bool, error) {
	lockTimeout := max(int64(1), wait.Milliseconds())
	// one simple-protocol round trip; SET LOCAL ends with the transaction
	if _, err := conn.Exec(ctx, "begin; set local lock_timeout = "+strconv.FormatInt(lockTimeout, 10)+
		"; set local statement_timeout = "+strconv.FormatInt(lockTimeout+pgOwnershipQueueReserve.Milliseconds(), 10)); err != nil {
		return false, err
	}
	var observedBackendPid uint32
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid() FROM pg_advisory_lock($1::integer,$2::integer)`, key.first, key.second).Scan(&observedBackendPid); err != nil {
		if !IsLockTimeout(err) {
			return false, err
		}
		if _, err := conn.Exec(ctx, "rollback"); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := conn.Exec(ctx, "commit"); err != nil {
		return false, err
	}
	if observedBackendPid != backendPid {
		return false, errors.New("database ownership requires a direct backend session")
	}
	return true, nil
}

// Called exactly once by dbWithPool instead of acquiring a second connection.
// Cleanup precedes the transaction engine's optional post-commit publications.
func (self *pgOwnedConnection) run(ctx context.Context, callback func(PgConn), readOnly bool) {
	if self.entered || !self.admitted || self.released {
		panic(errors.New("database ownership connection cannot be reused"))
	}
	self.entered = true
	defer self.release(ctx)
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok && isConnectionError(err) {
				// A drained statement can report the caller's deadline after a
				// successful rollback. Preserve that failure without destroying
				// its healthy session; release still validates and unlocks it.
				self.discard = self.discard || pgConnectionErrorDiscards(err, self.conn.Conn().PgConn())
				if isDoneContextConnectionError(ctx, err) {
					panic(dbContextDoneCause(ctx, err))
				}
			}
			panic(recovered)
		}
	}()
	if !readOnly {
		RaisePgResult(self.conn.Exec(ctx, "SET default_transaction_read_only=off"))
	}
	callback(self.conn)
}

// A bad/uncertain unlock destroys the session instead of returning its locks to
// the pool. Cleanup never replaces the transaction's primary error or invents
// a failed business outcome after an acknowledged commit.
func (self *pgOwnedConnection) release(ctx context.Context) (returnErr error) {
	if self.released {
		return nil
	}
	self.released = true
	if self.releaseScope != nil {
		return self.releaseScope(ctx)
	}
	if !self.discard && !self.conn.Conn().IsClosed() && self.conn.Conn().PgConn().TxStatus() == 'I' {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), PgCloseTimeout)
		_, err := self.conn.Exec(cleanupCtx, `SELECT pg_advisory_unlock_all()`)
		cancel()
		self.discard = err != nil
		returnErr = err
	} else {
		self.discard = true
	}
	if self.discard {
		discardPgConnection(ctx, self.conn)
	} else {
		self.conn.Release()
	}
	if self.admitted {
		// Observation is secondary once the business outcome is decided. A
		// faulty observer must not turn an acknowledged commit into an error.
		func() {
			defer func() { _ = recover() }()
			kind := PgOwnershipReleased
			if self.discard {
				kind = PgOwnershipUncertain
			}
			self.observe(kind)
		}()
	}
	return
}

func (self *pgOwnedConnection) observe(kind PgOwnershipEventKind) {
	if self.observation != nil && self.observation.Observe != nil {
		self.observation.Observe(PgOwnershipEvent{Kind: kind, BackendPid: self.backendPid, Keys: slices.Clone(self.keys)})
	}
}
