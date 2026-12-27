package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// The coordinator's database, for a test that reads or writes leases itself.
func newTestRedisLeaseCoordinator(t *testing.T) *redis.Client {
	t.Helper()
	authority, password, _ := testRedisLeaseConfig(t)
	options := &redis.Options{
		Addr:     authority,
		Password: password,
		DB:       testRedisLeaseCoordinatorDb,
	}
	configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(5*time.Second).DialContext)
	client := redis.NewClient(options)
	t.Cleanup(func() { client.Close() })
	return client
}

// A line and leases under names of their own: no other process waits in it, and no database stands behind a lease.
type testRedisLeaseLine struct {
	t      *testing.T
	ctx    context.Context
	client *redis.Client
	prefix string
	leases []string
}

// Every lease of the line is held at first.
func newTestRedisLeaseLine(t *testing.T, leaseCount int) *testRedisLeaseLine {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	self := &testRedisLeaseLine{
		t:      t,
		ctx:    ctx,
		client: newTestRedisLeaseCoordinator(t),
		prefix: "urnetwork:server-test:line-test:" + testRedisLeaseToken(),
	}
	for i := range leaseCount {
		self.leases = append(self.leases, fmt.Sprintf("%s:%d", self.prefix, i))
		if err := self.client.Set(ctx, self.leases[i], "holder", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		self.client.Del(context.Background(), append([]string{self.prefix + ":line", self.prefix + ":look"}, self.leases...)...)
	})
	return self
}

func (self *testRedisLeaseLine) waiter(name string, count int) *testRedisLeaseWaiter {
	return &testRedisLeaseWaiter{
		client:    self.client,
		lineKey:   self.prefix + ":line",
		lookKey:   self.prefix + ":look",
		leaseKeys: self.leases,
		owner:     name,
		count:     count,
		ttl:       time.Minute,
		goneAfter: time.Minute,
	}
}

func (self *testRedisLeaseLine) free(i int) {
	self.t.Helper()
	if err := self.client.Del(self.ctx, self.leases[i]).Err(); err != nil {
		self.t.Fatal(err)
	}
}

