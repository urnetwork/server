package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// Each test's database applies every migration, more than a thousand of them at several commits each: seconds on an
// idle host, over a minute on a loaded one, before the test's own work begins. With WARP_TEST_ENV_TEMPLATE_DATABASE=1 a
// process applies them once, to a database it keeps, and creates each test's database as a copy of that one. A copy
// holds what the migrated database holds, schema, rows and migration records alike, but not the settings the server
// keeps beside a database, so the two migrations that make such settings run on each copy again. Off by default, and
// a test that applies no migrations never gets a copy.
//
// The process ends without dropping its template, and each one left behind takes a third of a MB of the server's shared
// memory: about 190 of them filled its 64 MB and crashed it (2026-12-26). So the orphan sweep of the next process takes
// a template as soon as its owner is gone. A copy can be made only while no session is on the template, so no lease on
// the database itself can mark the owner as alive, as a test's own database has one. The owner holds an advisory lock
// for the template's name instead, on a session of its own at the maintenance database, from before the template exists
// until the process ends.

// The template this process migrated, when, and the session that holds its lock. A sweep that knows ages alone, of an
// older checkout, takes any database at the orphan age: the process replaces its template well before that.
type testPgTemplates struct {
	stateLock  sync.Mutex
	datname    string
	createTime time.Time
	owner      *pgx.Conn

	// Stands in for the migrations, which take seconds to minutes.
	applyForTest func(ctx context.Context)
}

var testPgTemplate = &testPgTemplates{}

func testPgTemplateEnabled() bool {
	switch os.Getenv("WARP_TEST_ENV_TEMPLATE_DATABASE") {
	case "", "0":
		return false
	case "1":
		return true
	default:
		panic("WARP_TEST_ENV_TEMPLATE_DATABASE must be 0 or 1")
	}
}

// The first half of what is random in the name of any other test database. The sweep tells by it, from the moment the
// database exists, that a free lock means a dead owner: every other database has no such lock and goes by its age.
var testPgTemplateMark = hex.EncodeToString([]byte("template"))

// A name the orphan sweep of an older checkout reads the creation time from.
func newTestPgTemplateName() string {
	bytes := make([]byte, 8)
	_, err := rand.Read(bytes)
	Raise(err)
	return fmt.Sprintf("test_%d_%s%s", NowUtc().UnixMilli(), testPgTemplateMark, hex.EncodeToString(bytes))
}

func isTestPgTemplateName(datname string) bool {
	_, ok := parseTestPgDbName(datname)
	return ok && strings.Contains(datname, "_"+testPgTemplateMark)
}

// The configured maintenance database, as the outermost fixture found it. An advisory lock belongs to one database, so
// every process takes the locks of templates there, whatever test database its pools are on at the time.
var testPgTemplateMaintenance atomic.Pointer[pgx.ConnConfig]

// A session that holds the template's lock until it is closed or lost, nil where another session holds it. It belongs
// to no pool, so no change of the pools ends it, and it is on no test's database.
func lockTestPgTemplate(ctx context.Context, datname string) *pgx.Conn {
	maintenance := testPgTemplateMaintenance.Load()
	configuration := testPgDbLeaseConfiguration(maintenance, maintenance.Database)
	configuration.RuntimeParams["application_name"] = "urnetwork-test-template-owner"
	// The copied pool configuration already carries the guarded dialer.
	configuration.LookupFunc = currentTestEnvDialGuard().lookupFunc("postgres", configuration.LookupFunc)
	session, err := pgx.ConnectConfig(ctx, configuration)
	Raise(err)
	locked := false
	defer func() {
		if !locked {
			closePgConnection(ctx, session)
		}
	}()
	Raise(session.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, datname).Scan(&locked))
	if !locked {
		return nil
	}
	return session
}

// Creates datname as a copy of template, through the pools of the resources in force.
func createTestPgDb(ctx context.Context, datname string, user any, template string) {
	Db(ctx, func(conn PgConn) {
		_, err := conn.Exec(
			ctx,
			fmt.Sprintf(
				`
					CREATE DATABASE %s
					WITH
						OWNER=%s
						ENCODING=UTF8
						LC_COLLATE='en_US.UTF-8'
						LC_CTYPE='en_US.UTF-8'
						TEMPLATE='%s'
				`,
				datname,
				user,
				template,
			),
		)
		Raise(err)
	}, OptReadWrite())
}

// Whether the template is there and its lock this process's. A lost session has given the lock up: the process takes it
// again, unless a sweep has it, and a template that a sweep took in between is gone.
func (self *testPgTemplates) held(ctx context.Context) bool {
	if self.owner != nil && pingPgConnection(ctx, self.owner) != nil {
		closePgConnection(ctx, self.owner)
		self.owner = lockTestPgTemplate(ctx, self.datname)
	}
	if self.owner == nil {
		return false
	}
	exists := false
	Raise(self.owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, self.datname).Scan(&exists))
	return exists
}

// The migrated database to copy, made by the first call, again once it is half the orphan age, and again where it was
// lost with its owner's session. The pools are the configured database's before and after.
func (self *testPgTemplates) migrated(ctx context.Context, pg map[string]any, maintenancePg map[string]any) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.datname != "" && NowUtc().Sub(self.createTime) < testPgDbOrphanAge/2 && self.held(ctx) {
		return self.datname
	}
	aged, agedOwner := self.datname, self.owner
	self.datname, self.owner = "", nil
	datname, createTime := newTestPgTemplateName(), NowUtc()
	owner := lockTestPgTemplate(ctx, datname)
	if owner == nil {
		panic(fmt.Errorf("the lock of the new template database %s is taken", datname))
	}
	defer func() {
		// The aged one is dropped by now. Where this call failed, no one copies either: both are the next sweep's.
		if agedOwner != nil {
			closePgConnection(ctx, agedOwner)
		}
		if self.owner != owner {
			closePgConnection(ctx, owner)
		}
	}()
	createTestPgDb(ctx, datname, pg["user"], "template0")
	func() {
		defer pushTestPgResourcePair(pg, maintenancePg, datname, datname)()
		if self.applyForTest != nil {
			self.applyForTest(ctx)
		} else {
			ApplyDbMigrations(ctx)
		}
	}()
	self.datname, self.createTime, self.owner = datname, createTime, owner
	if aged != "" {
		Db(ctx, func(conn PgConn) {
			_, err := conn.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, aged))
			Raise(err)
		}, OptReadWrite())
	}
	return datname
}

// The settings that belong to a database and not to what it holds, which a copy leaves behind.
func applyTestPgTemplateSettings(ctx context.Context) {
	migrationSetIdleInTransactionTimeout(ctx)
	migrationSetApplicationTransactionTimeout(ctx)
}
