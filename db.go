package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"runtime"
	"runtime/debug"
	// "strconv"
	mathrand "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	// "github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/urnetwork/glog"
)

/*
uses the shared transaction pool across all services:
- `Db` runs in raw connection mode (no transaction)
- `Tx` runs in read-write mode by default, which can be changed with `pgx.TxOptions`
uses a private connection pool local to the current service:
- `MaintenanceDb`
- `MaintenanceTx`
*/

// note all times in the db should be `timestamp` UTC. Do not use `timestamp with time zone`. See `NowUtc`

var DbContextDoneError = errors.New("Done")

// Bounds PostgreSQL startup per resolved address. Pool constructors outlive a
// canceled Acquire, so a backend outage must not retain each attempt for the
// much longer request or retry horizon.
const PgConnectTimeout = 5 * time.Second

// Bounds validation of an established PostgreSQL connection. Protocol reads
// need a shorter budget than dialing so a stale socket cannot consume the
// caller's remaining work horizon. A checkout's ping runs detached from its
// caller for at most this long (third_party/pgx/URNETWORK.md), so a caller
// that stops mid-ping leaves the connection in the pool instead of breaking it.
const PgPingTimeout = 5 * time.Second

// PgIdlePingThreshold is how long a pooled connection must have sat idle
// before a checkout pings it (`configurePgPoolLiveness`). Every ping is a
// round trip that waits in the transaction pooler's queue like a query. With
// pgx's one second, a pool larger than its steady load pings its spare
// connections whenever a burst reaches them, which is when that queue is
// longest. Nothing closes a healthy idle client this soon: PgBouncer's
// client_idle_timeout is five hours (xops pgbouncer.ini.j2), and the pool
// closes its own extra idle connections after conn_max_idle_time (five
// minutes, the config repository's db.yml). A socket that dies within the
// threshold was cut by a restart or an outage; a statement on it fails before
// writing anything, and Db and Tx rerun the callback on a fresh connection
// (`rerunOnConnectionError`). A session reserved for its caller is asked at
// every checkout, and an ended one is replaced (`acquirePgPoolConn`).
const PgIdlePingThreshold = 30 * time.Second

// Bounds best-effort disposal of an unusable PostgreSQL connection.
const PgCloseTimeout = 5 * time.Second

// Matches pgxpool's normal destructor budget. Failed AfterConnect hooks do not
// run that destructor, so they must join pgx's asynchronous socket cleanup
// before returning the constructor reservation to the pool.
const PgStartupCleanupTimeout = 15 * time.Second

// PgCommitTimeout bounds the commit round trip, which runs on a context
// detached from the caller (see the commit in `txWithPool`).
const PgCommitTimeout = 30 * time.Second

// PgRollbackTimeout bounds transaction cleanup after the caller's context is
// canceled. Rollback is best-effort when another error already owns the
// outcome, but it still needs a live context so PostgreSQL can release the
// transaction promptly instead of waiting for a broken connection to close.
const PgRollbackTimeout = 30 * time.Second

// PgBeginTimeout bounds how long a BEGIN round trip already in flight may
// outlive its caller's stop (see `beginTx`). BEGIN does no work in PostgreSQL;
// its only wait is for the transaction pooler to assign a server, the same
// wait a new connection's validation Ping is given.
const PgBeginTimeout = PgPingTimeout

// PgLockTimeout bounds how long a statement of a main-pool transaction waits
// for a lock: PostgreSQL's `lock_timeout`, set by the transaction's own BEGIN
// (`Tx`). Under transaction pooling every waiter holds a pooler server, so an
// unbounded queue on one hot lock takes the whole pool. Worse, a waiter whose
// caller stops is interrupted only `PgStatementStopTimeout` later, and pgx's
// cancel then waits for a pooler slot of its own, so a lock granted in that
// window is held by an abandoned transaction for many seconds; the next
// abandoned waiter inherits it the same way (2026-10-25, a network's
// registration lock queued 590 waiters and every pooled caller timed out). A
// wait past the bound fails at once with 55P03, which rolls back and returns
// the server. It is not rerun: a rerun would queue the attempt again while
// still holding a server, so the caller's own retry decides. Two seconds is
// far above an ordinary lock wait and below every caller's stop.
const PgLockTimeout = 2 * time.Second

// Bounds how long the transaction's statements wait for a lock, in place of
// `PgLockTimeout`. Non-positive leaves lock waits to the server's default,
// unbounded. A later option replaces an earlier one.
type TxLockTimeout time.Duration

// Whether err is a lock wait that a lock bound ended (55P03): a busy resource
// the caller may retry, not a failure of its request.
func IsLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgerrcode.LockNotAvailable
}

// type aliases to simplify user code
type PgConn = *pgxpool.Conn
type PgTx = pgx.Tx
type PgResult = pgx.Rows
type PgTag = pgconn.CommandTag
type PgNamedArgs = pgx.NamedArgs
type PgBatch = *pgx.Batch
type PgBatchResults = pgx.BatchResults

// PgCanQuery is satisfied by PgConn, PgTx, and any other value that can execute queries.
// It lets helper functions accept either a raw connection or a transaction uniformly.
type PgCanQuery interface {
	Query(ctx context.Context, sql string, args ...any) (PgResult, error)
}

// TxReadBeforeBegin performs an authoritative read on the transaction's owned
// connection before the transaction takes its first snapshot. It runs for every
// attempt, including a connection retry, and must not write or publish effects.
// This avoids a second pool acquisition without carrying an earlier snapshot
// into a transaction that must observe a later credential or ownership change.
type TxReadBeforeBegin func(PgCanQuery)

const TxSerializable = pgx.Serializable
const TxRepeatableRead = pgx.RepeatableRead
const TxReadCommitted = pgx.ReadCommitted

var safePool = &safePgPool{
	ctx:                context.Background(),
	vaultResourceName:  DefaultPgVaultResourceName,
	configResourceName: DefaultPgConfigResourceName,
}

// func pool() *pgxpool.Pool {
// 	return safePool.open()
// }

var safeMaintenancePool = &safePgPool{
	ctx:                context.Background(),
	vaultResourceName:  MaintenancePgVaultResourceName,
	configResourceName: MaintenancePgConfigResourceName,
	// the VACUUM (VERBOSE) summaries of db_maintenance_hot_vacuum.go
	dispatchNotices: true,
}

// func maintenancePool() *pgxpool.Pool {
// 	return safeMaintenancePool.open()
// }

// resets the connection pool
// call this after changes to the env
func PgReset() {
	safePool.reset()
	safeMaintenancePool.reset()
}

// Set only by a read-only operator process, such as a dry run against
// production data.
var pgReadOnly atomic.Bool

// Every session this process opens starts with default_transaction_read_only,
// no callback escalates it and every transaction begins read only, so
// PostgreSQL refuses any write the process attempts. Sessions connect directly
// with the maintenance resource (pg_maintenance.yml) when it exists, since a
// transaction pooler refuses the startup parameter. Pools opened earlier are
// reset.
func RequirePgReadOnly() {
	pgReadOnly.Store(true)
	PgReset()
}

// Returns a test process to ordinary sessions after RequirePgReadOnly, and
// drops any bounds SetPgReadOnlyBounds set.
func Testing_ReleasePgReadOnly() {
	pgReadOnly.Store(false)
	pgReadOnlyBounds.Store(nil)
	PgReset()
}

// The startup parameter binds the whole session; an ordinary process's
// sessions are unchanged.
func configurePgPoolReadOnly(config *pgxpool.Config) {
	if pgReadOnly.Load() {
		config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		glog.Infof("[db]read-only process: every session and transaction is read only\n")
	}
}

// Set only by an operator process that names its direct sessions, so that an
// operator can find exactly that process's backends in pg_stat_activity (for
// example to cancel them after stopping the process).
var pgDirectApplicationName atomic.Value

// Every session this process opens directly with the maintenance resource
// (pg_maintenance.yml: the maintenance pool, and every pool of a read-only
// process) carries the name as its application_name, so a backend with the
// name is this process's own. PostgreSQL keeps 63 bytes of it. Sessions on
// the default resource keep the driver's default: they may reach PostgreSQL
// through PgBouncer, whose server connections serve other clients in turn, and
// a cancel by the name could reach another client's statement. Pools opened
// earlier are reset.
func SetPgDirectApplicationName(name string) {
	pgDirectApplicationName.Store(name)
	PgReset()
}

// An ordinary process's sessions, and every session on the default resource,
// keep the driver's default.
func configurePgPoolApplicationName(config *pgxpool.Config, direct bool) {
	if !direct {
		return
	}
	if name, ok := pgDirectApplicationName.Load().(string); ok && name != "" {
		config.ConnConfig.RuntimeParams["application_name"] = name
		glog.Infof("[db]direct session application_name = %s\n", name)
	}
}

const DefaultPgVaultResourceName = "pg.yml"
const DefaultPgConfigResourceName = "db.yml"

const MaintenancePgVaultResourceName = "pg_maintenance.yml"
const MaintenancePgConfigResourceName = "db_maintenance.yml"

