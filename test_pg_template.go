// Every test has a PostgreSQL database of its own. A test process migrates one
// database, the template, when a test first needs a migrated one, and every
// migrated database a test gets is a copy of it (CREATE DATABASE ...
// TEMPLATE). Applying every migration takes seconds and grows with each one; a
// copy takes a fraction of a second. No process uses another's template, so a
// template always has the migrations of the binary that copies it.
//
// A copy holds everything inside the database: tables, sequences and their
// values, partitions, statistics, functions, migration rows. What it doesn't
// carry, and what may not be the same for the next test, is handled here:
//   - role and database settings (ALTER ROLE ... IN DATABASE, ALTER DATABASE
//     ... SET) are read from the template's catalog and set on each copy;
//   - the partitions made from the day the migrations ran on, and the
//     partition switches read after them, are in the template's key, so
//     another day or switch makes another template;
//   - Redis: no migration writes to it, and each test's setup flushes its own.
//
// A copy's rows keep the times of the template's migration, so a test must not
// expect a row that a migration wrote to be as young as the test. The
// server's activity counters (pg_stat_user_tables) of a copy start at zero.
//
// Nothing of this runs while a test does, which may count goroutines or
// allocations: a setup creates its database and drops finished ones.
//
// TestCopiedTestPgDbEqualsMigrated compares a copy with a migrated database.
//
// Ownership. The process holds a session on the outer database, with an
// advisory lock whose key every database it creates names in its comment. The
// lock is taken before the first database is created, so a named owner whose
// lock nobody holds has ended, and another process may drop its databases at
// once, whatever their age (reapOrphanedTestPgDbs). A process drops its own
// when it ends (RunTests).
package server

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/glog"
)

const (
	testPgDbNamePrefix       = "test_"
	testPgTemplateNamePrefix = "testtemplate_"
	testPgOwnerCommentPrefix = "urnetwork test database owner "
	// Every DROP DATABASE waits for a checkpoint of the whole server, which
	// takes seconds while other processes create databases. Drops that wait
	// together share it, so finished databases are dropped this many at a time.
	testPgRetiredLimit = 16
	// DROP DATABASE's own wait for other sessions to end.
	testPgSessionEndBound = 5 * time.Second
	// Each wait for a group of drops. The end of the process drops again what
	// is left, and the next test process what is left then.
	testPgDropBound = 2 * time.Minute
)

// What a template depends on besides the migrations: the server and roles it
// was made with, the UTC day (migrations and the switches create partitions
// from the current one) and the partition switches.
type testPgTemplateKey struct {
	day                           string
	contractPartitions            bool
	providerWorkSessionPartitions bool
	finishedTaskPartitions        bool
	transferDebitPartitions       bool
}

func currentTestPgTemplateKey() testPgTemplateKey {
	return testPgTemplateKey{
		day:                           NowUtc().Format(time.DateOnly),
		contractPartitions:            testContractPartitions(),
		providerWorkSessionPartitions: testProviderWorkSessionPartitions(),
		finishedTaskPartitions:        testFinishedTaskPartitions(),
		transferDebitPartitions:       testTransferDebitJournalPartitions(),
	}
}

// One setting of a role in the database, or of the database (no role).
type testPgDbSetting struct {
	role  string
	name  string
	value string
}

type testPgTemplate struct {
	key      testPgTemplateKey
	datname  string
	settings []testPgDbSetting
}

// The server and the roles of the two pools, without passwords.
type testPgServer struct {
	authority       string
	user            string
	maintenanceUser string
}

// The databases this process created and has not dropped. Safe for concurrent
// use.
type testPgDatabases struct {
	stateLock     sync.Mutex
	server        testPgServer
	configuration *pgx.ConnConfig
	connection    *pgx.Conn
	ownerKey      int64
	template      *testPgTemplate
	// Finished databases that are not dropped yet.
	retired []string
}

var processTestPgDatabases testPgDatabases

// Makes the process's template, by running work once before it returns. A suite that times its cases sets it once, before
// its first, and leaves the migrations that no case is about out of the time of the one that needs them first.
var TestPgTemplateMake = func(work func()) { work() }

// The template's migrations don't wait for the disk at each of their commits,
// which takes most of their time. Only the template has this setting: a test's
// database has the server's default, as commits that are not on disk yet
// change what a vacuum can mark visible, and with it the plans.
var testPgTemplateMigrationSetting = testPgDbSetting{name: "synchronous_commit", value: "off"}

