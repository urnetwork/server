package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"
)

// Each test's database applies every migration, more than a thousand of them at several commits each: seconds on an
// idle host, over a minute on a loaded one, before the test's own work begins. With WARP_TEST_ENV_TEMPLATE_DATABASE=1 a
// process applies them once, to a database it keeps, and creates each test's database as a copy of that one. A copy
// holds what the migrated database holds, schema, rows and migration records alike, but not the settings the server
// keeps beside a database, so the two migrations that make such settings run on each copy again. Off by default, and
// a test that applies no migrations never gets a copy.

// The template this process migrated, and when. A copy can be made only while no session is on the template, so no lease
// marks it as alive: the process replaces it well before the orphan sweep of another would take it for abandoned.
type testPgTemplates struct {
	stateLock  sync.Mutex
	datname    string
	createTime time.Time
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

// A name the orphan sweep reads the creation time from.
func newTestPgDbName() string {
	bytes := make([]byte, 16)
	_, err := rand.Read(bytes)
	Raise(err)
	return fmt.Sprintf("test_%d_%s", NowUtc().UnixMilli(), hex.EncodeToString(bytes))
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

// The migrated database to copy, made by the first call and again once it is half the orphan age. The pools are the
// configured database's before and after.
func (self *testPgTemplates) migrated(ctx context.Context, pg map[string]any, maintenancePg map[string]any) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.datname != "" && NowUtc().Sub(self.createTime) < testPgDbOrphanAge/2 {
		return self.datname
	}
	aged := self.datname
	self.datname = ""
	datname, createTime := newTestPgDbName(), NowUtc()
	createTestPgDb(ctx, datname, pg["user"], "template0")
	func() {
		defer pushTestPgResourcePair(pg, maintenancePg, datname, datname)()
		ApplyDbMigrations(ctx)
	}()
	self.datname, self.createTime = datname, createTime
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