// Which vault file each pool connects with:
//
//   - The main pool (Db, Tx): pg-<service>.yml where the process's vault holds one, the service being
//     WARP_SERVICE, and pg.yml otherwise. A block that mounts its own restricted role, as tlsedge mounts
//     pg-tlsedge.yml and mxedge's router pg-mxedge.yml (QD-992, QD-029), connects with that role and never with
//     the platform's pg.yml, which it does not mount. Every other process, and a block mounting no role of its
//     own, reads pg.yml as before.
//   - The maintenance pool (MaintenanceDb, MaintenanceTx): pg_maintenance.yml where the vault holds one and
//     pg.yml otherwise, never a service's file, so a block holding only its own role has no maintenance pool.
//   - A read-only process (RequirePgReadOnly): a service's own file where it holds one, else pg_maintenance.yml
//     where the vault holds one, else pg.yml.
//
// The service's file is resolved the way grafanaPushSettings resolves grafana-push-<service>.yml (QD-249): only
// the process's own service names a file, so one service never reads another's; a service name that could not be
// a file name is refused; and the platform's pg.yml is read only where the service's file is proved absent. A
// file that is there but cannot be reached is an error, never a fall back to another role.
func pgServiceVaultResourceName(service string) string {
	return fmt.Sprintf("pg-%s.yml", service)
}

// The process's own role file, or nil where it has no service or its vault holds none.
func pgServiceVaultResource() (*SimpleResource, error) {
	service, err := Service()
	if err != nil {
		// no service names no file
		return nil, nil
	}
	if !grafanaServiceNamePattern.MatchString(service) {
		return nil, fmt.Errorf("service %q names no Postgres role file", service)
	}
	resourceName := pgServiceVaultResourceName(service)
	resource, err := Vault.SimpleResource(resourceName)
	if err == nil {
		return resource, nil
	}
	if !errors.Is(err, ErrResourceNotFound) || errors.Is(err, ErrResourceUnavailable) {
		return nil, fmt.Errorf("vault %s: %w", resourceName, err)
	}
	return nil, nil
}

type safePgPool struct {
	vaultResourceName  string
	configResourceName string
	ctx                context.Context
	mutex              sync.Mutex
	pool               *pgxpool.Pool
	startupMetrics     *pgPoolStartupMetrics
	lifecycleLock      sync.Mutex
	lifecycle          *pgPoolWrapperLifecycle
	lifecycleDropped   atomic.Uint64
	// deliver each notice to the handler its connection carries; see db_notice.go
	dispatchNotices bool
}

// resolveResources returns the connection (vault) and pool-sizing (config)
// resources for this pool. It honors the pool's OWN resource names — so the
// maintenance pool uses pg_maintenance.yml (direct Postgres, bypassing
// PgBouncer) and db_maintenance.yml (its own max_connections) — and falls back
// to the defaults (pg.yml / db.yml) when the pool-specific resource is absent
// or does not define the size. The test harness redirects both pool resources
// when a production-shaped profile supplies pg_maintenance.yml, and the
// fallback still tolerates that resource being absent. The main pool's names
// are the defaults, and it reads its service's own role file ahead of pg.yml
// (see pgServiceVaultResourceName).
func (self *safePgPool) resolveResources() (vaultKeys *SimpleResource, configKeys *SimpleResource) {
	vaultKeys, _, configKeys = self.resolveResourcesDirect()
	return
}

// resolveResources, and whether the sessions connect with the maintenance
// resource, which reaches PostgreSQL directly rather than through PgBouncer.
// A block's own role file goes through PgBouncer as pg.yml does.
func (self *safePgPool) resolveResourcesDirect() (vaultKeys *SimpleResource, direct bool, configKeys *SimpleResource) {
	if self.vaultResourceName == DefaultPgVaultResourceName {
		// a block's own restricted role, where it mounts one, and nothing else of the vault's (QD-992)
		serviceVaultKeys, err := pgServiceVaultResource()
		if err != nil {
			// neither the service's role nor, in its place, the platform's
			panic(err)
		}
		if serviceVaultKeys != nil {
			return serviceVaultKeys, false, self.resolveConfigResource()
		}
	}
	vaultKeys = Vault.RequireSimpleResource(DefaultPgVaultResourceName)
	vaultResourceName := self.vaultResourceName
	if pgReadOnly.Load() {
		// A transaction pooler refuses the read-only startup parameter, and a
		// session SET through it would reach other clients' sessions, so a
		// read-only process connects directly where that resource exists.
		vaultResourceName = MaintenancePgVaultResourceName
	}
	if vaultResourceName != DefaultPgVaultResourceName {
		if r, err := Vault.SimpleResource(vaultResourceName); err == nil {
			vaultKeys = r
			direct = true
		}
	}
	configKeys = self.resolveConfigResource()
	return
}

// The pool-sizing resource: the pool's own where it defines the size, else db.yml.
func (self *safePgPool) resolveConfigResource() (configKeys *SimpleResource) {
	configKeys = Config.RequireSimpleResource(DefaultPgConfigResourceName)
	if self.configResourceName != DefaultPgConfigResourceName {
		// use the pool-specific config only if it actually defines the size, so
		// an empty/partial db_maintenance.yml falls back to db.yml
		if r, err := Config.SimpleResource(self.configResourceName); err == nil && 0 < len(r.Int("max_connections")) {
			configKeys = r
		}
	}
	return
}

// The pool a caller with ctx asks a session of. A caller that has stopped gets
// its context's error, as Acquire answers it, before a pool that is not open
// is opened for it: it runs nothing on a pool, and one opened for it after the
// process's last use, or after a test environment closed its own, is a pool
// that nobody closes.
func (self *safePgPool) openFor(ctx context.Context) (*pgxpool.Pool, error) {
	if err := ctx.Err(); err != nil {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.pool == nil {
			return nil, err
		}
		return self.pool, nil
	}
	return self.open(), nil
}

// Who asked for the pool that opens now, for the log: the nearest caller
// outside this package, or this package's own outermost function where a
// goroutine of its own asks. A pool that opens after its last expected use is
// told by it.
func pgPoolOpener() string {
	callers := make([]uintptr, 32)
	frames := runtime.CallersFrames(callers[:runtime.Callers(2, callers)])
	opener := ""
	for {
		frame, more := frames.Next()
		if !strings.HasPrefix(frame.Function, "runtime.") {
			opener = fmt.Sprintf("%s:%d", frame.Function, frame.Line)
			if !strings.HasPrefix(frame.Function, "github.com/urnetwork/server.") {
				return opener
			}
		}
		if !more {
			return opener
		}
	}
}

