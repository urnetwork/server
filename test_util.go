package server

import (
	"context"
	"testing"
	// "time"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/glog"
	"gopkg.in/yaml.v3"
)

// each test runs with its own postgres and redis db
// the database is dropped at the end of the test

const (
	testRedisLeaseCoordinatorDb     = 0
	testRedisLeaseTtl               = 15 * time.Minute
	testRedisLeaseWait              = 25 * time.Millisecond
	testRedisLeaseReleasedMarkerTtl = time.Minute
	testRedisLeaseRetryTimeout      = 2 * time.Minute
	testRedisLeaseRetryMinWait      = 100 * time.Millisecond
	testRedisLeaseRetryMaxWait      = 5 * time.Second
	testEnvironmentProbeTimeout     = 3 * time.Second
	// Setup's wait for a free logical database. Past it, setup fails and names
	// every holder instead of waiting without a word.
	testRedisLeaseAcquireBound = 2 * time.Minute
	// How often a waiting setup looks for holders whose process has ended.
	testRedisLeaseInspectInterval = time.Second
	// A setup that has not looked for this long has left the line.
	testRedisLeaseWaiterGoneAfter = 5 * time.Second
)

// Frees the database of a holder whose process has ended, for the first in
// line, only while the key still holds exactly the observed holder.
const testRedisLeaseReclaimScript = `
	if redis.call("get", KEYS[1]) == ARGV[1] then
		return redis.call("del", KEYS[1])
	end
	return 0
`

// Env-overridable so a scratch exhaustion check need not wait two minutes.
func testRedisLeaseAcquireTimeout() time.Duration {
	if v := os.Getenv("WARP_TEST_REDIS_LEASE_WAIT_SECONDS"); v != "" {
		if seconds, err := strconv.Atoi(v); err == nil && 0 < seconds {
			return time.Duration(seconds) * time.Second
		}
	}
	return testRedisLeaseAcquireBound
}

func testRedisLeaseKey(db int) string {
	return fmt.Sprintf("urnetwork:server-test:redis-db-lease:%d", db)
}

const testRedisLeaseOwnerVersion = 2

// The lease value setup writes. Every lease script compares it as an opaque
// owner token; a waiting setup reads it to name the holder. A process on the
// same boot, in the same PID namespace and of the same user can also tell from
// the process table whether the holder still runs (readTestProcessStat). Any
// other holder, including one written as a bare token, keeps its lease until it
// is released or expires.
type testRedisLeaseOwner struct {
	Version      int    `json:"v"`
	Token        string `json:"token"`
	Test         string `json:"test,omitempty"`
	Executable   string `json:"exe,omitempty"`
	Pid          int    `json:"pid"`
	Uid          int    `json:"uid"`
	StartTicks   uint64 `json:"start,omitempty"`
	BootId       string `json:"boot,omitempty"`
	PidNamespace string `json:"pidns,omitempty"`
	Host         string `json:"host,omitempty"`
	AcquiredAt   int64  `json:"at"`
}

// This process as a lease holder. Where the process table cannot be read the
// identity is incomplete, and no lease it holds is ever taken before it expires.
var testRedisLeaseLocalIdentity = sync.OnceValue(func() testRedisLeaseOwner {
	identity := testRedisLeaseOwner{
		Version:    testRedisLeaseOwnerVersion,
		Executable: filepath.Base(os.Args[0]),
		Pid:        os.Getpid(),
		Uid:        os.Getuid(),
	}
	identity.Host, _ = os.Hostname()
	identity.BootId, identity.PidNamespace = testProcessBoot()
	if _, start, err := readTestProcessStat(identity.Pid); err == nil {
		identity.StartTicks = start
	}
	return identity
})

func newTestRedisLeaseOwner(token string, test string) string {
	owner := testRedisLeaseLocalIdentity()
	owner.Token = token
	owner.Test = test
	owner.AcquiredAt = NowUtc().UnixMilli()
	wire, err := json.Marshal(owner)
	Raise(err)
	return string(wire)
}

func parseTestRedisLeaseOwner(value string) (testRedisLeaseOwner, bool) {
	var owner testRedisLeaseOwner
	if !strings.HasPrefix(value, "{") || json.Unmarshal([]byte(value), &owner) != nil ||
		owner.Version != testRedisLeaseOwnerVersion || owner.Pid <= 0 {
		return testRedisLeaseOwner{}, false
	}
	return owner, true
}

// Reports whether the holder's process has ended. Only a holder recorded on
// this boot, in this PID namespace and by this user is checked: its process is
// then visible here, and a reused PID has another start time.
func (self testRedisLeaseOwner) ended(local testRedisLeaseOwner) bool {
	if self.BootId == "" || self.PidNamespace == "" || self.StartTicks == 0 ||
		self.BootId != local.BootId || self.PidNamespace != local.PidNamespace || self.Uid != local.Uid {
		return false
	}
	state, start, err := readTestProcessStat(self.Pid)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	return start != self.StartTicks || state == 'Z' || state == 'X'
}

// Names every candidate's holder for a setup that could not lease one.
func describeTestRedisLeaseHolders(client *redis.Client, candidates []int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := NowUtc()
	holders := make([]string, 0, len(candidates))
	for _, db := range candidates {
		key := testRedisLeaseKey(db)
		value, err := client.Get(ctx, key).Result()
		if errors.Is(err, redis.Nil) {
			holders = append(holders, fmt.Sprintf("db %d free", db))
			continue
		}
		if err != nil {
			holders = append(holders, fmt.Sprintf("db %d unreadable (%v)", db, err))
			continue
		}
		expires := "unknown"
		if ttl, err := client.PTTL(ctx, key).Result(); err == nil && 0 < ttl {
			expires = ttl.Round(time.Second).String()
		}
		owner, ok := parseTestRedisLeaseOwner(value)
		if !ok {
			pid, _, _ := strings.Cut(value, "-")
			holders = append(holders, fmt.Sprintf("db %d by pid %s (no owner record, expires in %s)", db, pid, expires))
			continue
		}
		test := owner.Test
		if test == "" {
			test = "a fixture of " + owner.Executable
		}
		holders = append(holders, fmt.Sprintf(
			"db %d by %s (pid %d on %s, asked for %s ago, expires in %s)",
			db, test, owner.Pid, owner.Host, now.Sub(time.UnixMilli(owner.AcquiredAt)).Round(time.Second), expires,
		))
	}
	return strings.Join(holders, "; ")
}

// The coordinator client auto-retries a command whose response was lost on a
// broken connection (go-redis MaxRetries), so the release script must be
// idempotent: the first executed-but-unacknowledged attempt deletes the lease
// key and leaves a released marker (KEYS[2], expiring), and the retried
// attempt reports success through the marker instead of misreading its own
// deletion as a lost lease. 1 = released, 2 = already released by this token,
// -1 = another token owns the lease, 0 = lease key gone.
const testRedisLeaseReleaseScript = `
	if redis.call("get", KEYS[1]) == ARGV[1] then
		redis.call("del", KEYS[1])
		redis.call("set", KEYS[2], "1", "px", ARGV[2])
		return 1
	end
	if redis.call("get", KEYS[2]) == "1" then
		return 2
	end
	if redis.call("exists", KEYS[1]) == 1 then
		return -1
	end
	return 0
`

type testRedisDbLease struct {
	client      *redis.Client
	db          int
	key         string
	releasedKey string
	token       string
	renewCancel context.CancelFunc
	renewDone   chan struct{}
	renewLock   sync.Mutex
	renewErr    error
	releaseOnce sync.Once
}

func testRedisDbCandidates(databaseCount int, reservedDb int, offset int) []int {
	if databaseCount <= 1 {
		return nil
	}

	candidateCount := databaseCount - 1
	start := offset % candidateCount
	if start < 0 {
		start += candidateCount
	}

	candidates := make([]int, 0, candidateCount)
	for i := 0; i < candidateCount; i += 1 {
		db := 1 + (start+i)%candidateCount
		if db != reservedDb {
			candidates = append(candidates, db)
		}
	}
	return candidates
}

// Retries only connection failures while an idempotent lease setup operation
// remains inside one bounded setup horizon.
func retryTestRedisLeaseConnectionOperation(
	ctx context.Context,
	operation func(context.Context) error,
) error {
	retryCtx, cancel := context.WithTimeout(ctx, testRedisLeaseRetryTimeout)
	defer cancel()
	backoff := &retryBackoff{
		retryMinTimeout: testRedisLeaseRetryMinWait,
		retryMaxTimeout: testRedisLeaseRetryMaxWait,
	}
	var lastErr error
	for {
		select {
		case <-retryCtx.Done():
			if lastErr == nil {
				return retryCtx.Err()
			}
			return fmt.Errorf(
				"redis test lease connection retry ended: %w",
				errors.Join(retryCtx.Err(), lastErr),
			)
		default:
		}

		err := operation(retryCtx)
		if err == nil {
			return nil
		}
		if !isRedisConnectionError(err) {
			return err
		}
		lastErr = err

		select {
		case <-retryCtx.Done():
			return fmt.Errorf(
				"redis test lease connection retry ended: %w",
				errors.Join(retryCtx.Err(), lastErr),
			)
		case <-time.After(backoff.NextRetryTimeout()):
		}
	}
}

func acquireTestRedisDbLease(
	ctx context.Context,
	authority string,
	password string,
	reservedDb int,
	token string,
	offset int,
	ttl time.Duration,
) *testRedisDbLease {
	return acquireTestRedisDbLeases(ctx, authority, password, reservedDb, token, offset, ttl, 1)[0]
}