// Applies every migration and the partition switches to the database the
// pools reach.
func migrateTestPgDb(ctx context.Context) {
	ApplyDbMigrations(ctx)
	if testContractPartitions() {
		Testing_PartitionContracts(ctx)
	}
	if testProviderWorkSessionPartitions() {
		Testing_PartitionProviderWorkSessionEvents(ctx)
	}
	if testFinishedTaskPartitions() {
		Testing_PartitionFinishedTasks(ctx, TestingFinishedTaskCutoverDay(NowUtc()))
	}
	if testTransferDebitJournalPartitions() {
		Testing_PartitionTransferDebitJournal(ctx, TestingTransferDebitJournalCutoverDay(NowUtc()))
	}
}

// Returns a new database name, <prefix><unix milliseconds>_<nonce>, and its
// nonce.
func newTestPgDbName(prefix string) (datname string, nonce string) {
	randomBytes := make([]byte, 16)
	_, err := rand.Read(randomBytes)
	Raise(err)
	nonce = hex.EncodeToString(randomBytes)
	return fmt.Sprintf("%s%d_%s", prefix, NowUtc().UnixMilli(), nonce), nonce
}

func testPgOwnerComment(ownerKey int64) string {
	return testPgOwnerCommentPrefix + strconv.FormatInt(ownerKey, 10)
}

func parseTestPgOwnerComment(comment string) (int64, bool) {
	key, ok := strings.CutPrefix(comment, testPgOwnerCommentPrefix)
	if !ok {
		return 0, false
	}
	ownerKey, err := strconv.ParseInt(key, 10, 64)
	return ownerKey, err == nil
}

// Connects the owner session when there is none, it has ended or the tests
// moved to another server, and takes the owner lock. Databases on another
// server are left to that server's next test process.
func (self *testPgDatabases) connectWithLock(ctx context.Context, configuration *pgx.ConnConfig, server testPgServer) {
	if self.connection != nil && self.server == server && self.connection.Ping(ctx) == nil {
		return
	}
	if self.connection != nil {
		closePgConnection(ctx, self.connection)
		self.connection = nil
	}
	if self.server != server {
		self.server = server
		self.configuration = configuration
		self.template = nil
		self.retired = nil
		self.ownerKey = 0
	}
	if self.ownerKey == 0 {
		keyBytes := make([]byte, 8)
		_, err := rand.Read(keyBytes)
		Raise(err)
		self.ownerKey = int64(binary.BigEndian.Uint64(keyBytes))
	}
	// the first configuration: a setup inside another environment would
	// connect to that environment's database, and keep it from being dropped
	connection, err := pgx.ConnectConfig(ctx, self.configuration)
	Raise(err)
	_, err = connection.Exec(ctx, `SELECT pg_advisory_lock($1)`, self.ownerKey)
	if err != nil {
		closePgConnection(ctx, connection)
		panic(err)
	}
	self.connection = connection
}

// Creates a database from source, names this process in its comment as the
// owner and gives it the settings.
func (self *testPgDatabases) createWithLock(ctx context.Context, datname string, source string, settings []testPgDbSetting) error {
	_, err := self.connection.Exec(ctx, fmt.Sprintf(
		`
			CREATE DATABASE %s
			WITH
				OWNER=%s
				ENCODING=UTF8
				LC_COLLATE='en_US.UTF-8'
				LC_CTYPE='en_US.UTF-8'
				TEMPLATE=%s
		`,
		datname,
		pgx.Identifier{self.server.user}.Sanitize(),
		source,
	))
	if err != nil {
		return err
	}
	statements := []string{
		fmt.Sprintf(`COMMENT ON DATABASE %s IS '%s'`, datname, testPgOwnerComment(self.ownerKey)),
	}
	for _, setting := range settings {
		target := fmt.Sprintf(`DATABASE %s`, datname)
		if setting.role != "" {
			target = fmt.Sprintf(`ROLE %s IN DATABASE %s`, pgx.Identifier{setting.role}.Sanitize(), datname)
		}
		statements = append(statements, fmt.Sprintf(
			`ALTER %s SET %s = '%s'`,
			target,
			setting.name,
			strings.ReplaceAll(setting.value, "'", "''"),
		))
	}
	_, err = self.connection.Exec(ctx, strings.Join(statements, ";\n"))
	return err
}