func (self *safePgPool) open() *pgxpool.Pool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.pool == nil {
		// Logger().Printf("Db init\n")

		dbKeys, direct, dbConfigKeys := self.resolveResourcesDirect()

		minConnections := dbConfigKeys.RequireInt("min_connections")
		maxConnections := dbConfigKeys.RequireInt("max_connections")
		healthCheckPeriod := "1s"
		connectionMaxLifetime := "8h"
		connectionMaxLifetimeJitter := "15m"
		connectionMaxIdleTime := "60m"
		if healthCheckPeriods := dbConfigKeys.String("health_check_period"); 0 < len(healthCheckPeriods) {
			healthCheckPeriod = healthCheckPeriods[0]
		}
		if connectionMaxLifetimes := dbConfigKeys.String("conn_max_lifetime"); 0 < len(connectionMaxLifetimes) {
			connectionMaxLifetime = connectionMaxLifetimes[0]
		}
		if connectionMaxLifetimeJitters := dbConfigKeys.String("conn_max_lifetime_jitter"); 0 < len(connectionMaxLifetimeJitters) {
			connectionMaxLifetimeJitter = connectionMaxLifetimeJitters[0]
		}
		if connectionMaxIdleTimes := dbConfigKeys.String("conn_max_idle_time"); 0 < len(connectionMaxIdleTimes) {
			connectionMaxIdleTime = connectionMaxIdleTimes[0]
		}
		if service, err := Service(); err == nil && service != "" {
			if serviceMinConnections := dbConfigKeys.Int(service, "min_connections"); 0 < len(serviceMinConnections) {
				minConnections = serviceMinConnections[0]
			}
			if serviceMaxConnections := dbConfigKeys.Int(service, "max_connections"); 0 < len(serviceMaxConnections) {
				maxConnections = serviceMaxConnections[0]
			}
			if healthCheckPeriods := dbConfigKeys.String(service, "health_check_period"); 0 < len(healthCheckPeriods) {
				healthCheckPeriod = healthCheckPeriods[0]
			}
			if connectionMaxLifetimes := dbConfigKeys.String(service, "conn_max_lifetime"); 0 < len(connectionMaxLifetimes) {
				connectionMaxLifetime = connectionMaxLifetimes[0]
			}
			if connectionMaxLifetimeJitters := dbConfigKeys.String(service, "conn_max_lifetime_jitter"); 0 < len(connectionMaxLifetimeJitters) {
				connectionMaxLifetimeJitter = connectionMaxLifetimeJitters[0]
			}
			if connectionMaxIdleTimes := dbConfigKeys.String(service, "conn_max_idle_time"); 0 < len(connectionMaxIdleTimes) {
				connectionMaxIdleTime = connectionMaxIdleTimes[0]
			}
		}

		// see the Config struct for human understandable docs
		// https://github.com/jackc/pgx/blob/master/pgxpool/pool.go#L103
		// https://github.com/jackc/pgx/blob/master/pgconn/config.go#L445
		options := map[string]string{
			"sslmode":                       "disable",
			"connect_timeout":               fmt.Sprintf("%d", PgConnectTimeout/time.Second),
			"pool_max_conns":                fmt.Sprintf("%d", maxConnections),
			"pool_min_conns":                fmt.Sprintf("%d", minConnections),
			"pool_max_conn_lifetime":        connectionMaxLifetime,
			"pool_max_conn_lifetime_jitter": connectionMaxLifetimeJitter,
			"pool_max_conn_idle_time":       connectionMaxIdleTime,
			"pool_health_check_period":      healthCheckPeriod,
			// must use `Tx` to write, which sets `AccessMode: pgx.ReadWrite`
			// "default_transaction_read_only": "on",
			// "default_transaction_isolation": "read committed",
		}
		glog.Infof("[db]options = %s\n", options)
		glog.Infof("[db]pool opened by %s\n", pgPoolOpener())
		optionsPairs := []string{}
		for key, value := range options {
			optionsPairs = append(optionsPairs, fmt.Sprintf("%s=%s", key, value))
		}
		optionsString := strings.Join(optionsPairs, "&")

		postgresUrl := fmt.Sprintf(
			"postgres://%s:%s@%s/%s?%s",
			dbKeys.RequireString("user"),
			localEvaluationCredential("EVALUATION_DB_PASSWORD", dbKeys.RequireString("password")),
			dbKeys.RequireString("authority"),
			dbKeys.RequireString("db"),
			optionsString,
		)
		// Logger().Printf("Db url %s\n", postgresUrl)
		config, err := pgxpool.ParseConfig(postgresUrl)
		if err != nil {
			// the url holds the password, and the parser's error parts of the url
			panic(fmt.Sprintf("%s: user, password, authority and db do not make a database url with the options above", dbKeys.path))
		}
		configurePgPoolReadOnly(config)
		configurePgPoolReadOnlyBounds(config)
		configurePgPoolApplicationName(config, direct)
		// a direct session's locks must not outlive a vanished client by the
		// operating system's two-hour keepalive (db_direct_keepalive.go)
		configurePgPoolDirectKeepalive(config, direct)
		glog.Infof("[db]statement_tag = %s\n", processPgStatementTag())
		self.startupMetrics = configurePgPoolLiveness(config)
		configurePgPoolWriteTracking(config)
		configurePgPoolStatementErrors(config)
		if self.dispatchNotices {
			configurePgPoolNotices(config)
		}
		configurePgTestEnvDial(currentTestEnvDialGuard(), config.ConnConfig)
		if self.vaultResourceName == DefaultPgVaultResourceName {
			// after the guard, which then checks each instance address. The
			// maintenance pool's sessions bypass PgBouncer.
			configurePgBouncerPath(config, currentPgBouncerPath(), DefaultPgBouncerDirectSettings())
		}
		configurePgPoolDirectSession(config, self.vaultResourceName == MaintenancePgVaultResourceName)

		self.pool, err = pgxpool.NewWithConfig(self.ctx, config)
		if err != nil {
			panic(fmt.Sprintf("Unable to connect to database: %s", err))
		}
	}
	return self.pool
}

// Pins a local process's connection to its launcher attestation: lookups may
// return only attested addresses and every socket, cancel requests included,
// goes to an attested endpoint (test_env_dial_guard.go). Every other process
// has a nil guard: a service keeps the configuration untouched, and a test
// binary's dial refuses loopback tunnel ports.
func configurePgTestEnvDial(guard *testEnvDialGuard, config *pgx.ConnConfig) {
	if guard == nil {
		if testEnvGuardlessDialRefusesTunnelPorts.Load() {
			config.DialFunc = testEnvGuardlessTestDial(config.DialFunc, net.DefaultResolver.LookupNetIP)
		}
		return
	}
	config.LookupFunc = guard.lookupFunc("postgres", config.LookupFunc)
	config.DialFunc = guard.wrapDial("postgres", config.DialFunc)
}

// Pins a PostgreSQL connection that a tool or fixture configures itself,
// outside the pools, exactly as the pools are pinned: in a local process it
// dials only attested endpoints, and in every other process, production
// included, the configuration is left untouched. Call it after the last change
// to the configuration's dial or lookup.
func ConfigureLocalPgDial(config *pgx.ConnConfig) {
	configurePgTestEnvDial(currentTestEnvDialGuard(), config)
}

// Only a completed successful initial Ping establishes this connection's freshness.
const pgPoolInitialPingAtKey = "github.com/urnetwork/server.initialPingAt"

// The checkout ping policy: ping a connection idle for longer than threshold,
// unless its initial Ping completed within threshold.
func pgIdlePingPolicy(threshold time.Duration) func(context.Context, pgxpool.ShouldPingParams) bool {
	return func(_ context.Context, params pgxpool.ShouldPingParams) bool {
		if params.IdleDuration <= threshold {
			return false
		}
		// Puddle starts its idle clock before construction. A slow successful
		// initial Ping can therefore look idle immediately on first checkout.
		// Keep the normal idle check once that validation is itself older than
		// the threshold; no registry or state survives this physical connection.
		// With PgIdlePingThreshold, longer than the whole construction budget
		// (lookup, connect and initial Ping, each bounded to 5 s), this matters
		// only for a shorter threshold.
		validatedAt, _ := params.Conn.PgConn().CustomData()[pgPoolInitialPingAtKey].(time.Time)
		age := time.Since(validatedAt)
		return validatedAt.IsZero() || age < 0 || threshold < age
	}
}

// Validate a new socket before first use, then validate connections idle for
// longer than PgIdlePingThreshold. A freshly validated checkout needs no second
// round trip to the transaction pooler; failed callback connections still
// follow disposal and safe-retry classification in dbWithPool.
func configurePgPoolLiveness(config *pgxpool.Config) *pgPoolStartupMetrics {
	startupMetrics := &pgPoolStartupMetrics{}
	if config.ConnConfig.ConnectTimeout <= 0 || PgConnectTimeout < config.ConnConfig.ConnectTimeout {
		config.ConnConfig.ConnectTimeout = PgConnectTimeout
	}
	// pgconn resolves names before applying ConnectTimeout. The pool supplies
	// a detached constructor context, so give each lookup its own finite bound.
	lookup := config.ConnConfig.LookupFunc
	config.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		lookupCtx, cancel := context.WithTimeout(ctx, PgConnectTimeout)
		defer cancel()
		return lookup(lookupCtx, host)
	}
	config.PingTimeout = PgPingTimeout
	config.ShouldPing = pgIdlePingPolicy(PgIdlePingThreshold)
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		pgxRegisterIdType(conn.TypeMap())
		pgxRegisterUtcTimestampType(conn.TypeMap())
		started := startupMetrics.begin(pgPoolInitialPing)
		err := pingPgConnection(ctx, conn)
		startupMetrics.finish(pgPoolInitialPing, time.Since(started), err)
		if err != nil {
			startupMetrics.cleanupFailedStartup(ctx, conn.PgConn(), PgStartupCleanupTimeout)
			return err
		}
		conn.PgConn().CustomData()[pgPoolInitialPingAtKey] = time.Now()
		return nil
	}
	return startupMetrics
}

// A failed Ping can mark a PgConn closed before its cancel/Terminate cleanup
// has disposed of the socket. Close alone then returns immediately. Retain the
// failed constructor until CleanupDone, subject to the same finite budget used
// by pgxpool's ordinary destructor. The result reports that join, not Close's
// secondary error. Acquire cancellation must not skip cleanup.
func cleanupFailedPgStartup(ctx context.Context, conn pgStartupCleanupConnection, timeout time.Duration) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	_ = conn.Close(cleanupCtx)
	select {
	case <-conn.CleanupDone():
		return nil
	case <-cleanupCtx.Done():
		return cleanupCtx.Err()
	}
}

func (self *safePgPool) close() {
	self.reset()
}

func (self *safePgPool) reset() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if self.pool != nil {
		self.pool.Close()
		self.pool = nil
	}
}

type DbRetryOptions struct {
	// rerun the entire callback on commit error
	rerunOnCommitError     bool
	rerunOnConnectionError bool
	// this only works if the conflict, e.g. an ID, is changed on each run
	// the BY coding style will generate the id in the callback, so this is generally considered safe
	// a unique or foreign key violation that a rerun repeats exactly ends the
	// reruns, and permanent errors are never rerun (see db_retry_taxonomy.go)
	rerunOnTransientError bool
	retryMinTimeout       time.Duration
	retryMaxTimeout       time.Duration
	endRetryTimeout       time.Duration
	// debugRetryTimeout time.Duration
}

func (self *DbRetryOptions) Backoff() *retryBackoff {
	return &retryBackoff{
		retryMinTimeout: self.retryMinTimeout,
		retryMaxTimeout: self.retryMaxTimeout,
	}
}