// Leases count databases at one moment, or none: a setup never holds one while
// it waits for another. Setups are served in the order they asked.
func acquireTestRedisDbLeases(
	ctx context.Context,
	authority string,
	password string,
	reservedDb int,
	token string,
	offset int,
	ttl time.Duration,
	count int,
) []*testRedisDbLease {
	newClient := func() *redis.Client {
		options := &redis.Options{
			Addr:         authority,
			Password:     password,
			DB:           testRedisLeaseCoordinatorDb,
			DialTimeout:  5 * time.Second,
			ReadTimeout:  5 * time.Second,
			WriteTimeout: 5 * time.Second,
			// The bounded outer setup retry passes one deadline through every
			// internal command and dial attempt instead of letting one nested
			// retry extend beyond the setup horizon.
			ContextTimeoutEnabled: true,
		}
		configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(options.DialTimeout).DialContext)
		return redis.NewClient(options)
	}
	client := newClient()

	var config map[string]string
	err := retryTestRedisLeaseConnectionOperation(ctx, func(operationCtx context.Context) error {
		var operationErr error
		config, operationErr = client.ConfigGet(operationCtx, "databases").Result()
		return operationErr
	})
	if err != nil {
		client.Close()
		panic(fmt.Errorf("read redis logical database count: %w", err))
	}
	databaseCount, err := strconv.Atoi(config["databases"])
	if err != nil {
		client.Close()
		panic(fmt.Errorf("parse redis logical database count %q: %w", config["databases"], err))
	}
	candidates := testRedisDbCandidates(databaseCount, reservedDb, offset)
	if len(candidates) < count {
		client.Close()
		panic(fmt.Errorf(
			"redis has %d test databases besides coordinator db %d and reserved db %d, and the test needs %d",
			len(candidates),
			testRedisLeaseCoordinatorDb,
			reservedDb,
			count,
		))
	}
	waiter := &testRedisLeaseWaiter{
		client:    client,
		lineKey:   testRedisLeaseLineKey,
		lookKey:   testRedisLeaseLookKey,
		owner:     token,
		count:     count,
		ttl:       ttl,
		goneAfter: testRedisLeaseWaiterGoneAfter,
	}
	for _, db := range candidates {
		waiter.leaseKeys = append(waiter.leaseKeys, testRedisLeaseKey(db))
	}

	// Past the caller's deadline, name every holder rather than only the
	// deadline: a full pool otherwise looks like a hang.
	failWait := func(cause error) {
		waiter.leave()
		holders := describeTestRedisLeaseHolders(client, candidates)
		client.Close()
		panic(fmt.Errorf("wait for redis test database lease: %w; holders of the %d candidate databases: %s", cause, len(candidates), holders))
	}
	// A holder whose process has ended cannot release its lease.
	reclaim := func() {
		local := testRedisLeaseLocalIdentity()
		for _, db := range candidates {
			key := testRedisLeaseKey(db)
			value, err := client.Get(ctx, key).Result()
			if err != nil {
				continue
			}
			owner, ok := parseTestRedisLeaseOwner(value)
			if !ok || !owner.ended(local) {
				continue
			}
			reclaimed, err := client.Eval(ctx, testRedisLeaseReclaimScript, []string{key}, value).Int64()
			if err == nil && reclaimed == 1 {
				glog.Infof("[test]reclaimed redis test db %d from %s (pid %d), whose process has ended\n", db, owner.Test, owner.Pid)
			}
		}
	}
	var inspected time.Time

	for {
		var taken []int
		err := retryTestRedisLeaseConnectionOperation(ctx, func(operationCtx context.Context) error {
			var operationErr error
			taken, operationErr = waiter.look(operationCtx)
			return operationErr
		})
		if err != nil {
			if ctx.Err() != nil {
				failWait(ctx.Err())
			}
			waiter.leave()
			client.Close()
			panic(fmt.Errorf("lease a redis test db: %w", err))
		}
		if 0 < len(taken) {
			leases := []*testRedisDbLease{}
			for _, i := range taken {
				if 0 < len(leases) {
					client = newClient()
				}
				lease := &testRedisDbLease{
					client:      client,
					db:          candidates[i],
					key:         waiter.leaseKeys[i],
					releasedKey: fmt.Sprintf("urnetwork:server-test:redis-db-lease-released:%d:%s", candidates[i], token),
					token:       token,
				}
				lease.startRenewal(ttl)
				leases = append(leases, lease)
			}
			return leases
		}

		if testRedisLeaseInspectInterval <= time.Since(inspected) {
			inspected = time.Now()
			reclaim()
		}

		select {
		case <-ctx.Done():
			failWait(ctx.Err())
		case <-time.After(testRedisLeaseWait):
		}
	}
}

func testRedisLeaseRenewInterval(ttl time.Duration) time.Duration {
	return max(time.Millisecond, ttl/3)
}

func (self *testRedisDbLease) startRenewal(ttl time.Duration) {
	renewCtx, renewCancel := context.WithCancel(context.Background())
	self.renewCancel = renewCancel
	self.renewDone = make(chan struct{})

	go func() {
		defer close(self.renewDone)

		const renewIfOwned = `
			if redis.call("get", KEYS[1]) == ARGV[1] then
				return redis.call("pexpire", KEYS[1], ARGV[2])
			end
			return 0
		`
		ticker := time.NewTicker(testRedisLeaseRenewInterval(ttl))
		defer ticker.Stop()

		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				renewed, err := self.client.Eval(
					renewCtx,
					renewIfOwned,
					[]string{self.key},
					self.token,
					max(int64(1), ttl.Milliseconds()),
				).Int64()
				if err != nil {
					if renewCtx.Err() != nil {
						return
					}
					self.setRenewError(fmt.Errorf("renew redis test db %d lease: %w", self.db, err))
					return
				}
				if renewed != 1 {
					self.setRenewError(fmt.Errorf("lost redis test db %d lease while test was active", self.db))
					return
				}
			}
		}
	}()
}

func (self *testRedisDbLease) setRenewError(err error) {
	self.renewLock.Lock()
	defer self.renewLock.Unlock()
	self.renewErr = err
}

func (self *testRedisDbLease) renewalError() error {
	self.renewLock.Lock()
	defer self.renewLock.Unlock()
	return self.renewErr
}

// Releases at most once: an abandoned fixture's lease may already have been
// handed back, and its database leased since by another test.
func (self *testRedisDbLease) release(ctx context.Context) {
	self.releaseOnce.Do(func() {
		self.releaseOnceNow(ctx)
	})
}

func (self *testRedisDbLease) releaseOnceNow(ctx context.Context) {
	self.renewCancel()
	<-self.renewDone

	released, releaseErr := self.client.Eval(
		ctx,
		testRedisLeaseReleaseScript,
		[]string{self.key, self.releasedKey},
		self.token,
		testRedisLeaseReleasedMarkerTtl.Milliseconds(),
	).Int64()
	closeErr := self.client.Close()
	Raise(self.renewalError())
	Raise(releaseErr)
	switch released {
	case 1, 2:
	case -1:
		panic(fmt.Errorf("redis test db %d lease was owned by another process during release", self.db))
	default:
		panic(fmt.Errorf("redis test db %d lease was not owned during release", self.db))
	}
	Raise(closeErr)
}

// Holds the connection coordinates needed before an integration test may
// create disposable PostgreSQL databases or lease logical Redis databases.
type testEnvironmentConfiguration struct {
	postgresAuthority string
	postgresUser      string
	postgresPassword  string
	postgresDatabase  string
	redisAuthority    string
	redisPassword     string
	redisReservedDb   int
}

// Refuses an unset or non-local environment before any destructive test setup
// can resolve credentials or connect to a backing service.
func validateTestEnvironmentName() error {
	env, err := Env()
	if err != nil {
		return errors.New("WARP_ENV must be set to local")
	}
	if env != "local" {
		return fmt.Errorf("WARP_ENV must be local, got %q", env)
	}
	return nil
}

// Private portable services admit exact loopback authorities only after both
// explicit escape flags. Recheck after Go settings and resource resolution,
// before any probe, database creation, or Redis lease can touch a service.
func validatePrivatePortableTestAuthority(service string, authority string) error {
	if os.Getenv("WARP_TEST_ENV_PORTABLE_ROOT") == "" {
		return nil
	}
	if os.Getenv("WARP_TEST_ENV_USE_PORTABLE_RESOURCES") != "1" ||
		os.Getenv("WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES") != "1" {
		return errors.New("a private portable root requires both portable service flags")
	}
	expected := os.Getenv("WARP_TEST_ENV_PORTABLE_" + strings.ToUpper(service) + "_AUTHORITY")
	host, port, err := net.SplitHostPort(expected)
	portNumber, portErr := strconv.Atoi(port)
	if err != nil || host != "127.0.0.1" || portErr != nil || portNumber < 1 || portNumber > 65535 || strconv.Itoa(portNumber) != port {
		return fmt.Errorf("private portable %s requires an explicit loopback host and port", service)
	}
	if authority != expected {
		return fmt.Errorf("%s authority differs from the private portable endpoint", service)
	}
	if os.Getenv("WARP_TEST_ENV_PORTABLE_POSTGRES_AUTHORITY") == os.Getenv("WARP_TEST_ENV_PORTABLE_REDIS_AUTHORITY") {
		return errors.New("private portable services require distinct endpoints")
	}
	return nil
}

