// A process's template database must go with its owner, and never before: what
// becomes of it when the owner's session, the template or a new template's
// migrations are lost.
package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The databases of one owner beside the process's own, with nothing migrated
// into its templates.
type testPgOwnerFixture struct {
	databases     testPgDatabases
	configuration *pgx.ConnConfig
	server        testPgServer
	migrate       func(datname string)
}

// Runs callback inside a test's own environment, whose pools are on the test's
// database, and drops what the owner still has after it.
func runWithTestPgOwnerFixture(t *testing.T, callback func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture)) {
	(&TestEnv{}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), testPgDropBound)
		defer cancel()
		fixture := &testPgOwnerFixture{
			configuration: testPgDbAdminConfiguration(safePool.open().Config().ConnConfig),
			server: testPgServer{
				user:            Vault.RequireSimpleResource(DefaultPgVaultResourceName).RequireString("user"),
				maintenanceUser: Vault.RequireSimpleResource(MaintenancePgVaultResourceName).RequireString("user"),
			},
			migrate: func(string) {},
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), testPgDropBound)
			defer cancel()
			fixture.databases.close(ctx)
		}()
		callback(t, ctx, fixture)
	})
}

// A copy of the owner's template, and the template it was made from.
func (self *testPgOwnerFixture) copied(ctx context.Context) (datname string, template string) {
	datname, _ = newTestPgDbName(testPgDbNamePrefix)
	self.databases.createMigrated(ctx, self.configuration, self.server, datname, self.migrate)
	return datname, self.databases.template.datname
}

func testPgDbExists(ctx context.Context, datname string) (exists bool) {
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, datname).Scan(&exists))
	})
	return
}