// exponential backoff with jitter
// each call to `NextRetryTimeout` advances the attempt, growing the backoff window
// from `retryMinTimeout` up to `retryMaxTimeout`
type retryBackoff struct {
	retryMinTimeout time.Duration
	retryMaxTimeout time.Duration
	attempt         int
}

func (self *retryBackoff) NextRetryTimeout() time.Duration {
	// cap the shift so the backoff does not overflow
	backoff := self.retryMaxTimeout
	if t := self.retryMinTimeout << uint(min(self.attempt, 16)); t < self.retryMaxTimeout {
		backoff = t
	}
	self.attempt += 1
	if backoff <= self.retryMinTimeout {
		return self.retryMinTimeout
	}
	return self.retryMinTimeout + time.Duration(
		mathrand.Int64N(int64(backoff-self.retryMinTimeout)),
	)
}

// this is the default for `Db` and `Tx`
func OptRetryDefault() DbRetryOptions {
	return DbRetryOptions{
		rerunOnCommitError:     true,
		rerunOnConnectionError: true,
		rerunOnTransientError:  true,
		retryMinTimeout:        100 * time.Millisecond,
		retryMaxTimeout:        5 * time.Second,
		endRetryTimeout:        60 * time.Second,
		// debugRetryTimeout: 90 * time.Second,
	}
}

func OptNoRetry() DbRetryOptions {
	return DbRetryOptions{
		rerunOnCommitError:     false,
		rerunOnConnectionError: false,
		rerunOnTransientError:  false,
	}
}

type DbReadWriteOptions struct {
	readOnly bool
}

func OptReadOnly() DbReadWriteOptions {
	return DbReadWriteOptions{
		readOnly: true,
	}
}

func OptReadWrite() DbReadWriteOptions {
	return DbReadWriteOptions{
		readOnly: false,
	}
}

/*
type DbDebugOptions struct {
	txCommitSeparately bool
}

func OptNoDebug() DbDebugOptions {
	return DbDebugOptions{
		txCommitSeparately: false,
	}
}

// it can be hard to know which `Exec` has issues in a large transaction
// use this to separate the `Exec`
func OptDebugTx() DbDebugOptions {
	return DbDebugOptions{
		txCommitSeparately: true,
	}
}
*/

type PgRetry struct {
}

func (self *PgRetry) Error() string {
	return "retry"
}

// Whether a rerun of the whole callback can resolve the error: a
// serialization failure or deadlock, an explicit `PgRetry`, or a unique or
// foreign key violation, which a rerun resolves unless it repeats (see
// db_retry_taxonomy.go). Every other error, including the other integrity
// violations and every data exception, is permanent.
// https://www.postgresql.org/docs/current/mvcc-serialization-failure-handling.html
// https://www.postgresql.org/docs/current/errcodes-appendix.html
func isTransientError(err error) bool {
	return pgRetryClassOf(err) != pgRetryNever
}

func isConnectionError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgerrcode.IsConnectionException(pgErr.Code)
	}
	// pgx wraps this sentinel while cleaning its statement cache after a
	// connection dies; retain the connection retry through those wrappers.
	if errors.Is(err, pgconn.ErrConnClosed) {
		return true
	}
	// pgx protocol errors wrap the underlying socket failure. In particular,
	// pgproto3.writeError wraps net.OpError, so inspect the complete chain before
	// deciding whether the current pooled connection can be reused.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	// Retain compatibility with adapters that return only the legacy status.
	return err.Error() == "conn closed"
}

// Decides whether a classified connection error disposes of `physical`. pgx
// closes a connection itself whenever it interrupts an exchange or loses its
// transport. A timeout or other transport error therefore condemns a
// connection only through that state: on a connection pgx still reports open,
// idle and outside a transaction, the error came from other work, such as a
// deadline-bound Redis or HTTP call, a caller refused before its next
// statement was written, or another connection. Destroying it would only
// force a reconnect through the pooler. A connection exception the server
// reported, or a closed-connection error, still disposes of the connection.
func pgConnectionErrorDiscards(err error, physical *pgconn.PgConn) bool {
	if physical.IsClosed() || physical.IsBusy() || physical.TxStatus() != 'I' {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgerrcode.IsConnectionException(pgErr.Code)
	}
	return errors.Is(err, pgconn.ErrConnClosed) || err.Error() == "conn closed"
}

// Classifies the current failure only. A callback replay additionally requires
// transport proof that none of its statements wrote bytes; pgx can mask a lost
// read reply as a SafeToRetry closed-connection error.
func canRetryConnectionError(err error) bool {
	// Read-side pgx timeouts are normalized into its private timeout wrapper.
	// Preserve their established fresh-connection retry even though that wrapper
	// cannot prove that no query bytes were sent.
	if pgconn.Timeout(err) {
		return true
	}
	var netErr net.Error
	if !errors.As(err, &netErr) {
		return true
	}
	var safeToRetry interface {
		SafeToRetry() bool
	}
	if errors.As(err, &safeToRetry) {
		return safeToRetry.SafeToRetry()
	}
	return true
}