// Loads only the Redis fixture used by lease integration tests that do not
// create a PostgreSQL database.
func loadTestRedisLeaseConfiguration() (
	configuration testEnvironmentConfiguration,
	returnErr error,
) {
	if err := validateTestEnvironmentName(); err != nil {
		return configuration, err
	}
	redisResource, err := Vault.SimpleResource("redis.yml")
	if err != nil {
		return configuration, fmt.Errorf("required vault resource redis.yml: %w", err)
	}
	defer func() {
		if value := recover(); value != nil {
			returnErr = fmt.Errorf("invalid local redis test resource: %v", value)
		}
	}()
	configuration.redisAuthority = redisResource.RequireString("authority")
	configuration.redisPassword = redisResource.RequireString("password")
	configuration.redisReservedDb = redisResource.RequireInt("db")
	if err := validatePrivatePortableTestAuthority("redis", configuration.redisAuthority); err != nil {
		return configuration, err
	}
	if redisResource.RequireBool("cluster") {
		return configuration, errors.New("local tests require logical redis databases, not a redis cluster")
	}
	host, _, err := net.SplitHostPort(configuration.redisAuthority)
	if err != nil {
		return configuration, fmt.Errorf("invalid redis authority: %w", err)
	}
	if expectedHost := os.Getenv("BRINGYOUR_REDIS_HOSTNAME"); expectedHost != "" && host != expectedHost {
		return configuration, fmt.Errorf(
			"redis authority host %q does not match configured local host %q",
			host,
			expectedHost,
		)
	}
	return configuration, nil
}

// Converts resource parser panics into one non-retryable preflight error. The
// returned error names resources and keys but never includes credential values.
func loadTestEnvironmentConfiguration() (
	configuration testEnvironmentConfiguration,
	returnErr error,
) {
	if err := validateTestEnvironmentName(); err != nil {
		return configuration, err
	}

	pgResource, err := Vault.SimpleResource(DefaultPgVaultResourceName)
	if err != nil {
		return configuration, fmt.Errorf("required vault resource %s: %w", DefaultPgVaultResourceName, err)
	}
	redisResource, err := Vault.SimpleResource("redis.yml")
	if err != nil {
		return configuration, fmt.Errorf("required vault resource redis.yml: %w", err)
	}
	dbConfigResource, err := Config.SimpleResource(DefaultPgConfigResourceName)
	if err != nil {
		return configuration, fmt.Errorf("required config resource %s: %w", DefaultPgConfigResourceName, err)
	}
	redisConfigResource, err := Config.SimpleResource("redis.yml")
	if err != nil {
		return configuration, fmt.Errorf("required config resource redis.yml: %w", err)
	}

	defer func() {
		if value := recover(); value != nil {
			returnErr = fmt.Errorf("invalid local integration test resource: %v", value)
		}
	}()
	configuration.postgresAuthority = pgResource.RequireString("authority")
	configuration.postgresUser = pgResource.RequireString("user")
	configuration.postgresPassword = pgResource.RequireString("password")
	configuration.postgresDatabase = pgResource.RequireString("db")
	configuration.redisAuthority = redisResource.RequireString("authority")
	configuration.redisPassword = redisResource.RequireString("password")
	configuration.redisReservedDb = redisResource.RequireInt("db")
	if redisResource.RequireBool("cluster") {
		return configuration, errors.New("local tests require logical redis databases, not a redis cluster")
	}
	dbConfigResource.RequireInt("min_connections")
	dbConfigResource.RequireInt("max_connections")
	redisConfigResource.RequireInt("min_connections")
	redisConfigResource.RequireInt("max_connections")
	services := []struct {
		name         string
		authority    string
		expectedHost string
	}{
		{
			name:         "postgres",
			authority:    configuration.postgresAuthority,
			expectedHost: os.Getenv("BRINGYOUR_POSTGRES_HOSTNAME"),
		},
		{
			name:         "redis",
			authority:    configuration.redisAuthority,
			expectedHost: os.Getenv("BRINGYOUR_REDIS_HOSTNAME"),
		},
	}
	for _, service := range services {
		if err := validatePrivatePortableTestAuthority(service.name, service.authority); err != nil {
			return configuration, err
		}
		host, _, err := net.SplitHostPort(service.authority)
		if err != nil {
			return configuration, fmt.Errorf("invalid %s authority: %w", service.name, err)
		}
		if service.expectedHost != "" && host != service.expectedHost {
			return configuration, fmt.Errorf(
				"%s authority host %q does not match configured local host %q",
				service.name,
				host,
				service.expectedHost,
			)
		}
	}
	if os.Getenv("WARP_TEST_ENV_PORTABLE_ROOT") != "" {
		maintenance, err := Vault.SimpleResource(MaintenancePgVaultResourceName)
		if err != nil {
			return configuration, errors.New("private portable PostgreSQL maintenance resource is required")
		}
		for _, key := range []string{"authority", "user", "password", "db"} {
			if maintenance.RequireString(key) != pgResource.RequireString(key) {
				return configuration, errors.New("PostgreSQL maintenance resource differs from its private application resource")
			}
		}
	}
	return configuration, nil
}

// Uses the files-first Go resolver for local fixture connections. On Darwin the
// native resolver sends even /etc/hosts lookups through mDNSResponder, so an
// unrelated DNS reconfiguration can otherwise consume the short probe budget.
func newTestEnvironmentProbeResolver() *net.Resolver {
	return &net.Resolver{PreferGo: true}
}

// Keep the production PostgreSQL lookup budget even when a fixture replaces
// the native resolver. WithTimeout also preserves an earlier caller deadline.
func boundedTestEnvironmentLookup(lookup func(context.Context, string) ([]string, error)) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, host string) ([]string, error) {
		lookupCtx, cancel := context.WithTimeout(ctx, PgConnectTimeout)
		defer cancel()
		return lookup(lookupCtx, host)
	}
}