// Ends the owner's session from the server's side, as the end of its process
// does, and returns once it is over: its lock is free then.
func (self *testPgOwnerFixture) endSession(t testing.TB, ctx context.Context) {
	t.Helper()
	ended := false
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT pg_terminate_backend($1, 60000)`, int32(self.databases.connection.PgConn().PID())).Scan(&ended))
	})
	if !ended {
		t.Fatal("CONTROL FAILED: the session did not end")
	}
}

// A live owner's template outlasts every sweep, also one that takes it for
// older than the orphan age.
func requireTestPgTemplateOwned(t testing.TB, ctx context.Context, datname string) {
	t.Helper()
	if slices.Contains(findOrphanedTestPgDbs(ctx, NowUtc().Add(testPgDbOrphanAge).UnixMilli()), datname) || !testPgDbExists(ctx, datname) {
		t.Fatal("a sweep takes the template of a live owner")
	}
}

// A live owner keeps its young template from one copy to the next, whatever
// becomes of the pools.
func TestTestPgTemplateStaysWhileItsOwnerLives(t *testing.T) {
	runWithTestPgOwnerFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture) {
		_, template := fixture.copied(ctx)
		PgReset()
		requireTestPgTemplateOwned(t, ctx, template)
		if _, again := fixture.copied(ctx); again != template {
			t.Fatalf("a live owner replaced its young template %s by %s", template, again)
		}
	})
}

// A live owner that lost its session has the lock again before its next copy.
// Another program's sweep may have been faster; the owner has a new template
// then.
func TestTestPgTemplateOwnerTakesALostLockAgain(t *testing.T) {
	runWithTestPgOwnerFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture) {
		_, template := fixture.copied(ctx)
		fixture.endSession(t, ctx)
		if !slices.Contains(findOrphanedTestPgDbs(ctx, 0), template) && testPgDbExists(ctx, template) {
			t.Fatal("CONTROL FAILED: the owner's lock outlived its session")
		}
		_, again := fixture.copied(ctx)
		if again != template && testPgDbExists(ctx, template) {
			t.Fatalf("the owner gave up its template %s for %s", template, again)
		}
		requireTestPgTemplateOwned(t, ctx, again)
	})
}

// Where a sweep took the template, the owner makes a new one, and the test has
// its database.
func TestTestPgTemplateLostToASweepIsMadeAgain(t *testing.T) {
	runWithTestPgOwnerFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture) {
		_, taken := fixture.copied(ctx)
		if _, err := dropTestPgDbs(ctx, fixture.configuration, []string{taken}); err != nil {
			t.Fatal(err)
		}
		datname, template := fixture.copied(ctx)
		if template == taken {
			t.Fatal("the owner still copies a template that a sweep took")
		}
		if !testPgDbExists(ctx, datname) {
			t.Fatal("the test has no database")
		}
		requireTestPgTemplateOwned(t, ctx, template)
	})
}

// A template of another day or partition switch is replaced before the next
// copy, and nothing of it is left once the owner ends.
func TestTestPgTemplateReplacementEndsTheAgedOne(t *testing.T) {
	runWithTestPgOwnerFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture) {
		_, aged := fixture.copied(ctx)
		fixture.databases.template.key.day = NowUtc().Add(-24 * time.Hour).Format(time.DateOnly)
		_, template := fixture.copied(ctx)
		if template == aged {
			t.Fatalf("the aged template %s was not replaced", aged)
		}
		requireTestPgTemplateOwned(t, ctx, template)
		fixture.databases.close(ctx)
		for _, datname := range []string{aged, template} {
			if testPgDbExists(ctx, datname) {
				t.Errorf("the template %s outlived its owner", datname)
			}
		}
	})
}

// No one copies a template whose migrations failed, nor the aged one it was to
// replace: the owner's end takes both, and the next copy is of a new one.
func TestTestPgTemplateOfFailedMigrationsIsNeverCopied(t *testing.T) {
	runWithTestPgOwnerFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgOwnerFixture) {
		_, aged := fixture.copied(ctx)
		fixture.databases.template.key.day = NowUtc().Add(-24 * time.Hour).Format(time.DateOnly)
		unfinished := ""
		failure := errors.New("the migrations failed")
		fixture.migrate = func(datname string) {
			unfinished = datname
			panic(failure)
		}
		func() {
			defer func() {
				if err, ok := recover().(error); !ok || !errors.Is(err, failure) {
					t.Fatalf("CONTROL FAILED: the migrations ended with %v", err)
				}
			}()
			fixture.copied(ctx)
		}()
		fixture.migrate = func(string) {}
		_, template := fixture.copied(ctx)
		if unfinished == "" || template == unfinished || template == aged {
			t.Fatalf("the copy is of %s, after %s failed and %s aged", template, unfinished, aged)
		}
		fixture.databases.close(ctx)
		for _, datname := range []string{unfinished, aged, template} {
			if testPgDbExists(ctx, datname) {
				t.Errorf("the template %s outlived its owner", datname)
			}
		}
	})
}

// A nested fixture finds the outer test's database configured. An owner's
// session there would keep the outer test from giving its database back. The
// nested setup ends before it leases a Redis database, of which the server has
// few.
func TestTestPgOwnerSessionStaysAtTheOutermostDatabase(t *testing.T) {
	(&TestEnv{}).Run(t, func(t testing.TB) {
		configured, nested := processTestPgDatabases.configuration.Database, ""
		enough := errors.New("the nested setup has its database")
		func() {
			defer func() {
				if err, ok := recover().(error); !ok || !errors.Is(err, enough) {
					t.Fatalf("CONTROL FAILED: the nested setup ended with %v", err)
				}
			}()
			(&TestEnv{beforeRedisLeaseForTest: func(ctx context.Context, _ string) {
				Raise(processTestPgDatabases.connection.QueryRow(ctx, `SELECT current_database()`).Scan(&nested))
				panic(enough)
			}}).setup()
		}()
		if _, ok := parseTestPgDbName(configured); ok || nested != configured {
			t.Fatalf("the owner's session is on %s, in a nested fixture on %s", configured, nested)
		}
	})
}