// Recognizes the raw socket timeout pgx can return from its write path after
// its context watcher has already canceled the operation. Both facts are
// required so an unrelated application error racing cancellation stays loud.
func isDoneContextConnectionError(ctx context.Context, err error) bool {
	if ctx.Err() == nil {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// maintenance connection
func MaintenanceDb(ctx context.Context, callback func(PgConn), options ...any) {
	c := func() {
		dbWithPool(ctx, safeMaintenancePool, callback, options...)
	}
	if glog.V(2) {
		pc, filename, line, _ := runtime.Caller(1)
		pcName := runtime.FuncForPC(pc).Name()
		parts := strings.Split(filename, "/")
		Trace(
			fmt.Sprintf("[db] %s %s:%d\n", pcName, parts[len(parts)-1], line),
			c,
		)
	} else {
		c()
	}
}

// AcquireMaintenanceDbConn reserves one direct-postgres session until the
// caller invokes Release (or Hijack+Close on error). It is intentionally
// separate from MaintenanceDb's callback API for the rare case where
// session-scoped state must remain alive across application work, such as a
// PostgreSQL advisory lock guarding a task claim. The maintenance pool bypasses
// transaction-pooled PgBouncer, where session locks would not be safe.
func AcquireMaintenanceDbConn(ctx context.Context) (PgConn, error) {
	return acquirePgPoolConn(ctx, safeMaintenancePool)
}

// Reserves one session of pool, validated within PgPingTimeout, until the
// caller releases or discards it. A restart or a failover ends every idle
// session, and the pool's own checkout asks none that sat idle for less than
// PgIdlePingThreshold. A session that the ping finds ended did nothing for this
// caller, so it is discarded and the next one is taken, at most once more than
// the pool holds sessions, which leaves the last try a fresh one, as in the
// pool's own Acquire. A ping that ran out of time, or whose caller stopped,
// says nothing of the other sessions and is answered at once.
func acquirePgPoolConn(ctx context.Context, pool *safePgPool) (PgConn, error) {
	checkPostgresAllowed(ctx)
	pgPool, err := pool.openFor(ctx)
	if err != nil {
		return nil, err
	}
	for spareCount := pgPool.Stat().MaxConns(); ; spareCount -= 1 {
		conn, err := pgPool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		err = pingPgConnection(ctx, conn)
		if err == nil {
			return conn, nil
		}
		discardPgConnection(ctx, conn)
		if spareCount <= 0 || ctx.Err() != nil || pgconn.Timeout(err) {
			return nil, err
		}
	}
}

func Db(ctx context.Context, callback func(PgConn), options ...any) {
	c := func() {
		dbWithPool(ctx, safePool, callback, options...)
	}
	if glog.V(2) {
		pc, filename, line, _ := runtime.Caller(1)
		pcName := runtime.FuncForPC(pc).Name()
		parts := strings.Split(filename, "/")
		Trace(
			fmt.Sprintf("[db] %s %s:%d\n", pcName, parts[len(parts)-1], line),
			c,
		)
	} else {
		c()
	}
}

// ReplicaDb runs a read-only query that tolerates replication delay, such as
// stats and analytics reads. Queries tagged with this can be offloaded to a
// read replica when one is attached; until then it uses the primary pool,
// identical to `Db`. Do not tag reads that must observe the caller's own
// writes (read-after-write within a request).
func ReplicaDb(ctx context.Context, callback func(PgConn), options ...any) {
	c := func() {
		dbWithPool(ctx, safePool, callback, options...)
	}
	if glog.V(2) {
		pc, filename, line, _ := runtime.Caller(1)
		pcName := runtime.FuncForPC(pc).Name()
		parts := strings.Split(filename, "/")
		Trace(
			fmt.Sprintf("[db] %s %s:%d\n", pcName, parts[len(parts)-1], line),
			c,
		)
	} else {
		c()
	}
}

// Validates a pooled connection within a finite protocol budget. A socket can
// stall after dialing, so connect_timeout alone does not bound this round trip.
func pingPgConnection(ctx context.Context, conn interface {
	Ping(context.Context) error
}) error {
	pingCtx, pingCancel := context.WithTimeout(ctx, PgPingTimeout)
	defer pingCancel()
	return conn.Ping(pingCtx)
}

// Disposes a bad connection with a detached finite cleanup budget. Its error
// stays secondary to the Ping or callback error that proved the connection bad.
func closePgConnection(ctx context.Context, conn interface {
	Close(context.Context) error
}) {
	closeCtx, closeCancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		PgCloseTimeout,
	)
	defer closeCancel()
	_ = conn.Close(closeCtx)
}

// Close while the pool still owns this borrowed resource, then let Release
// destroy the closed connection. pgxpool's bounded destructor joins CleanupDone
// before returning capacity; Hijack would release capacity before that cleanup.
// The original callback outcome need not wait for asynchronous disposal.
func discardPgConnection(ctx context.Context, conn PgConn) {
	closePgConnection(ctx, conn.Conn())
	conn.Release()
}

func dbWithPool(ctx context.Context, pool *safePgPool, callback func(PgConn), options ...any) {
	checkPostgresAllowed(ctx)
	observeTxIo(TxIoNestedDb)
	retryOptions := OptRetryDefault()
	rwOptions := OptReadOnly()
	var timing *DbTiming
	var releaseTiming *DbReleaseTiming
	phase := dbPhaseObservation(options)
	var acquireObservation *DbAcquireObservation
	var readObservation *DbReadObservation
	var txObservation *DbTxObservation
	var ownedConnection *pgOwnedConnection
	var readBeforeBegin TxReadBeforeBegin
	// debugOptions := OptNoDebug()
	for _, option := range options {
		switch v := option.(type) {
		case DbRetryOptions:
			retryOptions = v
		case DbReadWriteOptions:
			rwOptions = v
		case *DbTiming:
			timing = v
		case *DbReleaseTiming:
			releaseTiming = v
		case *DbAcquireObservation:
			acquireObservation = v
		case *DbReadObservation:
			readObservation = v
		case *DbTxObservation:
			txObservation = v
		case *pgOwnedConnection:
			ownedConnection = v
		case TxReadBeforeBegin:
			readBeforeBegin = v
			// case DbDebugOptions:
			// 	debugOptions = v
		}
	}
	if PgReadOnlyIntent(ctx) {
		// never escalate the read-only session default, nor a read-only
		// context's callback (WithPgReadOnlyIntent)
		rwOptions = OptReadOnly()
	}
	if ownedConnection != nil {
		phase.enter(DbOperationSessionSetup)
		ownedConnection.run(ctx, callback, rwOptions.readOnly)
		return
	}

	retryEndTime := NowUtc().Add(retryOptions.endRetryTimeout)
	// retryDebugTime := NowUtc().Add(retryOptions.debugRetryTimeout)
	backoff := retryOptions.Backoff()
	retryEvidence := &callbackRetryEvidence{}
	for {
		var pgErr error
		connectionContextDone := false
		callbackStarted := false
		callbackWrites := pgWriteSnapshot{}
		connectionRetrySafe := false
		phase.enter(DbOperationAcquire)
		acquireStarted := timing.start()
		acquireObservation.begin(ctx)
		pgPool, openErr := pool.openFor(ctx)
		if openErr != nil {
			if retryOptions.rerunOnConnectionError {
				panic(dbContextDoneCause(ctx, openErr))
			}
			panic(openErr)
		}
		acquireObservation.opened(ctx, pgPool)
		readObservation.BeginAcquire()
		acquireObservation.startAcquire()
		txObservation.acquireEntered()
		conn, connErr := pgPool.Acquire(ctx)
		txObservation.acquireReturned(connErr == nil)
		acquireObservation.finish(ctx, pgPool, connErr == nil)
		readObservation.FinishAcquire(connErr == nil)
		timing.finish(DbTimingAcquire, acquireStarted)
		if connErr != nil {
			if retryOptions.rerunOnConnectionError {
				waitStarted := timing.start()
				select {
				case <-ctx.Done():
					timing.finish(DbTimingRetryWait, waitStarted)
					panic(dbContextDoneCause(ctx, connErr))
				case <-time.After(backoff.NextRetryTimeout()):
					timing.finish(DbTimingRetryWait, waitStarted)
					if retryEndTime.Before(NowUtc()) {
						panic(connErr)
					}
					continue
				}
			}
			panic(connErr)
		}
		lifecycle := pool.observeBorrow(pgPool)
		physical := conn.Conn().PgConn()
		cleanup := physical.CleanupDone()
		releasePolicyKnown := false
		if txObservation != nil {
			releasePolicyKnown = dbPoolReleasePolicyKnown(pgPool.Config())
		}

		func() {
			// Cleanup must observe the classification below. Register it first so
			// the recovery defer runs before it during panic unwinding.
			defer func() {
				// A stopped caller, or a deadline from other work, is a
				// net.Error but no evidence against an idle, in-sync session.
				// Retry and replay decisions still use the classified error.
				if releaseTiming != nil {
					started := time.Now()
					defer func() {
						releaseTiming.Count++
						releaseTiming.Duration += time.Since(started)
					}()
				}
				discard := connErr != nil && pgConnectionErrorDiscards(connErr, physical)
				needsCleanup := discard || physical.IsClosed() || physical.IsBusy() || physical.TxStatus() != 'I'
				lifecycle.beginRelease()
				txObservation.releaseEntered()
				poolReturned := false
				if discard {
					discardPgConnection(ctx, conn)
					conn = nil
				} else if releasePolicyKnown {
					poolReturned = conn.ReleaseWithIdleReturn()
				} else {
					conn.Release()
				}
				lifecycle.finishRelease(cleanup, needsCleanup)
				disposition := DbTxReleaseUnknown
				if releasePolicyKnown {
					disposition = DbTxReleaseIdle
					if needsCleanup {
						disposition = DbTxReleaseDestroyTransferred
					}
				}
				txObservation.releaseReturned(disposition, cleanup, poolReturned)
			}()
			defer func() {
				if err := recover(); err != nil {
					switch v := err.(type) {
					case error:
						if isTransientError(v) && retryOptions.rerunOnTransientError {
							pgErr = v
						} else if isConnectionError(v) {
							connErr = v
							connectionContextDone = isDoneContextConnectionError(ctx, v)
							connectionRetrySafe = !callbackStarted || callbackWrites.unchanged()
						} else {
							panic(v)
						}
					default:
						panic(v)
					}
				}
			}()
			// defer Logger().Printf("DB CLOSE\n")
			phase.enter(DbOperationSessionSetup)
			if !rwOptions.readOnly {
				// the default is read only, escalate to rw
				RaisePgResult(conn.Exec(ctx, "SET default_transaction_read_only=off"))
			}
			if readBeforeBegin != nil {
				// Only this explicitly read-only preparation precedes the
				// callback's write/replay boundary. A failed BEGIN can still
				// retry safely, and every new connection reloads the read.
				readBeforeBegin(conn)
			}
			callbackWrites = snapshotPgWrites(conn.Conn().PgConn().Conn())
			callbackStarted = true
			phase.enter(DbOperationCallback)
			callback(conn)
		}()

		if pgErr != nil {
			if retryOptions.rerunOnTransientError && retryEvidence.CanRerun(pgErr) {
				waitStarted := timing.start()
				select {
				case <-ctx.Done():
					timing.finish(DbTimingRetryWait, waitStarted)
					panic(dbRerunStopCause(ctx, pgErr))
				case <-time.After(backoff.NextRetryTimeout()):
					timing.finish(DbTimingRetryWait, waitStarted)
					if retryEndTime.Before(NowUtc()) {
						recordRerunDecision(pgErr, rerunDecisionEndedBudget)
						panic(pgErr)
					}
					if glog.V(2) {
						glog.Infof("[db]transient error, retry: %s\n", ErrorJson(pgErr, debug.Stack()))
					} else if glog.V(1) {
						glog.Infof("[db]transient error, retry = %v\n", pgErr)
					}
					continue
				}
			}
			panic(pgErr)
		}
		if connErr != nil {
			if connectionContextDone {
				panic(dbContextDoneCause(ctx, connErr))
			}
			if retryOptions.rerunOnConnectionError && connectionRetrySafe && canRetryConnectionError(connErr) {
				waitStarted := timing.start()
				select {
				case <-ctx.Done():
					timing.finish(DbTimingRetryWait, waitStarted)
					panic(dbContextDoneCause(ctx, connErr))
				case <-time.After(backoff.NextRetryTimeout()):
					timing.finish(DbTimingRetryWait, waitStarted)
					if retryEndTime.Before(NowUtc()) {
						panic(connErr)
					}
					continue
				}
			}
			panic(connErr)
		}

		return
	}
}

func MaintenanceTx(ctx context.Context, callback func(PgTx), options ...any) {
	c := func() {
		txWithPool(ctx, safeMaintenancePool, callback, options...)
	}
	if glog.V(2) {
		pc, filename, line, _ := runtime.Caller(1)
		pcName := runtime.FuncForPC(pc).Name()
		parts := strings.Split(filename, "/")
		Trace(
			fmt.Sprintf("[tx] %s %s:%d\n", pcName, parts[len(parts)-1], line),
			c,
		)
	} else {
		c()
	}
}

func Tx(ctx context.Context, callback func(PgTx), options ...any) {
	// a main-pool transaction bounds its lock waits (`PgLockTimeout`); the
	// caller's own `TxLockTimeout`, later in the options, replaces the bound
	options = append([]any{TxLockTimeout(PgLockTimeout)}, options...)
	c := func() {
		txWithPool(ctx, safePool, callback, options...)
	}
	if glog.V(2) {
		pc, filename, line, _ := runtime.Caller(1)
		pcName := runtime.FuncForPC(pc).Name()
		parts := strings.Split(filename, "/")
		Trace(
			fmt.Sprintf("[tx] %s %s:%d\n", pcName, parts[len(parts)-1], line),
			c,
		)
	} else {
		c()
	}
}

// rollbackTx preserves the error or panic that caused cleanup. pgx marks a
// transaction closed after a rollback attempt even when that attempt returns
// an error; retrying Rollback from an outer recovery then yields ErrTxClosed
// and can replace the owning failure. Use a detached, bounded context and
// deliberately leave the rollback result secondary to the existing outcome.
func rollbackTx(ctx context.Context, tx PgTx) {
	rollbackTxWithObservation(ctx, tx, nil)
}

// Preserve best-effort cleanup exactly; only its actual nil return is an ack.
func rollbackTxWithObservation(ctx context.Context, tx PgTx, observation *DbTxObservation) {
	rollbackCtx, rollbackCancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		PgRollbackTimeout,
	)
	defer rollbackCancel()
	observation.rollbackEntered(rollbackCtx)
	err := tx.Rollback(rollbackCtx)
	observation.rollbackReturned(rollbackCtx, err == nil)
}