// Creates an empty database for one test.
func (self *testPgDatabases) createEmpty(ctx context.Context, configuration *pgx.ConnConfig, server testPgServer, datname string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectWithLock(ctx, configuration, server)
	Raise(self.createWithLock(ctx, datname, "template0", nil))
}

// Creates a migrated database for one test, a copy of this process's template.
// migrate runs migrateTestPgDb with both pools on the named database, and
// leaves no session on it.
func (self *testPgDatabases) createMigrated(ctx context.Context, configuration *pgx.ConnConfig, server testPgServer, datname string, migrate func(datname string)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectWithLock(ctx, configuration, server)
	for attempt := 0; ; attempt += 1 {
		if self.template == nil || self.template.key != currentTestPgTemplateKey() {
			TestPgTemplateMake(func() { self.makeTemplateWithLock(ctx, migrate) })
		}
		err := self.createWithLock(ctx, datname, self.template.datname, self.template.settings)
		var pgErr *pgconn.PgError
		if attempt == 0 && errors.As(err, &pgErr) && pgErr.Code == pgerrcode.InvalidCatalogName {
			// dropped by hand, or by another process while this one had lost
			// its owner session
			self.template = nil
			continue
		}
		Raise(err)
		return
	}
}

// Migrates a new template. It is closed to connections, so that nothing but an
// autovacuum worker, which CREATE DATABASE ends, can hold it when it is copied.
func (self *testPgDatabases) makeTemplateWithLock(ctx context.Context, migrate func(datname string)) {
	if self.template != nil {
		self.retired = append(self.retired, self.template.datname)
		self.template = nil
	}
	for {
		datname, _ := newTestPgDbName(testPgTemplateNamePrefix)
		template := &testPgTemplate{
			key:     currentTestPgTemplateKey(),
			datname: datname,
		}
		start := time.Now()
		Raise(self.createWithLock(ctx, template.datname, "template0", []testPgDbSetting{testPgTemplateMigrationSetting}))
		// until it is a template, a failure or another day leaves a database
		// to drop
		self.retired = append(self.retired, template.datname)
		migrate(template.datname)
		if template.key != currentTestPgTemplateKey() {
			// migrated across midnight: the partitions may start on either day
			continue
		}
		template.settings = self.readSettingsWithLock(ctx, template.datname)
		_, err := self.connection.Exec(ctx, fmt.Sprintf(`ALTER DATABASE %s WITH ALLOW_CONNECTIONS false`, template.datname))
		Raise(err)
		self.retired = self.retired[:len(self.retired)-1]
		self.template = template
		glog.Infof("[test]migrated the template %s in %s\n", template.datname, time.Since(start).Round(time.Millisecond))
		return
	}
}

func (self *testPgDatabases) readSettingsWithLock(ctx context.Context, datname string) []testPgDbSetting {
	settings := []testPgDbSetting{}
	result, err := self.connection.Query(
		ctx,
		`
			SELECT coalesce(pg_roles.rolname, ''), config.value
			FROM pg_db_role_setting
			INNER JOIN pg_database ON pg_database.oid = pg_db_role_setting.setdatabase
			LEFT JOIN pg_roles ON pg_roles.oid = pg_db_role_setting.setrole
			CROSS JOIN LATERAL unnest(pg_db_role_setting.setconfig) config(value)
			WHERE pg_database.datname = $1
			ORDER BY 1, 2
		`,
		datname,
	)
	WithPgResult(result, err, func() {
		for result.Next() {
			var setting testPgDbSetting
			var config string
			Raise(result.Scan(&setting.role, &config))
			setting.name, setting.value, _ = strings.Cut(config, "=")
			if setting != testPgTemplateMigrationSetting {
				settings = append(settings, setting)
			}
		}
	})
	return settings
}

// Takes a finished test's database, which a later setup drops (dropRetired). A
// session that a test left on its database fails here, as it would fail the
// drop.
func (self *testPgDatabases) retire(ctx context.Context, datname string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectWithLock(ctx, self.configuration, self.server)
	self.waitForSessionsWithLock(ctx, datname)
	self.retired = append(self.retired, datname)
}