// Resolve the original fixture authority once before setup mutates anything.
// Every returned address is retained in pgx's ordered multi-host authority, so
// pinning does not discard an IPv4/IPv6 or other connection fallback. Only this
// private resource copy changes; production pools and net.DefaultResolver do not.
func resolveTestPgResource(ctx context.Context, source map[string]any, lookup func(context.Context, string) ([]string, error)) (map[string]any, error) {
	authority, ok := source["authority"].(string)
	if !ok {
		return nil, errors.New("local PostgreSQL fixture authority must be a string")
	}
	host, port, err := net.SplitHostPort(authority)
	portNumber, portErr := strconv.Atoi(port)
	if err != nil || host == "" || portErr != nil || portNumber < 1 || portNumber > 65535 {
		return nil, errors.New("invalid local PostgreSQL fixture authority")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	addresses := []string{host}
	if net.ParseIP(host) == nil {
		addresses, err = boundedTestEnvironmentLookup(lookup)(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve local PostgreSQL fixture authority: %w", err)
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("local PostgreSQL fixture authority resolved no addresses")
	}
	for _, address := range addresses {
		if net.ParseIP(address) == nil {
			return nil, errors.New("local PostgreSQL fixture resolver returned a non-IP address")
		}
	}
	pinnedAuthority := net.JoinHostPort(addresses[0], port)
	if len(addresses) > 1 {
		// pgx parses a list of bare IPs plus a port-only entry as ordered
		// hosts sharing one port. Unlike bracketed IPv6 host:port lists,
		// this survives net/url parsing. Verify the effective connection
		// graph below so a parser change cannot add a default host, reorder
		// addresses, or silently discard an IPv6/IPv4 fallback.
		pinnedAuthority = strings.Join(addresses, ",") + ",:" + port
	}
	parsed, err := pgx.ParseConfig("postgres://fixture:fixture@" + pinnedAuthority + "/fixture?sslmode=disable")
	if err != nil {
		return nil, fmt.Errorf("parse pinned local PostgreSQL fixture authority: %w", err)
	}
	if parsed.Host != addresses[0] || int(parsed.Port) != portNumber || len(parsed.Fallbacks) != len(addresses)-1 {
		return nil, errors.New("pinned local PostgreSQL fixture authority changed connection identity")
	}
	for index, fallback := range parsed.Fallbacks {
		if fallback.Host != addresses[index+1] || int(fallback.Port) != portNumber {
			return nil, errors.New("pinned local PostgreSQL fixture authority changed fallback identity")
		}
	}
	resolved := make(map[string]any, len(source))
	for key, value := range source {
		resolved[key] = value
	}
	resolved["authority"] = pinnedAuthority
	return resolved, nil
}

// Accepts injected network boundaries so the resolver behavior can be tested
// without depending on live services or the host resolver.
func probeTestEnvironmentServiceWithNetwork(
	ctx context.Context,
	serviceName string,
	configuration testEnvironmentConfiguration,
	lookupHost func(context.Context, string) ([]string, error),
	dialContext func(context.Context, string, string) (net.Conn, error),
) error {
	switch serviceName {
	case "postgres":
		postgresUrl := (&url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(configuration.postgresUser, configuration.postgresPassword),
			Host:     configuration.postgresAuthority,
			Path:     "/" + configuration.postgresDatabase,
			RawQuery: "sslmode=disable",
		}).String()
		connectionConfig, err := pgx.ParseConfig(postgresUrl)
		if err != nil {
			return fmt.Errorf("parse PostgreSQL test configuration: %w", err)
		}
		connectionConfig.LookupFunc = lookupHost
		connectionConfig.DialFunc = dialContext
		connection, err := pgx.ConnectConfig(ctx, connectionConfig)
		if err != nil {
			return fmt.Errorf("authenticate PostgreSQL test connection: %w", err)
		}
		defer connection.Close(ctx)
		var canCreateDatabase bool
		if err := connection.QueryRow(
			ctx,
			"SELECT rolcreatedb FROM pg_roles WHERE rolname = current_user",
		).Scan(&canCreateDatabase); err != nil {
			return fmt.Errorf("read PostgreSQL test role: %w", err)
		}
		if !canCreateDatabase {
			return errors.New("PostgreSQL test role lacks CREATEDB")
		}
		return nil
	case "redis":
		client := redis.NewClient(&redis.Options{
			Addr:                  configuration.redisAuthority,
			Password:              configuration.redisPassword,
			DB:                    testRedisLeaseCoordinatorDb,
			ContextTimeoutEnabled: true,
			Dialer:                dialContext,
		})
		defer client.Close()
		redisConfig, err := client.ConfigGet(ctx, "databases").Result()
		if err != nil {
			return fmt.Errorf("authenticate and read Redis logical databases: %w", err)
		}
		databaseCount, err := strconv.Atoi(redisConfig["databases"])
		if err != nil {
			return fmt.Errorf("parse Redis logical database count: %w", err)
		}
		if len(testRedisDbCandidates(databaseCount, configuration.redisReservedDb, 0)) == 0 {
			return fmt.Errorf(
				"Redis has no test database besides coordinator db %d and reserved db %d",
				testRedisLeaseCoordinatorDb,
				configuration.redisReservedDb,
			)
		}
		return nil
	default:
		return fmt.Errorf("unknown test environment service %q", serviceName)
	}
}

// Authenticates and checks the exact read-only capabilities setup needs before
// it can safely enter longer Redis operation retries or create a database.
// Both probes reach only the endpoints test-env.sh attested; without that
// attestation no fixture connection is attempted.
func probeTestEnvironmentService(
	ctx context.Context,
	serviceName string,
	configuration testEnvironmentConfiguration,
) error {
	guard := currentTestEnvDialGuard()
	if err := guard.requireAttested(); err != nil {
		return err
	}
	resolver := newTestEnvironmentProbeResolver()
	dialer := &net.Dialer{Resolver: resolver}
	return probeTestEnvironmentServiceWithNetwork(
		ctx,
		serviceName,
		configuration,
		guard.lookupFunc(serviceName, resolver.LookupHost),
		guard.wrapDial(serviceName, dialer.DialContext),
	)
}

// Returns the address used in diagnostics without exposing credentials.
func testEnvironmentServiceAuthority(
	serviceName string,
	configuration testEnvironmentConfiguration,
) string {
	switch serviceName {
	case "postgres":
		return configuration.postgresAuthority
	case "redis":
		return configuration.redisAuthority
	default:
		return "unknown"
	}
}

// Applies the same short connection budget to each dependency without
// consuming the Redis lease operation's two-minute transient retry horizon.
func preflightTestEnvironmentService(
	serviceName string,
	configuration testEnvironmentConfiguration,
	probe func(context.Context, string, testEnvironmentConfiguration) error,
) error {
	authority := testEnvironmentServiceAuthority(serviceName, configuration)
	ctx, cancel := context.WithTimeout(context.Background(), testEnvironmentProbeTimeout)
	err := probe(ctx, serviceName, configuration)
	cancel()
	if err != nil {
		return fmt.Errorf(
			"%s preflight failed at %s: %w; start ./local/run-local.sh",
			serviceName,
			authority,
			err,
		)
	}
	return nil
}

// Checks both backing services exactly once before flaky-test retries begin.
func preflightTestEnvironment(
	probe func(context.Context, string, testEnvironmentConfiguration) error,
) error {
	if err := testEnvironmentPoisoned(); err != nil {
		return err
	}
	configuration, err := loadTestEnvironmentConfiguration()
	if err != nil {
		return err
	}
	for _, serviceName := range []string{"postgres", "redis"} {
		if err := preflightTestEnvironmentService(serviceName, configuration, probe); err != nil {
			return err
		}
	}
	return nil
}

type TestEnv struct {
	ApplyDbMigrations bool
	Warmup            bool
	RerunCount        int
	RerunTimeout      time.Duration
	// How long before the test's deadline, its binary's -timeout, the context of each attempt's t ends, so that a wait
	// on it fails with what it waited for where the binary's own end prints goroutines alone. 0 leaves t's context as
	// it is, and so does a deadline nearer than twice this at the start.
	LastWordsTimeout time.Duration
	// How many logical Redis databases each attempt leases beside its own, for
	// Testing_LeaseRedisDb to hand out. They are leased together with its own.
	RedisInstanceDbs int

	// Runs the migrations of the template that this process's test databases are copies of (testPgDatabases), which the
	// first test to need a database makes for all of them: about 20 seconds on a loaded machine. A suite that times its
	// tests keeps them off that one's clock. It calls migrate once; nil runs them as they are.
	AroundTemplateMigrations func(migrate func())

	// Runs once the Postgres database is ready and no Redis database is leased.
	beforeRedisLeaseForTest func(context.Context, string)
	// Force an external sweep between lease release and the end of this
	// fixture's teardown, which leaves its database to be dropped.
	beforePgDbDropForTest func(context.Context, string)
}

// Cuts a freshly migrated test database over to each partitioned layout a
// URNETWORK_TEST_*_PARTITIONS switch asks for. TestEnv does so where it applies
// the migrations; a test that applies them itself calls it to keep the switches.
func Testing_ApplyPartitionSwitches(ctx context.Context) {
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

// testEnvTeardownBound is how long a failed attempt waits for teardown
// before abandoning it (see the comment at the teardown defer in Run).
// Env-overridable so the harness's own meta-test can exercise the abandon
// path without a 60s wait per attempt.
func testEnvTeardownBound() time.Duration {
	if v := os.Getenv("WARP_TEST_TEARDOWN_BOUND_SECONDS"); v != "" {
		if seconds, err := strconv.Atoi(v); err == nil && 0 < seconds {
			return time.Duration(seconds) * time.Second
		}
	}
	return 60 * time.Second
}

// Restoring an abandoned fixture removes overrides and swaps pool pointers; it
// never waits on the attempt, so it finishes at once unless the process itself
// is wedged.
const testEnvAbandonRecoveryBound = 10 * time.Second

// The process-wide state one TestEnv setup redirected: the resource overrides
// it pushed and the shared clients it resets. An abandoned teardown can resume
// later, when those clients may belong to a later test, so once abandoned it
// no longer resets them. Abandoning never waits on the stuck teardown.
type testEnvFixture struct {
	abandoned atomic.Bool
	lock      sync.Mutex
	restores  []func()
	// The fixture's Redis database lease, and the phase of the teardown's one
	// flush of that database (testEnvRedisFlush*).
	redisLease *testRedisDbLease
	redisFlush atomic.Int32
	// The databases leased with it, and how many of them the test has taken.
	redisInstanceLeases    []*testRedisDbLease
	redisInstanceTakeCount int
}

const (
	testEnvRedisFlushPending = iota
	testEnvRedisFlushRunning
	testEnvRedisFlushDone
	testEnvRedisFlushWithdrawn
)

// The teardown flushes the leased database only if abandonment has not
// already withdrawn the flush.
func (self *testEnvFixture) beginRedisFlush() bool {
	return self.redisFlush.CompareAndSwap(testEnvRedisFlushPending, testEnvRedisFlushRunning)
}

func (self *testEnvFixture) finishRedisFlush() {
	self.redisFlush.Store(testEnvRedisFlushDone)
}

// Hands an abandoned fixture's lease back once no teardown flush can still
// reach its database: the flush finished, or had not begun and is withdrawn.
// The process Redis clients were reset first, so the attempt's goroutines no
// longer reach it either. A flush still running keeps the lease until the
// teardown resumes or the process ends.
func (self *testEnvFixture) releaseAbandonedRedisLease(testName string) {
	lease := self.redisLease
	if lease == nil {
		return
	}
	if !self.redisFlush.CompareAndSwap(testEnvRedisFlushPending, testEnvRedisFlushWithdrawn) &&
		self.redisFlush.Load() != testEnvRedisFlushDone {
		glog.Infof("[test_env]kept the redis test db %d lease of %s: its abandoned teardown is flushing it\n", lease.db, testName)
		return
	}
	defer func() {
		if failure := recover(); failure != nil {
			glog.Errorf("[test_env]release the redis test db %d lease of %s: %v\n", lease.db, testName, failure)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	self.releaseRedisLeases(ctx)
	glog.Infof("[test_env]released the redis test db %d lease of the abandoned teardown of %s\n", lease.db, testName)
}

// Gives back every database of the fixture that is not given back yet.
func (self *testEnvFixture) releaseRedisLeases(ctx context.Context) {
	if self.redisLease != nil {
		defer self.redisLease.release(ctx)
	}
	for _, lease := range self.redisInstanceLeases {
		defer lease.release(ctx)
	}
}

// The test whose setup is running, for the lease record other setups read.
var testEnvSetupTestName atomic.Pointer[string]

var testEnvFixtures struct {
	lock   sync.Mutex
	active []*testEnvFixture
}

func registerTestEnvFixture() *testEnvFixture {
	fixture := &testEnvFixture{}
	testEnvFixtures.lock.Lock()
	defer testEnvFixtures.lock.Unlock()
	testEnvFixtures.active = append(testEnvFixtures.active, fixture)
	return fixture
}

func unregisterTestEnvFixture(fixture *testEnvFixture) {
	testEnvFixtures.lock.Lock()
	defer testEnvFixtures.lock.Unlock()
	for i, active := range testEnvFixtures.active {
		if active == fixture {
			testEnvFixtures.active = append(testEnvFixtures.active[:i], testEnvFixtures.active[i+1:]...)
			return
		}
	}
}

func testEnvFixtureDepth() int {
	testEnvFixtures.lock.Lock()
	defer testEnvFixtures.lock.Unlock()
	return len(testEnvFixtures.active)
}

// The fixture a setup registered after the registry had depth entries, or nil
// for a setup that registers none.
func testEnvFixtureRegisteredAt(depth int) *testEnvFixture {
	testEnvFixtures.lock.Lock()
	defer testEnvFixtures.lock.Unlock()
	if depth < len(testEnvFixtures.active) {
		return testEnvFixtures.active[depth]
	}
	return nil
}

// Each restore removes its overrides at most once and never waits.
func (self *testEnvFixture) addRestore(restore func()) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.restores = append(self.restores, restore)
}

func (self *testEnvFixture) abandon() {
	self.abandoned.Store(true)
}

// Reports whether the fixture's teardown still owns the shared clients.
func (self *testEnvFixture) attached() bool {
	return !self.abandoned.Load()
}

func (self *testEnvFixture) restoreAll() {
	self.lock.Lock()
	restores := append([]func(){}, self.restores...)
	self.lock.Unlock()
	for i := len(restores) - 1; 0 <= i; i-- {
		restores[i]()
	}
}

// PgReset closes each pool under its lock, so a connection that an attempt's
// goroutine never releases would block every later session in the process.
// Detach both pools while attached and close them after, outside the locks.
func (self *testEnvFixture) resetPgPools() {
	for _, pool := range detachTestPgPools(self.attached) {
		pool.Close()
	}
}

// Swaps out each process pool while attached holds under that pool's lock, so
// later sessions open new pools from the resources current then. A later test
// opens its pools only after the abandonment that ends attached, so a resumed
// teardown cannot take them.
func detachTestPgPools(attached func() bool) []*pgxpool.Pool {
	detached := []*pgxpool.Pool{}
	for _, pool := range []*safePgPool{safePool, safeMaintenancePool} {
		pool.mutex.Lock()
		if attached() && pool.pool != nil {
			detached = append(detached, pool.pool)
			pool.pool = nil
		}
		pool.mutex.Unlock()
	}
	return detached
}

// An abandoned teardown may still hold, or wait on, anything it touched.
// Undo what its fixture redirected without waiting on any of that: remove the
// fixture's resource overrides, detach the process pools (closing them in the
// background, where a connection the attempt never releases blocks nothing
// else) and reset the Redis clients, so the next preflight sees the configured
// resources and the next setup opens fresh clients. If that cannot finish, the
// process is wedged, and every later preflight names the abandoning test.
func abandonTestEnvFixture(testName string, fixture *testEnvFixture, teardownBound time.Duration) {
	if fixture == nil {
		return
	}
	fixture.abandon()
	restored := make(chan any, 1)
	go func() {
		defer func() {
			restored <- recover()
		}()
		fixture.restoreAll()
		for _, pool := range detachTestPgPools(func() bool { return true }) {
			go pool.Close()
		}
		RedisReset()
		unregisterTestEnvFixture(fixture)
	}()
	recoveryBound := min(teardownBound, testEnvAbandonRecoveryBound)
	select {
	case failure := <-restored:
		if failure != nil {
			poisonTestEnvironment(testName, fmt.Errorf("restoring its fixture panicked: %v", failure))
			return
		}
		glog.Infof("[test_env]restored the process test environment after abandoning the teardown of %s\n", testName)
		fixture.releaseAbandonedRedisLease(testName)
	case <-time.After(recoveryBound):
		poisonTestEnvironment(testName, fmt.Errorf("restoring its fixture did not finish within %s", recoveryBound))
	}
}

var testEnvironmentPoison struct {
	lock   sync.Mutex
	reason error
}

// The first unrecoverable abandonment names the test for every later check.
func poisonTestEnvironment(testName string, cause error) {
	testEnvironmentPoison.lock.Lock()
	defer testEnvironmentPoison.lock.Unlock()
	if testEnvironmentPoison.reason == nil {
		testEnvironmentPoison.reason = fmt.Errorf("process poisoned by the abandoned teardown of %s: %w", testName, cause)
	}
	glog.Errorf("[test_env]%v\n", testEnvironmentPoison.reason)
}

func testEnvironmentPoisoned() error {
	testEnvironmentPoison.lock.Lock()
	defer testEnvironmentPoison.lock.Unlock()
	return testEnvironmentPoison.reason
}

func DefaultTestEnv() *TestEnv {
	// Release gates must expose the first assertion or panic; development
	// tests retain their existing retry defaults.
	rerunCount := 4
	switch os.Getenv("WARP_TEST_ENV_FAIL_FAST") {
	case "", "0":
	case "1":
		rerunCount = 0
	default:
		panic("WARP_TEST_ENV_FAIL_FAST must be 0 or 1")
	}
	return &TestEnv{
		ApplyDbMigrations: true,
		Warmup:            false,
		RerunCount:        rerunCount,
		RerunTimeout:      15 * time.Second,
	}
}

// Runs package tests inside one environment and tears it down before returning
// the status that the caller passes to os.Exit.
func runTestMain(setup func() func(), run func() int) int {
	teardown := setup()
	defer teardown()
	return run()
}

func testPgResourceForDatabase(pg map[string]any, database string) []byte {
	resource := make(map[string]any, len(pg))
	for key, value := range pg {
		resource[key] = value
	}
	resource["db"] = database
	wire, err := yaml.Marshal(resource)
	Raise(err)
	return wire
}

func pushTestPgResourcePair(pg, maintenancePg map[string]any, database, maintenanceDatabase string) func() {
	return pushTestPgResourcePairWithReset(pg, maintenancePg, database, maintenanceDatabase, PgReset)
}

func pushTestPgResourcePairWithReset(pg, maintenancePg map[string]any, database, maintenanceDatabase string, reset func()) func() {
	pop, _ := pushRestorableTestPgResourcePair(pg, maintenancePg, database, maintenanceDatabase, reset)
	return pop
}

// restore removes both overrides at most once and never waits; pop restores
// and then resets once. An abandoned teardown's recovery restores without
// joining a pop that is stuck in its reset.
func pushRestorableTestPgResourcePair(pg, maintenancePg map[string]any, database, maintenanceDatabase string, reset func()) (pop func(), restore func()) {
	pgWire := testPgResourceForDatabase(pg, database)
	maintenanceWire := testPgResourceForDatabase(maintenancePg, maintenanceDatabase)
	popPg := Vault.PushSimpleResource(DefaultPgVaultResourceName, pgWire)
	popMaintenance := func() {}
	restore = sync.OnceFunc(func() {
		defer popPg()
		popMaintenance()
	})
	constructed := false
	defer func() {
		if !constructed {
			restore()
		}
	}()
	popMaintenance = Vault.PushSimpleResource(MaintenancePgVaultResourceName, maintenanceWire)
	reset()
	constructed = true
	var once sync.Once
	return func() {
		once.Do(func() {
			// Restore both resources before invalidating their pools. PgReset
			// closes the pools sequentially: a late caller reopening the first
			// pool must already see the outer scope, not cache this scope again.
			// Defers retain restoration if reset panics; repeated cleanup is safe.
			defer reset()
			restore()
		})
	}, restore
}

func prepareResolvedTestPgResources(ctx context.Context, lookup func(context.Context, string) ([]string, error)) (pg, maintenancePg map[string]any, pop func(), err error) {
	pg, maintenancePg, pop, _, err = prepareRestorableResolvedTestPgResources(ctx, lookup, PgReset)
	return pg, maintenancePg, pop, err
}

func prepareRestorableResolvedTestPgResources(ctx context.Context, lookup func(context.Context, string) ([]string, error), reset func()) (pg, maintenancePg map[string]any, pop func(), restore func(), err error) {
	// Validate original hostname/portable authority before private endpoint
	// pinning. Rewritten literal resources are never authority attestation.
	if _, err = loadTestEnvironmentConfiguration(); err != nil {
		return nil, nil, nil, nil, err
	}
	// Parse returns raw YAML, while connection pools use RequireString's
	// template expansion. Snapshot those same effective values on a copy.
	snapshot := func(resource *SimpleResource) map[string]any {
		values := make(map[string]any)
		for key, value := range resource.Parse() {
			values[key] = value
		}
		for _, key := range []string{"authority", "user", "password", "db"} {
			values[key] = resource.RequireString(key)
		}
		return values
	}
	pg = snapshot(Vault.RequireSimpleResource(DefaultPgVaultResourceName))
	maintenancePg = pg
	if resource, resourceErr := Vault.SimpleResource(MaintenancePgVaultResourceName); resourceErr == nil {
		maintenancePg = snapshot(resource)
	}
	resolvedPg, err := resolveTestPgResource(ctx, pg, lookup)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var resolvedMaintenancePg map[string]any
	if maintenancePg["authority"] == pg["authority"] {
		resolvedMaintenancePg = make(map[string]any, len(maintenancePg))
		for key, value := range maintenancePg {
			resolvedMaintenancePg[key] = value
		}
		resolvedMaintenancePg["authority"] = resolvedPg["authority"]
	} else {
		resolvedMaintenancePg, err = resolveTestPgResource(ctx, maintenancePg, lookup)
		if err != nil {
			return nil, nil, nil, nil, err
		}
	}
	pop, restore = pushRestorableTestPgResourcePair(resolvedPg, resolvedMaintenancePg, pg["db"].(string), maintenancePg["db"].(string), reset)
	return resolvedPg, resolvedMaintenancePg, pop, restore, nil
}

// Redirect both application and direct-maintenance pools to one ephemeral
// test database. Production-shaped profiles define pg_maintenance.yml; if it
// remained pointed at the persistent database, migrations would run there
// while the test itself saw an empty temporary schema.
func pushTestPgResources(pg, maintenancePg map[string]any, database string) func() {
	return pushTestPgResourcePair(pg, maintenancePg, database, database)
}

// in each test file, `func TestMain(m *testing.M) {(&server.TestEnv{}).TestMain(m)}`
// https://pkg.go.dev/testing
func (self *TestEnv) TestMain(m *testing.M) {
	if err := preflightTestEnvironment(probeTestEnvironmentService); err != nil {
		fmt.Fprintf(os.Stderr, "local integration test preflight: %v\n", err)
		os.Exit(1)
		return
	}
	os.Exit(runTests(func() int {
		return runTestMain(self.setup, m.Run)
	}))
}

// Runs a test against disposable PostgreSQL and Redis state after validating
// the shared local dependencies once, outside the flaky-attempt loop.
func (self *TestEnv) Run(t *testing.T, callback func(t testing.TB)) {
	self.runWithSetup(
		t,
		callback,
		func() error {
			return preflightTestEnvironment(probeTestEnvironmentService)
		},
		self.setup,
	)
}

// Accepts injected lifecycle boundaries so retry mechanics can be tested
// hermetically without provisioning databases that those unit tests never use.
func (self *TestEnv) runWithSetup(
	t *testing.T,
	callback func(t testing.TB),
	preflight func() error,
	setup func() func(),
) {
	if self.RerunCount < 0 || self.RerunCount == int(^uint(0)>>1) {
		t.Fatalf("invalid test rerun count %d", self.RerunCount)
	}
	if err := preflight(); err != nil {
		t.Fatalf("local integration test preflight: %v", err)
	}
	n := self.RerunCount + 1
	failFast := os.Getenv("WARP_TEST_ENV_FAIL_FAST") == "1"
	if failFast {
		// Explicit fixture counts cannot bypass the protocol's attempt limit.
		n = 1
	}
	for i := 0; i < n; i += 1 {
		// Each attempt runs against a retryTB wrapper, so a failed assertion is
		// recorded locally instead of failing the real *testing.T (see retryTB).
		tb := &retryTB{TB: t, onlyAttempt: failFast}
		if deadline, ok := t.Deadline(); ok && 0 < self.LastWordsTimeout && 2*self.LastWordsTimeout < time.Until(deadline) {
			ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-self.LastWordsTimeout))
			t.Cleanup(cancel)
			tb.ctx = ctx
		}
		var panicValue any
		var panicStack []byte
		attemptReturned := false

		// Run each attempt in its own goroutine: tb.Fatal/FailNow (and assert.*,
		// which call FailNow) end a failed attempt with runtime.Goexit, which
		// can't be recovered. Inline, that Goexit would unwind and kill the whole
		// rerun loop; the child goroutine confines it to one attempt. The loop
		// blocks on done, then inspects the wrapper's failed/skipped state.
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() {
				// A panic (e.g. from Raise) is a failed attempt too. Capture it
				// so the final attempt can re-raise it on the test goroutine.
				if r := recover(); r != nil {
					panicValue = r
					panicStack = debug.Stack()
					tb.Fail()
				} else if !attemptReturned && !tb.Failed() && !tb.Skipped() {
					// A bare Goexit or compatibility panic(nil) is not a clean
					// return. Intentional Fatal and Skip already marked tb.
					panicValue = errors.New("test attempt exited without returning")
					panicStack = debug.Stack()
					tb.Fail()
				}
			}()
			fixtureDepth := testEnvFixtureDepth()
			testName := t.Name()
			teardown := func() func() {
				defer testEnvSetupTestName.Store(nil)
				testEnvSetupTestName.Store(&testName)
				return setup()
			}()
			fixture := testEnvFixtureRegisteredAt(fixtureDepth)
			defer endTestEnvAttempt(tb, teardown, fixture, failFast)
			defer testTxIoAudit(t.Name())()
			defer tb.runBeforeTeardown()
			callback(tb)
			attemptReturned = true
		}()
		<-done
		tb.completeAttempt()

		// A clean Skip is intentional. It cannot erase an earlier assertion,
		// teardown failure, or late failure from this attempt.
		if tb.Skipped() && !tb.Failed() {
			t.SkipNow()
			return
		}
		if !tb.Failed() {
			if 0 < i {
				glog.Infof("[flaky]test passed iteration[%d/%d]", i+1, n)
			}
			return
		}
		if panicValue == nil {
			glog.Infof("[flaky]test failed iteration[%d/%d] (assertion failure, see test log)", i+1, n)
		} else {
			glog.Infof(
				"[flaky]test failed iteration[%d/%d] err = %v\n%s",
				i+1,
				n,
				panicValue,
				panicStack,
			)
		}
		if i+1 < n {
			select {
			case <-time.After(self.RerunTimeout):
			}
			continue
		}
		// Out of reruns: surface the failure on the test goroutine so the real
		// *testing.T fails (re-raising the original panic if there was one).
		if panicValue != nil {
			t.Fatalf("panic after %d attempts: %v\n%s", n, panicValue, panicStack)
		}
		t.FailNow()
	}
}