// Bounds BEGIN after the caller stops, in place of `PgBeginTimeout`. Only
// tests supply it, so a bound can be proven without waiting on wall time.
type txBeginTimeout time.Duration

// Issues BEGIN on a context the caller's stop cannot interrupt mid-flight.
// pgx tears down a connection whose round trip is interrupted, and BEGIN is
// the round trip that waits for PgBouncer to assign a server. A client that
// disconnects after its BEGIN reached a server forces the pooler to destroy
// that server, because it is inside a transaction: the PostgreSQL backend
// exits and a replacement must start. Before disconnecting, pgx forwards a
// cancel request, which itself waits for a pooler slot, so the server first
// sits idle in transaction for up to the pooler's cancel wait. A BEGIN in
// flight when the caller stops instead completes, and the transaction owner
// rolls it back on its detached context, as it does for commit and rollback.
// The round trip outlives the caller's stop by at most `timeout`; a caller
// that never stops keeps waiting exactly as before.
func beginTx(ctx context.Context, conn PgConn, txOptions pgx.TxOptions, timeout time.Duration) (pgx.Tx, error) {
	beginCtx, beginCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer beginCancel()
	stopBound := context.AfterFunc(ctx, func() {
		select {
		case <-beginCtx.Done():
		case <-time.After(timeout):
			beginCancel()
		}
	})
	defer stopBound()
	return conn.BeginTx(beginCtx, txOptions)
}

// The BEGIN of `txOptions` followed by the transaction's lock bound, as one
// simple-protocol round trip (pgx sends a statement without arguments that
// way). The BEGIN is pgx's own form of the options, or the caller's
// `BeginQuery`. `SET LOCAL` ends with the transaction, so the bound never
// reaches another client of the pooler's server.
func beginSqlWithLockTimeout(txOptions pgx.TxOptions, lockTimeout time.Duration) string {
	begin := txOptions.BeginQuery
	if begin == "" {
		parts := []string{"begin"}
		if txOptions.IsoLevel != "" {
			parts = append(parts, "isolation level", string(txOptions.IsoLevel))
		}
		if txOptions.AccessMode != "" {
			parts = append(parts, string(txOptions.AccessMode))
		}
		if txOptions.DeferrableMode != "" {
			parts = append(parts, string(txOptions.DeferrableMode))
		}
		begin = strings.Join(parts, " ")
	}
	return fmt.Sprintf("%s; set local lock_timeout = %d", begin, max(int64(1), lockTimeout.Milliseconds()))
}

func txWithPool(ctx context.Context, pool *safePgPool, callback func(PgTx), options ...any) {
	txWithConnection(ctx, func(body func(PgConn)) {
		dbWithPool(ctx, pool, body, options...)
	}, callback, options...)
}

func txWithConnection(ctx context.Context, use func(func(PgConn)), callback func(PgTx), options ...any) {
	retryOptions := OptRetryDefault()
	var timing *DbTiming
	var txObservation *DbTxObservation
	phase := dbPhaseObservation(options)
	// by default use RepeatableRead isolation
	// https://www.postgresql.org/docs/current/transaction-iso.html
	txOptions := pgx.TxOptions{
		IsoLevel:       pgx.RepeatableRead,
		AccessMode:     pgx.ReadWrite,
		DeferrableMode: pgx.NotDeferrable,
	}
	beginTimeout := PgBeginTimeout
	statementStopTimeout := PgStatementStopTimeout
	// unbounded unless the entry point or the caller bounds it (see `Tx`)
	lockTimeout := time.Duration(0)
	// debugOptions := OptNoDebug()
	for _, option := range options {
		switch v := option.(type) {
		case DbRetryOptions:
			retryOptions = v
		case *DbTiming:
			timing = v
		case *DbTxObservation:
			txObservation = v
		case txBeginTimeout:
			beginTimeout = time.Duration(v)
		case txStatementStopTimeout:
			statementStopTimeout = time.Duration(v)
		case TxLockTimeout:
			lockTimeout = time.Duration(v)
		case pgx.TxOptions:
			txOptions = v
		case pgx.TxIsoLevel:
			txOptions.IsoLevel = v
		case pgx.TxAccessMode:
			txOptions.AccessMode = v
		case pgx.TxDeferrableMode:
			txOptions.DeferrableMode = v
			// case DbDebugOptions:
			// 	debugOptions = v
		}
	}
	// an explicit read-write BEGIN would override the session default; a
	// read-only context's transactions begin READ ONLY (WithPgReadOnlyIntent)
	txOptions.AccessMode = pgTxAccessModeFor(ctx, txOptions.AccessMode)
	if 0 < lockTimeout {
		// in the BEGIN round trip itself, so the bound costs no statement
		txOptions.BeginQuery = beginSqlWithLockTimeout(txOptions, lockTimeout)
	}

	retryEndTime := NowUtc().Add(retryOptions.endRetryTimeout)
	// retryDebugTime := NowUtc().Add(retryOptions.debugRetryTimeout)
	backoff := retryOptions.Backoff()
	retryEvidence := &callbackRetryEvidence{}
	for {
		var pgErr error
		var commitErr error
		var commitPosts []PostFunction
		var committedAt time.Time
		use(func(conn PgConn) {
			// an earlier use of the pooled connection is not evidence about
			// this attempt
			pgStatementErrorRecorderOf(conn.Conn().PgConn()).Reset()
			phase.enter(DbOperationBegin)
			// pgx destroys a connection whose BEGIN fails, even when it
			// refused a stopped caller before writing anything.
			if err := ctx.Err(); err != nil {
				panic(err)
			}
			beginStarted := timing.start()
			txObservation.beginEntered(ctx)
			rawTx, err := beginTx(ctx, conn, txOptions, beginTimeout)
			txObservation.beginReturned(ctx, err == nil)
			timing.finish(DbTimingBegin, beginStarted)
			if err != nil {
				if ctx.Err() != nil {
					// the bound after the caller's stop interrupted BEGIN
					err = errors.Join(err, ctx.Err())
				}
				panic(err)
			}
			tx := &postCommitPgTx{PgTx: rawTx,
				ownershipAllowed: txOptions.IsoLevel == pgx.ReadCommitted &&
					!retryOptions.rerunOnCommitError && !retryOptions.rerunOnTransientError && !retryOptions.rerunOnConnectionError,
				// a caller's stop must not interrupt a statement mid round trip
				// (see db_statement_stop.go)
				statementStopBounded: true,
				statementStopTimeout: statementStopTimeout,
			}
			// if debugOptions.txCommitSeparately {
			// 	tx = newDebugTx(tx, conn, txOptions)
			// }
			if observations := txIoObservations(); observations[0] != nil || observations[1] != nil {
				// registered first, so it ends after commit or rollback
				defer observeTxIoBegin(tx)()
			}
			defer func() {
				if err := recover(); err != nil {
					rollbackStarted := timing.start()
					rollbackTxWithObservation(ctx, tx, txObservation)
					timing.finish(DbTimingRollback, rollbackStarted)
					panic(err)
				}
			}()
			// A caller that stopped while BEGIN waited for its server does no
			// callback work; the rollback above returns the server instead.
			if err := ctx.Err(); err != nil {
				panic(err)
			}
			func() {
				defer func() {
					if err := recover(); err != nil {
						switch v := err.(type) {
						case error:
							// a statement refused in a transaction an earlier
							// statement aborted is classified by that statement
							v = withAbortingStatementError(conn.Conn().PgConn(), v, callback)
							if isTransientError(v) && retryOptions.rerunOnTransientError {
								pgErr = v
							} else {
								panic(v)
							}
						default:
							panic(v)
						}
					}
				}()
				phase.enter(DbOperationCallback)
				txObservation.callbackEntered()
				callback(tx)
			}()
			if pgErr == nil && tx.statementStopErr != nil {
				// A statement reported the caller's stop and the callback
				// went on. Its work is incomplete, so roll back above.
				panic(tx.statementStopErr)
			}
			if pgErr == nil {
				// Logger().Printf("Db commit\n")
				// Commit on a context detached from the caller. The
				// transaction body has already succeeded, so abandoning the
				// commit round trip because the requester went away leaves an
				// AMBIGUOUS outcome: postgres commits while the client reports
				// an error, and every post-commit action is then skipped for
				// work that is durably written (observed: a contract's escrow
				// rows committed while its redis mirror increment was dropped,
				// leaving the net escrow counter permanently short). Waiting
				// for the answer costs at most PgCommitTimeout. A transport
				// failure can still leave an ambiguous outcome, which must
				// remain an error rather than replaying the transaction.
				commitCtx, commitCancel := context.WithTimeout(
					context.WithoutCancel(ctx),
					PgCommitTimeout,
				)
				phase.enter(DbOperationCommit)
				commitStarted := timing.start()
				txObservation.commitEntered(commitCtx)
				// nil in production: a test's pg-commit fault (db_tx_fault_test_support.go)
				commitErr = commitObservedTxWithFault(ctx, commitCtx, tx)
				txObservation.commitReturned(commitCtx, commitErr == nil)
				if commitErr == nil {
					phase.enter(DbOperationAcknowledged)
					committedAt = time.Now()
					tx.committedAt = committedAt
					commitPosts = tx.posts
				}
				timing.finish(DbTimingCommit, commitStarted)
				commitCancel()
				if errors.Is(commitErr, pgx.ErrTxCommitRollback) {
					// the callback returned normally after one of its
					// statements failed; the recorded statement error is the
					// cause and decides whether a rerun can succeed
					commitErr = abortedCommitError(conn.Conn().PgConn(), commitErr, callback)
				}
			} else {
				rollbackStarted := timing.start()
				rollbackTxWithObservation(ctx, tx, txObservation)
				timing.finish(DbTimingRollback, rollbackStarted)
			}
		})

		if pgErr != nil {
			if retryOptions.rerunOnTransientError && retryEvidence.CanRerun(pgErr) {
				waitStarted := timing.start()
				select {
				case <-ctx.Done():
					timing.finish(DbTimingRetryWait, waitStarted)
					panic(dbRerunStopCause(ctx, pgErr))
				case <-time.After(backoff.NextRetryTimeout()):
					timing.finish(DbTimingRetryWait, waitStarted)
				}
				if retryEndTime.Before(NowUtc()) {
					recordRerunDecision(pgErr, rerunDecisionEndedBudget)
					panic(pgErr)
				}
				if glog.V(2) {
					glog.Infof("[db]transient error, retry: %s\n", ErrorJson(pgErr, debug.Stack()))
				} else if glog.V(1) {
					glog.Infof("[db]transient error, retry = %v\n", pgErr)
				}
				runTxRerunHook(ctx)
				continue
			}
			panic(pgErr)
		}
		if commitErr != nil {
			if retryOptions.rerunOnCommitError && canRetryCommitError(commitErr) && retryEvidence.CanRerun(commitErr) {
				waitStarted := timing.start()
				select {
				case <-ctx.Done():
					timing.finish(DbTimingRetryWait, waitStarted)
					panic(dbContextDoneCause(ctx, commitErr))
				case <-time.After(backoff.NextRetryTimeout()):
					timing.finish(DbTimingRetryWait, waitStarted)
				}
				if retryEndTime.Before(NowUtc()) {
					recordRerunDecision(commitErr, rerunDecisionEndedBudget)
					panic(commitErr)
				}
				if glog.V(2) {
					glog.Infof("[db]commit error, retry: %s\n", ErrorJson(commitErr, debug.Stack()))
				} else if glog.V(1) {
					glog.Infof("[db]commit error, retry = %v\n", commitErr)
				}
				runTxRerunHook(ctx)
				continue
			}
			panic(commitErr)
		}

		// A confirmed commit owns its bounded publications even if the request
		// canceled. The commit timestamp includes post queueing in that budget.
		if len(commitPosts) > 0 {
			phase.enter(DbOperationPostCommit)
			postCtx, postCancel := context.WithDeadline(context.WithoutCancel(ctx), committedAt.Add(TxPostCommitTimeout))
			for offset := 0; offset < len(commitPosts) && postCtx.Err() == nil; offset += 8 {
				RunPosts(postCtx, commitPosts[offset:min(offset+8, len(commitPosts))]...)
			}
			postCancel()
		}
		return
	}
}