func (self *testRedisLeaseLine) expect(waiter *testRedisLeaseWaiter, want ...int) {
	self.t.Helper()
	taken, err := waiter.look(self.ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	if !slices.Equal(taken, want) {
		self.t.Fatalf("%s leased %v, want %v", waiter.owner, taken, want)
	}
	for _, i := range taken {
		if owner, err := self.client.Get(self.ctx, self.leases[i]).Result(); err != nil || owner != waiter.owner {
			self.t.Fatalf("lease %d is of %q (%v), want %q", i, owner, err, waiter.owner)
		}
	}
}

// On 2026-12-25 a setup waited its two minutes in vain while two that asked after it were served.
func TestRedisLeaseGoesToWhoAskedFirst(t *testing.T) {
	line := newTestRedisLeaseLine(t, 2)
	first, second := line.waiter("first", 1), line.waiter("second", 1)
	line.expect(first)
	line.expect(second)
	line.free(1)
	// the one free database is kept for the first, although the second looks before it
	line.expect(second)
	line.expect(first, 1)
	// a look repeated because its answer was lost finds the same lease and takes no other
	line.free(0)
	line.expect(first, 1)
	line.expect(second, 0)
}

// Two setups that each held one database and waited for a second would wait for each other.
func TestRedisLeaseOfSeveralIsTakenAtOnce(t *testing.T) {
	line := newTestRedisLeaseLine(t, 3)
	pair, single := line.waiter("pair", 2), line.waiter("single", 1)
	line.expect(pair)
	line.expect(single)
	line.free(0)
	line.expect(pair)
	if count, err := line.client.Exists(line.ctx, line.leases[0]).Result(); err != nil || count != 0 {
		t.Fatalf("a setup that needs two databases holds one while it waits: %d, %v", count, err)
	}
	line.expect(single)
	line.free(2)
	line.expect(single)
	line.expect(pair, 0, 2)
	line.expect(single)
	line.free(1)
	line.expect(single, 1)
}

// A setup whose process ended, or that gave up, holds up nobody; one that was only slow has its place still.
func TestRedisLeaseLineDropsWhoLeft(t *testing.T) {
	line := newTestRedisLeaseLine(t, 1)
	first, second := line.waiter("first", 1), line.waiter("second", 1)
	awaitFirstGone := func() {
		t.Helper()
		second.goneAfter = time.Millisecond
		defer func() { second.goneAfter = time.Minute }()
		for {
			line.expect(second)
			err := line.client.ZScore(line.ctx, first.lineKey, "1:first").Err()
			if errors.Is(err, redis.Nil) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	line.expect(first)
	line.expect(second)
	awaitFirstGone()
	line.expect(first)
	line.free(0)
	line.expect(second)
	line.expect(first, 0)

	third := line.waiter("third", 1)
	line.expect(second)
	line.expect(third)
	second.leave()
	line.free(0)
	line.expect(third, 0)
}

// The Redis databases are few and shared by every test process on the host, and on a loaded one the Postgres database
// takes minutes to make and to drop: on 2026-12-25 fifteen of twenty processes held one meanwhile, and the others' tests
// failed. A test holds its databases, and those for its instances, only from there to there.
func TestTestEnvHoldsNoRedisDatabaseWhilePostgresWorks(t *testing.T) {
	coordinator := newTestRedisLeaseCoordinator(t)
	fixture := func() *testEnvFixture {
		return testEnvFixtureRegisteredAt(testEnvFixtureDepth() - 1)
	}
	prepared, dropped := false, false
	owners := map[string]string{}
	env := &TestEnv{
		ApplyDbMigrations: true,
		RedisInstanceDbs:  1,
		beforeRedisLeaseForTest: func(ctx context.Context, datname string) {
			prepared = true
			if fixture().redisLease != nil || fixture().redisInstanceLeases != nil {
				t.Error("setup holds a redis database before it needs one")
			}
			Db(ctx, func(conn PgConn) {
				var current string
				Raise(conn.QueryRow(ctx, `SELECT current_database()`).Scan(&current))
				if current != datname {
					t.Errorf("setup leases its redis database on %s, before its own %s is ready", current, datname)
				}
			})
			if version := DbVersion(ctx); version != MigrationCount() {
				t.Errorf("setup leases its redis database at migration %d of %d", version, MigrationCount())
			}
		},
		beforePgDbDropForTest: func(ctx context.Context, _ string) {
			dropped = true
			for key, owner := range owners {
				value, err := coordinator.Get(ctx, key).Result()
				if err == nil && value == owner {
					t.Errorf("teardown still holds %s as it drops the postgres database", key)
				} else if err != nil && !errors.Is(err, redis.Nil) {
					t.Errorf("read %s: %v", key, err)
				}
			}
		},
	}
	env.Run(t, func(t testing.TB) {
		for _, lease := range append([]*testRedisDbLease{fixture().redisLease}, fixture().redisInstanceLeases...) {
			owners[lease.key] = lease.token
			if value, err := coordinator.Get(t.Context(), lease.key).Result(); err != nil || value != lease.token {
				t.Fatalf("%s is of %q (%v) while the test runs, want %q", lease.key, value, err, lease.token)
			}
		}
		if len(owners) != 2 {
			t.Fatalf("the test holds %d redis databases, want its own and one for an instance", len(owners))
		}
		// not given back here: the environment's end does it
		Testing_LeaseRedisDb(t.Context(), t.Name())
		raised := testEnvRecoverRaised(func() { Testing_LeaseRedisDb(t.Context(), t.Name()) })
		if !strings.Contains(fmt.Sprint(raised), "RedisInstanceDbs") {
			t.Fatalf("a database beyond those leased at the start raised %v, want a refusal", raised)
		}
	})
	if !prepared || !dropped {
		t.Fatalf("the environment ran without its hooks: %t, %t", prepared, dropped)
	}
}

// A setup that gets no Redis database has made its Postgres database by then, and drops it.
func TestTestEnvSetupFailureDropsItsPostgresDatabase(t *testing.T) {
	if err := preflightTestEnvironment(probeTestEnvironmentService); err != nil {
		t.Fatalf("local integration test preflight: %v", err)
	}
	depth := testEnvFixtureDepth()
	made := ""
	exists := func(ctx context.Context) (exists bool) {
		Db(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, made).Scan(&exists))
		})
		return exists
	}
	raised := testEnvRecoverRaised(func() {
		(&TestEnv{
			beforeRedisLeaseForTest: func(ctx context.Context, datname string) {
				made = datname
				if !exists(ctx) {
					t.Errorf("%s is not made before the redis lease", datname)
				}
				panic(errors.New("no redis database came free"))
			},
		}).setup()
	})
	if made == "" || !strings.Contains(fmt.Sprint(raised), "no redis database came free") {
		t.Fatalf("setup raised %v with the database %q", raised, made)
	}
	if exists(t.Context()) {
		t.Fatalf("the failed setup left %s behind", made)
	}
	if left := testEnvFixtureDepth() - depth; left != 0 {
		t.Fatalf("the failed setup left %d fixtures", left)
	}
}