// Ends an attempt's environment.
func endTestEnvAttempt(tb testing.TB, teardown func(), fixture *testEnvFixture, failFast bool) {
	// Teardown can block forever when the attempt failed an
	// assertion while sibling goroutines it spawned still hold
	// pool connections: FailNow's Goexit runs these defers LIFO,
	// so teardown's pgxpool Close() waits on connections whose
	// owner goroutines were never joined, the attempt never
	// ends, and the whole package hangs to its timeout instead of
	// reporting the failure (cost two 1h+ CI runs before it was
	// found). Bound the wait: a teardown that cannot complete is
	// abandoned loudly so the failure itself gets reported; the
	// leaked attempt goroutines die with the test process.
	teardownDone := make(chan struct{})
	go func() {
		defer close(teardownDone)
		teardownReturned := false
		defer func() {
			if !teardownReturned {
				tb.Error("test environment teardown exited without returning")
			}
		}()
		teardown()
		teardownReturned = true
	}()
	teardownBound := testEnvTeardownBound()
	select {
	case <-teardownDone:
	case <-time.After(teardownBound):
		glog.Errorf("[test_env]teardown blocked >%s (attempt goroutines still holding env resources); abandoning teardown so the failure can report\n", teardownBound)
		if failFast {
			tb.Errorf("release test environment abandoned teardown after %s", teardownBound)
		}
		abandonTestEnvFixture(tb.Name(), fixture, teardownBound)
	}
}