/*
type debugTx struct {
	conn PgConn
	txOptions pgx.TxOptions
	PgTx
}

func newDebugTx(tx pgx.Tx, conn PgConn, txOptions pgx.TxOptions) pgx.Tx {
	return &debugTx{
		conn: conn,
		txOptions: txOptions,
		PgTx: tx,
	}
}

func (self *debugTx) commit(ctx context.Context) {
	commitErr := self.Commit(ctx)
	if commitErr != nil {
		panic(fmt.Errorf("[Tx debug] Commit error. (%w)", commitErr))
	}
	tx, txErr := self.conn.BeginTx(ctx, self.txOptions)
	if txErr != nil {
		panic(fmt.Errorf("[Tx debug] Create new transaction error. (%w)", txErr))
	}
	self.PgTx = tx
}

func (self *debugTx) Exec(ctx context.Context, sql string, arguments ...any) (commandTag pgconn.CommandTag, err error) {
	tempTableDropRe := regexp.MustCompile("(?si)^\\s*(CREATE TEMPORARY TABLE\\s*(\\S+).*)\\s+ON COMMIT DROP\\s*$")
	groups := tempTableDropRe.FindStringSubmatch(sql)
	if groups != nil {
		// remove `ON COMMIT DROP`
		sql = groups[1]
		Logger().Printf("[Tx debug] Removed `ON COMMIT DROP` from temp table %s\n", groups[2])
	}

	commandTag, err = self.PgTx.Exec(ctx, sql, arguments...)
	if err != nil {
		return
	}
	self.commit(ctx)
	return
}

// note the batch results need to be closed before commit
// func (self *debugTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
// 	results := self.PgTx.SendBatch(ctx, b)
// 	self.commit(ctx)
// 	return results
// }
*/

// Preserve an existing failure while closing its rows. After a successful
// callback, Close must finish before Err is checked: draining a final reply
// can produce the first error after the callback has consumed its last row.
func WithPgResult(r PgResult, err error, callback any) {
	closed := false
	defer func() {
		if !closed && r != nil {
			// This path unwinds an earlier error, callback panic or Goexit.
			// Cleanup must not replace that primary outcome with its panic.
			func() {
				defer func() { _ = recover() }()
				r.Close()
			}()
		}
	}()
	Raise(err)
	switch v := callback.(type) {
	case func():
		v()
	case func(PgResult):
		v(r)
	default:
		panic(errors.New(fmt.Sprintf("Unknown callback: %s", callback)))
	}
	Raise(r.Err())
	closed = true
	r.Close()
	Raise(r.Err())
}

func RaisePgResult[T any](result T, err error) T {
	Raise(err)
	return result
}

func BatchInTx(ctx context.Context, tx PgTx, callback func(PgBatch), resultsCallbacks ...func(PgBatchResults)) {
	batch := &pgx.Batch{}
	callback(batch)
	results := tx.SendBatch(ctx, batch)
	for _, resultsCallback := range resultsCallbacks {
		resultsCallback(results)
	}
	err := results.Close()
	if err != nil {
		panic(err)
	}
}

type ComplexValue interface {
	// unpack a complex value into individual values
	Values() []any
}

// CreateTempTableInTxAllowDuplicates

// spec is `table_name(value_column_name type)`
func CreateTempTableInTx[T any](ctx context.Context, tx PgTx, spec string, values ...T) {
	tableSpec := parseTempTableSpec(spec)

	pgParts := []string{}
	for i, valueColumnName := range tableSpec.valueColumnNames {
		valuePgType := tableSpec.valuePgTypes[i]
		valuePart := fmt.Sprintf("%s %s NOT NULL", valueColumnName, valuePgType)
		pgParts = append(pgParts, valuePart)
	}

	pgPlaceholders := []string{}
	i := 1
	for range tableSpec.valueColumnNames {
		pgPlaceholders = append(pgPlaceholders, fmt.Sprintf("$%d", i))
		i += 1
	}

	RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
		`
			CREATE TEMPORARY TABLE %s (
				%s,
				PRIMARY KEY (%s)
			)
			ON COMMIT DROP
		`,
		tableSpec.tableName,
		strings.Join(pgParts, ", "),
		strings.Join(tableSpec.valueColumnNames, ", "),
	)))
	BatchInTx(ctx, tx, func(batch PgBatch) {
		for _, value := range values {
			var pgValues = []any{}
			pgValues = expandValue(value, pgValues)
			if len(pgValues) != len(pgPlaceholders) {
				panic(fmt.Errorf("Expected %d values but found %d.", len(pgPlaceholders), len(pgValues)))
			}
			batch.Queue(
				fmt.Sprintf(
					`
						INSERT INTO %s (%s) VALUES (%s)
						ON CONFLICT DO NOTHING
					`,
					tableSpec.tableName,
					strings.Join(tableSpec.valueColumnNames, ", "),
					strings.Join(pgPlaceholders, ", "),
				),
				pgValues...,
			)
		}
	})
}