// Drops the finished databases once there are enough of them. A setup calls it
// before it holds anything. The drops can wait for two checkpoints, more than a
// minute on a busy server, and a teardown that long is taken for one that a
// leaked goroutine blocks (testEnvTeardownBound). What isn't dropped is left to
// the end of the process.
func (self *testPgDatabases) dropRetired(ctx context.Context) {
	self.stateLock.Lock()
	configuration := self.configuration
	datnames := self.retired
	if len(datnames) < testPgRetiredLimit {
		datnames = nil
	} else {
		self.retired = nil
	}
	self.stateLock.Unlock()
	if len(datnames) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, testPgDropBound)
	defer cancel()
	if _, err := dropTestPgDbs(ctx, configuration, datnames); err != nil {
		glog.Infof("[test]left finished test databases to the end of the process: %v\n", err)
	}
}

// The server ends a closed connection's session a little later, so wait for it
// as long as DROP DATABASE does.
func (self *testPgDatabases) waitForSessionsWithLock(ctx context.Context, datname string) {
	endTime := time.Now().Add(testPgSessionEndBound)
	for {
		var sessions int
		Raise(self.connection.QueryRow(
			ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND usename = ANY($2)`,
			datname,
			[]string{self.server.user, self.server.maintenanceUser},
		).Scan(&sessions))
		if sessions == 0 {
			return
		}
		if endTime.Before(time.Now()) {
			panic(fmt.Errorf("the test left %d sessions on its database %s", sessions, datname))
		}
		select {
		case <-ctx.Done():
			panic(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Drops every database this process still has, on this server.
func (self *testPgDatabases) close(ctx context.Context) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.connection == nil {
		return
	}
	defer func() {
		closePgConnection(context.WithoutCancel(ctx), self.connection)
		self.connection = nil
	}()
	self.template = nil
	self.retired = nil
	datnames := []string{}
	result, err := self.connection.Query(
		ctx,
		`SELECT datname FROM pg_database WHERE shobj_description(oid, 'pg_database') = $1`,
		testPgOwnerComment(self.ownerKey),
	)
	WithPgResult(result, err, func() {
		for result.Next() {
			var datname string
			Raise(result.Scan(&datname))
			datnames = append(datnames, datname)
		}
	})
	_, err = dropTestPgDbs(ctx, self.configuration, datnames)
	Raise(err)
}

// Drops the databases at the same time, each on a connection of its own, so
// that they share a checkpoint. A database that a session is still on is an
// error. Returns how many it dropped.
func dropTestPgDbs(ctx context.Context, configuration *pgx.ConnConfig, datnames []string) (droppedCount int, returnErr error) {
	drop := func(datname string) (bool, error) {
		connection, err := pgx.ConnectConfig(ctx, configuration)
		if err != nil {
			return false, err
		}
		defer closePgConnection(ctx, connection)
		return dropTestPgDbOnConnection(ctx, connection, datname)
	}
	dropped := make([]bool, len(datnames))
	errs := make([]error, len(datnames))
	var drops sync.WaitGroup
	for i, datname := range datnames {
		drops.Add(1)
		go func() {
			defer drops.Done()
			var err error
			dropped[i], err = drop(datname)
			if err != nil {
				errs[i] = fmt.Errorf("drop %s: %w", datname, err)
			} else if !dropped[i] {
				errs[i] = fmt.Errorf("drop %s: a session is still on it", datname)
			}
		}()
	}
	drops.Wait()
	for i := range datnames {
		if dropped[i] {
			droppedCount += 1
		}
	}
	return droppedCount, errors.Join(errs...)
}

// Reports false for a database that a session is still on.
func dropTestPgDbOnConnection(ctx context.Context, connection *pgx.Conn, datname string) (bool, error) {
	_, err := connection.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, datname))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.ObjectInUse {
		return false, nil
	}
	return err == nil, err
}

// Runs a package's tests, then drops the databases this process made. Every
// package with a TestEnv calls it from TestMain:
//
//	func TestMain(m *testing.M) {
//		os.Exit(server.RunTests(m))
//	}
//
// A failed drop doesn't change the result: the next test process drops what a
// process leaves.
func RunTests(m *testing.M) int {
	return runTests(m.Run)
}

func runTests(run func() int) int {
	status := run()
	HandleError(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testPgDropBound)
		defer cancel()
		processTestPgDatabases.close(ctx)
	})
	return status
}