// Gives a test its own disposable PostgreSQL and Redis state until the test and every Cleanup it registers from here on
// are over, in one attempt. For a test that keeps its *testing.T, with subtests or fixtures that take one; every other
// test calls Run. Call it first, and not inside Run.
func (self *TestEnv) Start(t *testing.T) {
	t.Helper()
	if err := preflightTestEnvironment(probeTestEnvironmentService); err != nil {
		t.Fatalf("local integration test preflight: %v", err)
	}
	fixtureDepth := testEnvFixtureDepth()
	testName := t.Name()
	teardown := func() func() {
		defer testEnvSetupTestName.Store(nil)
		testEnvSetupTestName.Store(&testName)
		return self.setup()
	}()
	fixture := testEnvFixtureRegisteredAt(fixtureDepth)
	t.Cleanup(func() {
		endTestEnvAttempt(t, teardown, fixture, os.Getenv("WARP_TEST_ENV_FAIL_FAST") == "1")
	})
	t.Cleanup(testTxIoAudit(testName))
}

// retryTB wraps a *testing.T (via testing.TB) so a failed assertion in a rerun
// iteration is recorded locally instead of failing the parent test. Embedding
// testing.TB promotes its unexported private() method, satisfying the interface;
// the methods below override the embedded ones so failure/skip state never
// propagates. Other methods (Log, Helper, Name, ...) fall through to *testing.T.
type retryTB struct {
	testing.TB
	// No rerun follows this attempt whatever it returns (fail-fast).
	onlyAttempt bool
	// ends LastWordsTimeout before the test's deadline; nil for the wrapped test's own
	ctx             context.Context
	stateLock       sync.Mutex
	failed          bool
	skipped         bool
	attemptEnded    bool
	beforeTeardowns []func()
}

// Runs end once the attempt's callback is over, by any way out of it, and before its environment goes: for a fixture
// that still reads the environment's stores as it closes, which a Cleanup, run after Run returns, cannot. The last
// registered runs first, as a Cleanup's does.
func (self *retryTB) BeforeTeardown(end func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.beforeTeardowns = append(self.beforeTeardowns, end)
}

// Runs every registered end, one that ends the goroutine keeping none of the others from running.
func (self *retryTB) runBeforeTeardown() {
	end := func() func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if len(self.beforeTeardowns) == 0 {
			return nil
		}
		last := len(self.beforeTeardowns) - 1
		end := self.beforeTeardowns[last]
		self.beforeTeardowns = self.beforeTeardowns[:last]
		return end
	}()
	if end == nil {
		return
	}
	defer self.runBeforeTeardown()
	end()
}

func (self *retryTB) Fail() {
	self.stateLock.Lock()
	self.failed = true
	propagate := self.attemptEnded && self.onlyAttempt
	self.stateLock.Unlock()
	if propagate {
		// Cleanup callbacks and joined late workers use this same wrapper after
		// Run returns; their failures must still reach the real release test.
		self.TB.Fail()
	}
}

// The wrapped test's deadline, which testing.TB leaves out: a fixture sizes
// its own budget from the run's -timeout through it.
func (self *retryTB) Deadline() (time.Time, bool) {
	if test, ok := self.TB.(interface{ Deadline() (time.Time, bool) }); ok {
		return test.Deadline()
	}
	return time.Time{}, false
}

// The wrapped test's context, ended TestEnv's LastWordsTimeout before the test's deadline.
func (self *retryTB) Context() context.Context {
	if self.ctx != nil {
		return self.ctx
	}
	return self.TB.Context()
}

func (self *retryTB) completeAttempt() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.attemptEnded = true
}

func (self *retryTB) FailNow() {
	self.Fail()
	runtime.Goexit()
}

func (self *retryTB) Failed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.failed
}

// Each method that logs is a helper, so a failure names the test's own line
// and not one of this file. An only attempt has no rerun to save the test, so
// its failure is the real test's at once, and go test -json marks its line as
// an error among the lines that the fixtures log as they close.
func (self *retryTB) Error(args ...any) {
	self.TB.Helper()
	if self.onlyAttempt {
		self.TB.Error(args...)
	} else {
		self.TB.Log(args...)
	}
	self.Fail()
}

