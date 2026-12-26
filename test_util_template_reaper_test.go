// A process's template database must go with its owner, and never before.
package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The templates of one owner, with nothing migrated into them. A free lock
// makes a template fair game to the sweep of any other test program on the
// server, so no test here depends on which sweep took one.
type testPgTemplateFixture struct {
	templates     *testPgTemplates
	pg            map[string]any
	maintenancePg map[string]any
}

// Runs callback inside a test's own environment, whose pools are on the test's
// database, and drops the last template after it.
func runWithTestPgTemplateFixture(t *testing.T, callback func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture)) {
	(&TestEnv{}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		fixture := &testPgTemplateFixture{
			templates:     &testPgTemplates{applyForTest: func(context.Context) {}},
			pg:            Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse(),
			maintenancePg: Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse(),
		}
		defer func() {
			if fixture.templates.owner != nil {
				defer closePgConnection(ctx, fixture.templates.owner)
			}
			if fixture.templates.datname != "" {
				ctx, cancel := context.WithTimeout(context.Background(), testEnvTeardownBound())
				defer cancel()
				Db(ctx, func(conn PgConn) {
					RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, fixture.templates.datname)))
				}, OptReadWrite())
			}
		}()
		callback(t, ctx, fixture)
	})
}

func (self *testPgTemplateFixture) migrated(ctx context.Context) string {
	return self.templates.migrated(ctx, self.pg, self.maintenancePg)
}

func testPgDbExists(ctx context.Context, datname string) (exists bool) {
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, datname).Scan(&exists))
	})
	return
}

// Ends a session from the server's side, as the end of its process does, and
// returns once it is over: its locks are free then.
func endTestPgSession(t testing.TB, ctx context.Context, session *pgx.Conn) {
	t.Helper()
	ended := false
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `SELECT pg_terminate_backend($1, 60000)`, int32(session.PgConn().PID())).Scan(&ended))
	})
	if !ended {
		t.Fatal("CONTROL FAILED: the session did not end")
	}
}

// Takes the template's lock as soon as whoever holds it is done.
func awaitTestPgTemplateLock(ctx context.Context, datname string) *pgx.Conn {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	session, err := pgx.ConnectConfig(ctx, testPgTemplateMaintenance.Load().Copy())
	Raise(err)
	if _, err := session.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, datname); err != nil {
		closePgConnection(ctx, session)
		panic(fmt.Errorf("the lock of the template %s is still held: %w", datname, err))
	}
	return session
}

// Reaps the template by its lock alone: its age is far below the orphan age.
// Where another program's sweep has it in hand, waits for that one.
func reapTestPgTemplate(ctx context.Context, datname string) {
	if !dropOrphanedTestPgDb(ctx, datname, NowUtc().Add(-testPgDbOrphanAge).UnixMilli()) {
		closePgConnection(ctx, awaitTestPgTemplateLock(ctx, datname))
	}
}

// A live owner's template outlasts every sweep, also one that takes it for
// older than the orphan age.
func requireTestPgTemplateOwned(t testing.TB, ctx context.Context, datname string) {
	t.Helper()
	if dropOrphanedTestPgDb(ctx, datname, NowUtc().Add(testPgDbOrphanAge).UnixMilli()) || !testPgDbExists(ctx, datname) {
		t.Fatal("reaper dropped the template of a live owner")
	}
}

func TestTestPgTemplateReaperTakesItOnceItsOwnerIsGone(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		datname := fixture.migrated(ctx)
		endTestPgSession(t, ctx, fixture.templates.owner)
		reapTestPgTemplate(ctx, datname)
		if testPgDbExists(ctx, datname) {
			t.Fatal("the template outlived its owner and the reaper")
		}
	})
}

// The lock is on a session that no pool holds and that is on no test's
// database, nor on the template, which could not be copied then.
func TestTestPgTemplateReaperSparesItWhileItsOwnerLives(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		datname := fixture.migrated(ctx)
		PgReset()
		requireTestPgTemplateOwned(t, ctx, datname)
		Db(ctx, func(conn PgConn) {
			var ownerDatname, testDatname string
			Raise(conn.QueryRow(
				ctx,
				`SELECT datname, current_database() FROM pg_stat_activity WHERE pid = $1`,
				int32(fixture.templates.owner.PgConn().PID()),
			).Scan(&ownerDatname, &testDatname))
			if ownerDatname == testDatname || ownerDatname == datname {
				t.Fatalf("the owner's session is on %s; the test's database is %s, the template %s", ownerDatname, testDatname, datname)
			}
		})
		if again := fixture.migrated(ctx); again != datname {
			t.Fatalf("a live owner replaced its young template %s by %s", datname, again)
		}
	})
}

// The sweep that every test program begins with, over the server's databases.
func TestTestPgTemplateSweepTakesOnlyDeadOwners(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		live := fixture.migrated(ctx)
		ended := &testPgTemplates{applyForTest: func(context.Context) {}}
		dead := ended.migrated(ctx, fixture.pg, fixture.maintenancePg)
		endTestPgSession(t, ctx, ended.owner)

		reapOrphanedTestPgDbsOnce = sync.Once{}
		reapOrphanedTestPgDbs(ctx)
		closePgConnection(ctx, awaitTestPgTemplateLock(ctx, dead))
		if testPgDbExists(ctx, dead) {
			t.Error("the sweep left the template of a dead owner")
		}
		if !testPgDbExists(ctx, live) {
			t.Error("the sweep took the template of a live owner")
		}
	})
}