func CreateTempTableInTxAllowDuplicates[T any](ctx context.Context, tx PgTx, spec string, values ...T) {
	tableSpec := parseTempTableSpec(spec)

	pgParts := []string{}
	for i, valueColumnName := range tableSpec.valueColumnNames {
		valuePgType := tableSpec.valuePgTypes[i]
		valuePart := fmt.Sprintf("%s %s NOT NULL", valueColumnName, valuePgType)
		pgParts = append(pgParts, valuePart)
	}

	pgPlaceholders := []string{}
	i := 1
	for range tableSpec.valueColumnNames {
		pgPlaceholders = append(pgPlaceholders, fmt.Sprintf("$%d", i))
		i += 1
	}

	RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
		`
			CREATE TEMPORARY TABLE %s (
				%s
			)
			ON COMMIT DROP
		`,
		tableSpec.tableName,
		strings.Join(pgParts, ", "),
	)))
	BatchInTx(ctx, tx, func(batch PgBatch) {
		for _, value := range values {
			pgValues := []any{}
			pgValues = expandValue(value, pgValues)
			if len(pgValues) != len(pgPlaceholders) {
				panic(fmt.Errorf("Expected %d values but found %d.", len(pgPlaceholders), len(pgValues)))
			}
			batch.Queue(
				fmt.Sprintf(
					`
						INSERT INTO %s (%s) VALUES (%s)
					`,
					tableSpec.tableName,
					strings.Join(tableSpec.valueColumnNames, ", "),
					strings.Join(pgPlaceholders, ", "),
				),
				pgValues...,
			)
		}
	})
}

// many to one join table
// spec is `table_name(key_column_name type[, ...] -> value_column_name type[, ...])`
func CreateTempJoinTableInTx[K comparable, V any](ctx context.Context, tx PgTx, spec string, values map[K]V) {
	tableSpec := parseTempJoinTableSpec(spec)

	pgParts := []string{}
	for i, keyColumnName := range tableSpec.keyColumnNames {
		keyPgType := tableSpec.keyPgTypes[i]
		keyPart := fmt.Sprintf("%s %s NOT NULL", keyColumnName, keyPgType)
		pgParts = append(pgParts, keyPart)
	}
	for i, valueColumnName := range tableSpec.valueColumnNames {
		valuePgType := tableSpec.valuePgTypes[i]
		nullable := "NOT NULL"
		if tableSpec.valueNullables[i] {
			nullable = "NULL"
		}
		valuePart := fmt.Sprintf("%s %s %s", valueColumnName, valuePgType, nullable)
		pgParts = append(pgParts, valuePart)
	}

	columnNames := []string{}
	columnNames = append(columnNames, tableSpec.keyColumnNames...)
	columnNames = append(columnNames, tableSpec.valueColumnNames...)
	pgPlaceholders := []string{}
	i := 1
	for range tableSpec.keyColumnNames {
		pgPlaceholders = append(pgPlaceholders, fmt.Sprintf("$%d", i))
		i += 1
	}
	for range tableSpec.valueColumnNames {
		pgPlaceholders = append(pgPlaceholders, fmt.Sprintf("$%d", i))
		i += 1
	}

	RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
		`
			CREATE TEMPORARY TABLE %s (
				%s,
				PRIMARY KEY (%s)
			)
			ON COMMIT DROP
		`,
		tableSpec.tableName,
		strings.Join(pgParts, ", "),
		strings.Join(tableSpec.keyColumnNames, ", "),
	)))
	BatchInTx(ctx, tx, func(batch PgBatch) {
		for key, value := range values {
			pgValues := []any{}
			pgValues = expandValue(key, pgValues)
			pgValues = expandValue(value, pgValues)
			if len(pgValues) != len(pgPlaceholders) {
				panic(fmt.Errorf("Expected %d values but found %d.", len(pgPlaceholders), len(pgValues)))
			}
			batch.Queue(
				fmt.Sprintf(
					`
						INSERT INTO %s (%s) VALUES (%s)
						ON CONFLICT DO NOTHING
					`,
					tableSpec.tableName,
					strings.Join(columnNames, ", "),
					strings.Join(pgPlaceholders, ", "),
				),
				pgValues...,
			)
		}
	})
}

// The rows of values as one FROM item, `unnest($n::type[], ...) AS
// table_name(column_name, ...)`, with one array argument per column, for a
// statement whose first free parameter is firstArg. spec is that of
// CreateTempJoinTableInTx.
// Use it in work that repeats often: it creates nothing. A temporary table adds
// and removes rows of the system catalog, and every open session processes the
// invalidation of each, so a loop with a temporary table per iteration costs CPU
// in every open session.
func JoinRows[K comparable, V any](spec string, firstArg int, values map[K]V) (fromSql string, args []any) {
	tableSpec := parseTempJoinTableSpec(spec)
	columnNames := slices.Concat(tableSpec.keyColumnNames, tableSpec.valueColumnNames)
	pgTypes := slices.Concat(tableSpec.keyPgTypes, tableSpec.valuePgTypes)

	columns := make([][]any, len(columnNames))
	for key, value := range values {
		pgValues := expandValue(value, expandValue(key, []any{}))
		if len(pgValues) != len(columns) {
			panic(fmt.Errorf("Expected %d values but found %d.", len(columns), len(pgValues)))
		}
		for i, pgValue := range pgValues {
			columns[i] = append(columns[i], pgValue)
		}
	}

	pgArrays := []string{}
	for i, pgType := range pgTypes {
		pgArrays = append(pgArrays, fmt.Sprintf("$%d::%s[]", firstArg+i, pgType))
		args = append(args, columns[i])
	}
	fromSql = fmt.Sprintf(
		"unnest(%s) AS %s(%s)",
		strings.Join(pgArrays, ", "),
		tableSpec.tableName,
		strings.Join(columnNames, ", "),
	)
	return
}

func expandValue[T any](value T, out []any) []any {
	if v, ok := any(value).(ComplexValue); ok {
		out = append(out, v.Values()...)
		// value may be a struct, `&value` will convert it to an interface type
	} else if v, ok := any(&value).(ComplexValue); ok {
		out = append(out, v.Values()...)
	} else {
		out = append(out, value)
	}
	return out
}

type TempTableSpec struct {
	tableName        string
	valueColumnNames []string
	valuePgTypes     []string
}

// spec is `table_name(value_column_name type)`
func parseTempTableSpec(spec string) *TempTableSpec {
	re := regexp.MustCompile("(?s)^\\s*(\\w+)\\s*\\((.*)\\)")
	groups := re.FindStringSubmatch(spec)
	if groups == nil {
		panic(errors.New(fmt.Sprintf("Bad spec: %s", spec)))
	}

	valueColumnNames, valuePgTypes, _ := parseSpec(groups[2])

	return &TempTableSpec{
		tableName:        groups[1],
		valueColumnNames: valueColumnNames,
		valuePgTypes:     valuePgTypes,
	}
}

type TempJoinTableSpec struct {
	tableName        string
	keyColumnNames   []string
	keyPgTypes       []string
	valueColumnNames []string
	valuePgTypes     []string
	valueNullables   []bool
}

// spec is `table_name(key_column_name type[, ...] -> value_column_name type[, ...])`
func parseTempJoinTableSpec(spec string) *TempJoinTableSpec {
	re := regexp.MustCompile("(?s)^\\s*(\\w+)\\s*\\((.*)\\s*->\\s*(.*)\\)")
	groups := re.FindStringSubmatch(spec)
	if groups == nil {
		panic(errors.New(fmt.Sprintf("Bad spec: %s", spec)))
	}

	keyColumnNames, keyPgTypes, _ := parseSpec(groups[2])
	valueColumnNames, valuePgTypes, valueNullables := parseSpec(groups[3])

	return &TempJoinTableSpec{
		tableName:        groups[1],
		keyColumnNames:   keyColumnNames,
		keyPgTypes:       keyPgTypes,
		valueColumnNames: valueColumnNames,
		valuePgTypes:     valuePgTypes,
		valueNullables:   valueNullables,
	}
}

func parseSpec(spec string) (columnNames []string, pgTypes []string, nullables []bool) {
	re := regexp.MustCompile("(?is)^\\s*(\\w+)\\s+([^,]+?)(\\s+NULL)?\\s*(?:,|$)")

	for {
		groups := re.FindStringSubmatch(spec)
		if groups == nil {
			break
		}
		columnNames = append(columnNames, strings.TrimSpace(groups[1]))
		pgTypes = append(pgTypes, strings.TrimSpace(groups[2]))
		nullables = append(nullables, strings.TrimSpace(groups[3]) != "")
		spec = spec[len(groups[0]):]
	}

	return
}