func (self *retryTB) Errorf(format string, args ...any) {
	self.TB.Helper()
	if self.onlyAttempt {
		self.TB.Errorf(format, args...)
	} else {
		self.TB.Logf(format, args...)
	}
	self.Fail()
}

func (self *retryTB) Fatal(args ...any) {
	self.TB.Helper()
	self.Error(args...)
	runtime.Goexit()
}

func (self *retryTB) Fatalf(format string, args ...any) {
	self.TB.Helper()
	self.Errorf(format, args...)
	runtime.Goexit()
}

func (self *retryTB) Skip(args ...any) {
	self.TB.Helper()
	self.TB.Log(args...)
	self.SkipNow()
}

func (self *retryTB) Skipf(format string, args ...any) {
	self.TB.Helper()
	self.TB.Logf(format, args...)
	self.SkipNow()
}

func (self *retryTB) SkipNow() {
	self.stateLock.Lock()
	self.skipped = true
	self.stateLock.Unlock()
	runtime.Goexit()
}

func (self *retryTB) Skipped() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.skipped
}

// Runs migrate as AroundTemplateMigrations has it. Panics where that ran it not once: every test database of the process
// would be a copy of a template that is empty or was written to twice.
func (self *TestEnv) migrateTemplate(migrate func()) {
	if self.AroundTemplateMigrations == nil {
		migrate()
		return
	}
	count := 0
	self.AroundTemplateMigrations(func() {
		count += 1
		migrate()
	})
	if count != 1 {
		panic(fmt.Errorf("the template's migrations ran %d times, not once", count))
	}
}

func (self *TestEnv) setup() func() {
	Raise(testEnvironmentPoisoned())
	Reset()

	// tests are allowed only in the `local` env
	env := RequireEnv()
	if env != "local" {
		panic(fmt.Errorf("Can only run tests in the local env (%s)", env))
	}

	ctx := context.Background()
	fixture := registerTestEnvFixture()
	setupSucceeded := false
	defer func() {
		if !setupSucceeded {
			unregisterTestEnvFixture(fixture)
		}
	}()
	// The pinned PostgreSQL address must be one the launcher attested; a
	// refusal here names the host before any orphan sweep or CREATE runs.
	pg, maintenancePg, popResolvedPg, restoreResolvedPg, resolveErr := prepareRestorableResolvedTestPgResources(
		ctx,
		currentTestEnvDialGuard().lookupFunc("postgres", newTestEnvironmentProbeResolver().LookupHost),
		fixture.resetPgPools,
	)
	Raise(resolveErr)
	fixture.addRestore(restoreResolvedPg)
	// This outer scope spans orphan sweep, CREATE, the independent owner and
	// migrated pools (including PgReset/reconnect). Databases are created and
	// dropped on pinned connections of their own (testPgDatabases).
	defer func() {
		if !setupSucceeded {
			popResolvedPg()
		}
	}()

	processTestPgDatabases.dropRetired(ctx)

	redisResource := Vault.RequireSimpleResource("redis.yml")
	redisAuthority := redisResource.RequireString("authority")
	redisPassword := redisResource.RequireString("password")
	redisDb := redisResource.RequireInt("db")
	if redisResource.RequireBool("cluster") {
		panic(fmt.Errorf("local tests require logical redis databases, not a redis cluster"))
	}
	pgServer := testPgServer{
		authority:       pg["authority"].(string),
		user:            pg["user"].(string),
		maintenanceUser: maintenancePg["user"].(string),
	}
	// a child process checks that the lease and the database have one nonce
	testPgDbName, nonce := newTestPgDbName(testPgDbNamePrefix)
	token := fmt.Sprintf("%d-%s", os.Getpid(), nonce)
	leaseOffset, err := strconv.ParseUint(nonce[:2], 16, 8)
	Raise(err)

	reapOrphanedTestPgDbs(ctx)

	pgAdminConfiguration := testPgDbAdminConfiguration(safePool.open().Config().ConnConfig)
	if !self.ApplyDbMigrations {
		processTestPgDatabases.createEmpty(ctx, pgAdminConfiguration, pgServer, testPgDbName)
	} else {
		processTestPgDatabases.createMigrated(ctx, pgAdminConfiguration, pgServer, testPgDbName, func(datname string) {
			popTemplateResources := pushTestPgResourcePairWithReset(pg, maintenancePg, datname, datname, fixture.resetPgPools)
			defer popTemplateResources()
			self.migrateTemplate(func() { migrateTestPgDb(ctx) })
		})
	}
	defer func() {
		if !setupSucceeded {
			// The setup's own failure is the one to report.
			HandleError(func() {
				_, err := dropTestPgDbs(ctx, pgAdminConfiguration, []string{testPgDbName})
				Raise(err)
			})
		}
	}()

	testPgDbLease := acquireTestPgDbLease(ctx, testPgDbName)
	defer func() {
		if !setupSucceeded {
			closePgConnection(ctx, testPgDbLease)
		}
	}()

	popPgResources, restorePgResources := pushRestorableTestPgResourcePair(pg, maintenancePg, testPgDbName, testPgDbName, fixture.resetPgPools)
	fixture.addRestore(restorePgResources)
	defer func() {
		if !setupSucceeded {
			popPgResources()
		}
	}()

	// The Redis databases are few and shared by every test process on the host,
	// while the Postgres database above takes minutes on a loaded one. So they
	// are leased last, and the teardown gives them back before the drop.
	if self.beforeRedisLeaseForTest != nil {
		self.beforeRedisLeaseForTest(ctx, testPgDbName)
	}
	testName := ""
	if name := testEnvSetupTestName.Load(); name != nil {
		testName = *name
	}
	func() {
		leaseCtx, leaseCancel := context.WithTimeout(ctx, testRedisLeaseAcquireTimeout())
		defer leaseCancel()
		leases := acquireTestRedisDbLeases(
			leaseCtx,
			redisAuthority,
			redisPassword,
			redisDb,
			newTestRedisLeaseOwner(token, testName),
			int(leaseOffset),
			testRedisLeaseTtl,
			1+self.RedisInstanceDbs,
		)
		fixture.redisLease, fixture.redisInstanceLeases = leases[0], leases[1:]
	}()
	defer func() {
		if !setupSucceeded {
			fixture.releaseRedisLeases(ctx)
		}
	}()
	testRedisDb := fixture.redisLease.db

	popRedis := Vault.PushSimpleResource(
		"redis.yml",
		[]byte(fmt.Sprintf(
			`
authority: "%s"
password: "%s"
db: %d
cluster: %t`,
			redisAuthority,
			redisPassword,
			testRedisDb,
			false,
		)),
	)
	restoreRedis := sync.OnceFunc(popRedis)
	fixture.addRestore(restoreRedis)
	var popRedisOnce sync.Once
	popRedisResources := func() {
		popRedisOnce.Do(func() {
			defer restoreRedis()
			if fixture.attached() {
				RedisReset()
			}
		})
	}
	defer func() {
		if !setupSucceeded {
			popRedisResources()
		}
	}()
	RedisReset()

	Redis(ctx, func(client RedisClient) {
		cmd := client.FlushDB(ctx)
		_, err := cmd.Result()
		Raise(err)
	})

	if self.Warmup {
		Warmup(AllWarmupTargets()...)
	}

	// PEERSSTREAMS2: key-event delivery defaults on, so make the test redis
	// generate keyspace notifications — event-mode listeners are otherwise
	// non-deterministic (silent degradation to the minutes-scale corrective
	// poll). Best-effort: a test env without a live redis skips it.
	func() {
		defer func() {
			recover()
		}()
		Testing_EnableKeyspaceNotifications(ctx)
	}()

	setupSucceeded = true
	return func() {
		defer unregisterTestEnvFixture(fixture)
		defer popResolvedPg()
		defer fixture.releaseRedisLeases(ctx)
		defer closePgConnection(ctx, testPgDbLease)
		defer popPgResources()
		defer popRedisResources()

		Reset()

		if fixture.beginRedisFlush() {
			flushTestRedisDb(ctx, redisAuthority, redisPassword, testRedisDb)
			fixture.finishRedisFlush()
		}

		popRedisResources()

		// Runs also where the release finds a lease lost.
		defer func() {
			popPgResources()
			closePgConnection(ctx, testPgDbLease)
			// Every override is gone before the wait for the database's sessions: a
			// teardown abandoned at the bound leaves nothing redirected.
			popResolvedPg()
			if self.beforePgDbDropForTest != nil {
				self.beforePgDbDropForTest(ctx, testPgDbName)
			}

			processTestPgDatabases.retire(ctx, testPgDbName)
		}()
		fixture.releaseRedisLeases(ctx)
	}
}

// Databases are created and dropped from the outer database through the pinned
// authority on connections of their own, so neither the process pools nor any
// override waits with a drop.
func testPgDbAdminConfiguration(source *pgx.ConnConfig) *pgx.ConnConfig {
	configuration := source.Copy()
	configuration.RuntimeParams["application_name"] = "urnetwork-test-database-admin"
	// The copied pool configuration already carries the guarded dialer.
	configuration.LookupFunc = currentTestEnvDialGuard().lookupFunc("postgres", boundedTestEnvironmentLookup(newTestEnvironmentProbeResolver().LookupHost))
	return configuration
}

// Flushes only the leased logical database, on a client of its own: a teardown
// that resumes after the process clients were restored cannot reach another.
func flushTestRedisDb(ctx context.Context, authority string, password string, db int) {
	options := &redis.Options{
		Addr:         authority,
		Password:     password,
		DB:           db,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}
	configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(options.DialTimeout).DialContext)
	client := redis.NewClient(options)
	defer client.Close()
	Raise(client.FlushDB(ctx).Err())
}