// A live owner that lost its connection has the lock again before its next
// copy. A session on the template keeps every sweep off it meanwhile.
func TestTestPgTemplateOwnerTakesALostLockAgain(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		datname := fixture.migrated(ctx)
		guard := acquireTestPgDbLease(ctx, datname)
		defer closePgConnection(ctx, guard)
		endTestPgSession(t, ctx, fixture.templates.owner)
		if again := fixture.migrated(ctx); again != datname {
			t.Fatalf("the owner gave up its template %s for %s", datname, again)
		}
		endTestPgSession(t, ctx, guard)
		requireTestPgTemplateOwned(t, ctx, datname)
	})
}

// Where a sweep was faster, or is at it, the owner makes a new template.
func TestTestPgTemplateLostToASweepIsMadeAgain(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		taken := fixture.migrated(ctx)
		endTestPgSession(t, ctx, fixture.templates.owner)
		reapTestPgTemplate(ctx, taken)
		second := fixture.migrated(ctx)
		if second == taken {
			t.Fatal("the owner still copies a template that a sweep took")
		}
		requireTestPgTemplateOwned(t, ctx, second)

		endTestPgSession(t, ctx, fixture.templates.owner)
		sweep := awaitTestPgTemplateLock(ctx, second)
		defer closePgConnection(ctx, sweep)
		third := fixture.migrated(ctx)
		if third == second {
			t.Fatal("the owner still copies a template that a sweep is about to drop")
		}
		requireTestPgTemplateOwned(t, ctx, third)
	})
}

// The owner replaces its template at half the orphan age, ahead of the sweeps
// of older checkouts, and keeps nothing of the aged one.
func TestTestPgTemplateReplacementEndsTheAgedOne(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		aged := fixture.migrated(ctx)
		agedOwner := fixture.templates.owner
		fixture.templates.createTime = fixture.templates.createTime.Add(-testPgDbOrphanAge / 2)
		datname := fixture.migrated(ctx)
		if datname == aged || testPgDbExists(ctx, aged) {
			t.Fatalf("the aged template %s was not replaced, now %s", aged, datname)
		}
		if !agedOwner.IsClosed() {
			t.Fatal("the session that held the aged template's lock is still open")
		}
		requireTestPgTemplateOwned(t, ctx, datname)
	})
}

// No one copies a template whose migrations failed, nor the aged one it was to
// replace: the process gives both up while it lives on.
func TestTestPgTemplateOfFailedMigrationsIsLeftToTheSweep(t *testing.T) {
	runWithTestPgTemplateFixture(t, func(t testing.TB, ctx context.Context, fixture *testPgTemplateFixture) {
		aged := fixture.migrated(ctx)
		fixture.templates.createTime = fixture.templates.createTime.Add(-testPgDbOrphanAge / 2)
		unfinished := ""
		failure := errors.New("the migrations failed")
		fixture.templates.applyForTest = func(ctx context.Context) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, `SELECT current_database()`).Scan(&unfinished))
			})
			panic(failure)
		}
		func() {
			defer func() {
				if err, ok := recover().(error); !ok || !errors.Is(err, failure) {
					t.Fatalf("CONTROL FAILED: the migrations ended with %v", err)
				}
			}()
			fixture.migrated(ctx)
		}()
		for _, datname := range []string{unfinished, aged} {
			closePgConnection(ctx, awaitTestPgTemplateLock(ctx, datname))
			reapTestPgTemplate(ctx, datname)
			if testPgDbExists(ctx, datname) {
				t.Errorf("the template %s outlived the failed migrations and the reaper", datname)
			}
		}
	})
}

// A nested fixture finds the outer test's database configured. A lock taken
// there would be free to every other program's sweep, and its session would
// keep the outer test from dropping its database. The nested setup ends before
// it leases a Redis database, of which the server has few.
func TestTestPgTemplateLocksStayAtTheOutermostMaintenanceDatabase(t *testing.T) {
	(&TestEnv{}).Run(t, func(t testing.TB) {
		configured, nested := testPgTemplateMaintenance.Load().Database, ""
		enough := errors.New("the nested setup has its database")
		func() {
			defer func() {
				if err, ok := recover().(error); !ok || !errors.Is(err, enough) {
					t.Fatalf("CONTROL FAILED: the nested setup ended with %v", err)
				}
			}()
			(&TestEnv{beforeRedisLeaseForTest: func(context.Context, string) {
				nested = testPgTemplateMaintenance.Load().Database
				panic(enough)
			}}).setup()
		}()
		if _, ok := parseTestPgDbName(configured); ok || nested != configured {
			t.Fatalf("the locks of templates are at %s, in a nested fixture at %s", configured, nested)
		}
	})
}