// Keep one direct session alive for the fixture lifetime, independently of
// application pool resets. Non-forced database deletion then refuses to reap
// a live fixture even when a stalled test outlives the orphan age.
func acquireTestPgDbLease(ctx context.Context, datname string) *pgx.Conn {
	configuration := testPgDbLeaseConfiguration(safeMaintenancePool.open().Config().ConnConfig, datname)
	// The copied pool configuration already carries the guarded dialer.
	configuration.LookupFunc = currentTestEnvDialGuard().lookupFunc("postgres", configuration.LookupFunc)
	connection, err := pgx.ConnectConfig(ctx, configuration)
	Raise(err)
	return connection
}

func testPgDbLeaseConfiguration(source *pgx.ConnConfig, datname string) *pgx.ConnConfig {
	configuration := source.Copy()
	configuration.Database = datname
	configuration.RuntimeParams["application_name"] = "urnetwork-test-database-owner"
	configuration.LookupFunc = boundedTestEnvironmentLookup(newTestEnvironmentProbeResolver().LookupHost)
	return configuration
}

// Age makes a database eligible for orphan cleanup, not proof that it is dead.
const testPgDbOrphanAge = 2 * time.Hour

var reapOrphanedTestPgDbsOnce sync.Once

// Validates the generated identifier and returns its embedded creation time.
func parseTestPgDbName(datname string) (int64, bool) {
	parts := strings.Split(datname, "_")
	if len(parts) != 3 || parts[0] != "test" {
		return 0, false
	}
	millis, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || millis < 0 || strconv.FormatInt(millis, 10) != parts[1] {
		return 0, false
	}
	randomBytes, err := hex.DecodeString(parts[2])
	if err != nil || len(randomBytes) != 16 {
		return 0, false
	}
	return millis, true
}

// Reports whether a test database's name says it was created before the cutoff.
func isTestPgDbNameBefore(datname string, cutoffMillis int64) bool {
	millis, ok := parseTestPgDbName(datname)
	return ok && millis < cutoffMillis
}

// Drops databases whose process has ended and returns how many it dropped. A
// connection may arrive after catalog discovery: PostgreSQL atomically refuses
// to drop that live database, so its owner is never terminated with force.
func sweepTestPgDbs(ctx context.Context, datnames []string) (sweptCount int) {
	configuration := testPgDbAdminConfiguration(safePool.open().Config().ConnConfig)
	for batch := range slices.Chunk(datnames, testPgRetiredLimit) {
		droppedCount, err := dropTestPgDbs(ctx, configuration, batch)
		if err != nil {
			// a live database, or one another sweep is dropping right now, is
			// not this sweep's problem
			glog.Infof("[test]the sweep left test databases: %v\n", err)
		}
		sweptCount += droppedCount
	}
	return
}

// reapOrphanedTestPgDbs drops test databases left behind by test processes
// that died before they dropped them.
//
// A process drops its own databases, but one killed mid-run (SIGKILL, an
// interrupted suite, a harness panic) never reaches it, and nothing else ever
// cleans up: 87 orphans had accumulated over a month. They are not inert.
// Every CREATE DATABASE copies a template and scans pg_database, so setup gets
// slower as they pile up — a cross-process setup that normally takes ~1.2s was
// observed taking ~30s, which is what broke the lease-separation test's
// rendezvous.
//
// A database whose comment names its process (testPgDatabases) is dropped once
// that process has ended, whatever its age: its owner lock is gone. The same
// goes for a template, which no session can be on. For any other database, age
// comes from the UnixMilli stamp the name already carries, so no catalog
// timestamp is needed. Runs once per test binary. Skip connected databases;
// non-forced deletion also protects an owner that connects after discovery.
func reapOrphanedTestPgDbs(ctx context.Context) {
	reapOrphanedTestPgDbsOnce.Do(func() {
		HandleError(func() {
			reaped := sweepTestPgDbs(ctx, findOrphanedTestPgDbs(ctx, NowUtc().Add(-testPgDbOrphanAge).UnixMilli()))
			if 0 < reaped {
				glog.Infof("[test]reaped %d orphaned test databases\n", reaped)
			}
		})
	})
}

func findOrphanedTestPgDbs(ctx context.Context, cutoffMillis int64) []string {
	orphans := []string{}
	ownedOrphans := map[string]int64{}
	Db(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT db.datname, coalesce(shobj_description(db.oid, 'pg_database'), '')
			FROM pg_database db
			WHERE (db.datname LIKE 'test\_%' OR db.datname LIKE 'testtemplate\_%')
			AND NOT EXISTS (
				SELECT 1 FROM pg_stat_activity activity WHERE activity.datid = db.oid
			)
			`,
		)
		WithPgResult(result, err, func() {
			for result.Next() {
				var datname string
				var comment string
				Raise(result.Scan(&datname, &comment))
				if ownerKey, ok := parseTestPgOwnerComment(comment); ok {
					ownedOrphans[datname] = ownerKey
				} else if isTestPgDbNameBefore(strings.Replace(datname, testPgTemplateNamePrefix, testPgDbNamePrefix, 1), cutoffMillis) {
					// also one whose process ended before it named itself
					orphans = append(orphans, datname)
				}
			}
		})
		// After the databases: an owner takes its lock before it creates one.
		// The lock is found from any database, since pg_locks covers them all.
		result, err = conn.Query(
			ctx,
			`
			SELECT (classid::bigint << 32) | objid::bigint
			FROM pg_locks
			WHERE locktype = 'advisory' AND objsubid = 1 AND granted
			`,
		)
		liveOwnerKeys := map[int64]bool{}
		WithPgResult(result, err, func() {
			for result.Next() {
				var ownerKey int64
				Raise(result.Scan(&ownerKey))
				liveOwnerKeys[ownerKey] = true
			}
		})
		for datname, ownerKey := range ownedOrphans {
			if !liveOwnerKeys[ownerKey] {
				orphans = append(orphans, datname)
			}
		}
	})
	return orphans
}

// ---- test listen port allocation ------------------------------------------
//
// Test servers (proxy socks/http/https/api, wg) take a port NUMBER in their
// settings and bind it themselves on the wildcard address, so tests must pick
// ports up front and there is inherently a reserve -> release -> server-bind
// window. Two rules make that window safe, both learned from certification
// failure c12-1 (TestProxyWgHandoffFastReconnect):
//
//  1. Allocate BELOW the OS ephemeral port range (macOS: 49152+, Linux
//     default: 32768+). A reservation obtained from ":0" lands in the
//     ephemeral range, and in the release->bind window the process's own
//     outbound dials (pg, redis, platform http) are assigned local ports from
//     exactly that range — in c12-1 two of them landed on the just-released
//     numbers and the servers' wildcard binds failed EADDRINUSE. Ports below
//     the range are never assigned to outbound sockets, which removes that
//     collision class instead of narrowing the window.
//
//  2. Probe the WILDCARD address the servers actually bind, not one loopback
//     address. A loopback probe asks the kernel about only one local address;
//     the server later asks for every IPv4 address. The reservation must ask
//     about the same scope, independent of platform-specific socket reuse.
//
// The counter is pid-salted so concurrent test processes walk disjoint
// sequences, and each returned port is held by a wildcard reservation socket
// until release so sequential callers in one process cannot collide either.

const (
	// [testListenPortFloor, testListenPortCeiling) stays clear of well-known
	// service ports below and every platform's ephemeral range above.
	testListenPortFloor   = 20000
	testListenPortCeiling = 32768
)

var testListenPortNext int64 = int64(
	testListenPortFloor +
		(os.Getpid()*7919)%(testListenPortCeiling-testListenPortFloor),
)

// testNextListenPortCandidate returns the next port number the allocator will
// probe, without advancing it. Deterministic tests use this to occupy the
// candidate and assert the probe's scope.
func testNextListenPortCandidate() int {
	return testListenPortFloor +
		int(atomic.LoadInt64(&testListenPortNext)-testListenPortFloor)%
			(testListenPortCeiling-testListenPortFloor)
}

// Uses the same IPv4 wildcard scope as the servers that consume the returned
// port numbers.
func testListenPortAddress(port int) string {
	return fmt.Sprintf("0.0.0.0:%d", port)
}

// ReserveTestListenPorts picks one free port per requested network ("tcp" or
// "udp"), probed and reserved on the wildcard address. The reservations stay
// bound until release, which callers invoke immediately before starting the
// servers that re-bind the same numbers.
func ReserveTestListenPorts(networks ...string) (ports []int, release func(), returnErr error) {
	var reservations []io.Closer
	closeAll := func() {
		for _, reservation := range reservations {
			reservation.Close()
		}
	}
	for _, network := range networks {
		port, reservation, err := reserveTestListenPort(network)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		ports = append(ports, port)
		reservations = append(reservations, reservation)
	}
	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(closeAll)
	}
	return ports, release, nil
}

func reserveTestListenPort(network string) (int, io.Closer, error) {
	span := testListenPortCeiling - testListenPortFloor
	for range span {
		port := testListenPortFloor +
			int(atomic.AddInt64(&testListenPortNext, 1)-1-testListenPortFloor)%span
		switch network {
		case "tcp":
			listener, err := net.Listen("tcp4", testListenPortAddress(port))
			if err == nil {
				return port, listener, nil
			}
		case "udp":
			packetConn, err := net.ListenPacket("udp4", testListenPortAddress(port))
			if err == nil {
				return port, packetConn, nil
			}
		default:
			return 0, nil, fmt.Errorf("reserve test listen port: unsupported network %q", network)
		}
	}
	return 0, nil, fmt.Errorf("reserve test listen port: no free %s port in [%d, %d)", network, testListenPortFloor, testListenPortCeiling)
}
