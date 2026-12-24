package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
)

// These tests exercise the TestEnv retry loop with hermetic lifecycle
// boundaries: a flaky failure on early attempts is retried and rescued, while
// a failure that persists across every attempt still fails the test.

func TestTestPgDbLeaseUsesPreflightResolver(t *testing.T) {
	resolver := newTestEnvironmentProbeResolver()
	resolver.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("fixture resolver must use the hosts file")
	}
	addresses, err := resolver.LookupHost(context.Background(), "localhost")
	if err != nil || len(addresses) == 0 {
		t.Fatalf("files-first preflight lookup failed: addresses=%v error=%v", addresses, err)
	}
	configuration, err := pgxpool.ParseConfig("postgres://fixture:fixture@localhost:5432/postgres?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	nativeFailure := errors.New("injected native resolver timeout")
	configuration.ConnConfig.LookupFunc = func(context.Context, string) ([]string, error) {
		return nil, nativeFailure
	}
	configuration.ConnConfig.RuntimeParams["application_name"] = "original-application"
	configuration.ConnConfig.RuntimeParams["fixture_parameter"] = "preserved"
	configurePgPoolLiveness(configuration)
	lease := testPgDbLeaseConfiguration(configuration.ConnConfig, "test_fixture")
	got, err := lease.LookupFunc(context.Background(), "localhost")
	if err != nil || len(got) == 0 {
		t.Fatalf("lease must use the same files-first fixture resolution as preflight: addresses=%v error=%v", got, err)
	}
	if lease.Host != configuration.ConnConfig.Host || lease.Port != configuration.ConnConfig.Port ||
		lease.User != configuration.ConnConfig.User || lease.Password != configuration.ConnConfig.Password ||
		lease.ConnectTimeout != configuration.ConnConfig.ConnectTimeout ||
		lease.Database != "test_fixture" || lease.RuntimeParams["application_name"] != "urnetwork-test-database-owner" ||
		lease.RuntimeParams["fixture_parameter"] != "preserved" {
		t.Fatal("lease config changed connection identity, timeout, or unrelated runtime parameters")
	}
	if configuration.ConnConfig.Database != "postgres" || configuration.ConnConfig.RuntimeParams["application_name"] != "original-application" {
		t.Fatal("lease mutated the source configuration")
	}
	if _, err := configuration.ConnConfig.LookupFunc(context.Background(), "localhost"); !errors.Is(err, nativeFailure) {
		t.Fatalf("fixture repair changed the production source resolver: %v", err)
	}
}

func TestTestEnvironmentLookupRetainsFiniteBudget(t *testing.T) {
	for _, shorter := range []bool{false, true} {
		t.Run(fmt.Sprint(shorter), func(t *testing.T) {
			ctx := context.Background()
			var expectedDeadline time.Time
			if shorter {
				var cancel context.CancelFunc
				expectedDeadline = time.Now().Add(time.Second)
				ctx, cancel = context.WithDeadline(ctx, expectedDeadline)
				defer cancel()
			}
			called := false
			lookup := boundedTestEnvironmentLookup(func(ctx context.Context, host string) ([]string, error) {
				called = true
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > PgConnectTimeout || time.Until(deadline) <= 0 {
					t.Fatal("fixture lookup lost the finite PostgreSQL deadline")
				}
				if shorter && !deadline.Equal(expectedDeadline) {
					t.Fatal("fixture lookup extended the caller deadline")
				}
				return []string{"127.0.0.1"}, nil
			})
			if _, err := lookup(ctx, "fixture.test"); err != nil || !called {
				t.Fatalf("lookup did not run: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lookup := boundedTestEnvironmentLookup(func(ctx context.Context, _ string) ([]string, error) {
		return nil, ctx.Err()
	})
	if _, err := lookup(ctx, "fixture.test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("fixture lookup lost caller cancellation: %v", err)
	}
}

func TestResolveTestPgResourcePreservesIdentityAndAllFallbacks(t *testing.T) {
	source := map[string]any{
		"authority": "fixture.test:15432", "user": "fixture-user", "password": "quoted\"secret\\value",
		"db": "fixture-db", "extra": "retained",
	}
	original := map[string]any{}
	for key, value := range source {
		original[key] = value
	}
	defaultResolver := net.DefaultResolver
	resolved, err := resolveTestPgResource(context.Background(), source, func(ctx context.Context, host string) ([]string, error) {
		if host != "fixture.test" {
			t.Fatalf("resolved a different fixture host %q", host)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > PgConnectTimeout {
			t.Fatal("resource resolution lost the finite lookup budget")
		}
		return []string{"::1", "127.0.0.1", "127.0.0.2"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source, original) || net.DefaultResolver != defaultResolver {
		t.Fatal("fixture pinning changed original resources or the global resolver")
	}
	if resolved["authority"] != "::1,127.0.0.1,127.0.0.2,:15432" {
		t.Fatalf("lost ordered fixture addresses: %v", resolved["authority"])
	}
	for _, key := range []string{"user", "password", "db", "extra"} {
		if resolved[key] != source[key] {
			t.Fatalf("resource identity changed at %s", key)
		}
	}
	parsed, err := pgxpool.ParseConfig(fmt.Sprintf("postgres://fixture:fixture@%s/postgres?sslmode=disable", resolved["authority"]))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ConnConfig.Host != "::1" || parsed.ConnConfig.Port != 15432 || len(parsed.ConnConfig.Fallbacks) != 2 ||
		parsed.ConnConfig.Fallbacks[0].Host != "127.0.0.1" || parsed.ConnConfig.Fallbacks[0].Port != 15432 ||
		parsed.ConnConfig.Fallbacks[1].Host != "127.0.0.2" || parsed.ConnConfig.Fallbacks[1].Port != 15432 {
		t.Fatal("pinned resource lost pgx connection fallback order or port")
	}
	pop := Vault.PushSimpleResource("fixture-pg-identity.yml", testPgResourceForDatabase(resolved, "ephemeral-db"))
	defer pop()
	resource := Vault.RequireSimpleResource("fixture-pg-identity.yml")
	if resource.RequireString("password") != source["password"] || resource.RequireString("db") != "ephemeral-db" || resource.RequireString("extra") != "retained" {
		t.Fatal("private resource serialization changed identity or extra settings")
	}
}

func TestResolveTestPgResourceFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority any
		addresses []string
		lookupErr error
	}{
		{name: "missing", authority: nil},
		{name: "missing-port", authority: "fixture.test"},
		{name: "invalid-port", authority: "fixture.test:0"},
		{name: "empty-host", authority: ":5432"},
		{name: "empty-answer", authority: "fixture.test:5432"},
		{name: "hostname-answer", authority: "fixture.test:5432", addresses: []string{"another.test"}},
		{name: "mixed-answer", authority: "fixture.test:5432", addresses: []string{"127.0.0.1", "bad"}},
		{name: "lookup-error", authority: "fixture.test:5432", lookupErr: errors.New("injected timeout")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveTestPgResource(context.Background(), map[string]any{"authority": tc.authority}, func(context.Context, string) ([]string, error) {
				return tc.addresses, tc.lookupErr
			})
			if err == nil || resolved != nil {
				t.Fatal("invalid fixture resolution did not fail closed")
			}
		})
	}
	for _, authority := range []string{"127.0.0.1:5432", "[::1]:5432"} {
		resolved, err := resolveTestPgResource(context.Background(), map[string]any{"authority": authority}, func(context.Context, string) ([]string, error) {
			t.Fatal("literal fixture endpoint must not use any resolver")
			return nil, nil
		})
		if err != nil || resolved["authority"] != authority {
			t.Fatalf("literal fixture identity changed: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolveTestPgResource(ctx, map[string]any{"authority": "127.0.0.1:5432"}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fixture setup was accepted: %v", err)
	}
}

func TestResolveTestPgResourceDialsEveryPinnedAddressWithoutHostnameLookup(t *testing.T) {
	for _, addresses := range [][]string{
		{"127.0.0.1"}, {"::1"}, {"127.0.0.1", "127.0.0.2"},
		{"::1", "::2"}, {"::1", "127.0.0.1"}, {"127.0.0.1", "::1"},
	} {
		t.Run(strings.Join(addresses, ","), func(t *testing.T) {
			resource, err := resolveTestPgResource(context.Background(), map[string]any{"authority": "fixture.test:15432"}, func(context.Context, string) ([]string, error) {
				return addresses, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			configuration, err := pgx.ParseConfig(fmt.Sprintf("postgres://fixture:fixture@%s/fixture?sslmode=disable", resource["authority"]))
			if err != nil {
				t.Fatal(err)
			}
			configuration.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
				// pgx calls LookupFunc even for IPs. net.Resolver returns those
				// directly without entering either native or DNS resolution.
				if net.ParseIP(host) == nil {
					return nil, errors.New("injected native hostname resolver timeout")
				}
				return net.DefaultResolver.LookupHost(ctx, host)
			}
			var dialed []string
			stopDial := errors.New("synthetic dial boundary: no network")
			configuration.DialFunc = func(_ context.Context, network, authority string) (net.Conn, error) {
				if network != "tcp" {
					t.Fatalf("unexpected fixture network %q", network)
				}
				dialed = append(dialed, authority)
				return nil, stopDial
			}
			if connection, err := pgx.ConnectConfig(context.Background(), configuration); connection != nil || !errors.Is(err, stopDial) {
				t.Fatalf("expected every attempt to stop at the injected dial boundary: %v", err)
			}
			expected := make([]string, len(addresses))
			for index, address := range addresses {
				expected[index] = net.JoinHostPort(address, "15432")
			}
			if !reflect.DeepEqual(dialed, expected) {
				t.Fatalf("fixture dial graph changed: got %v want %v", dialed, expected)
			}
		})
	}
}

func TestPrepareResolvedTestPgResourcesRetainsScopesAndRestores(t *testing.T) {
	pushTestEnvironmentPreflightResources(t)
	popMaintenance := Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte("authority: direct.test:15433\nuser: direct-user\npassword: direct-secret\ndb: direct-db\n"))
	defer popMaintenance()
	originalPg := Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse()
	originalMaintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse()
	var lookedUp []string
	pg, maintenance, pop, err := prepareResolvedTestPgResources(context.Background(), func(_ context.Context, host string) ([]string, error) {
		lookedUp = append(lookedUp, host)
		switch host {
		case "postgres.test":
			return []string{"127.0.0.1"}, nil
		case "direct.test":
			return []string{"::1", "127.0.0.2"}, nil
		default:
			return nil, errors.New("unexpected fixture host")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pop()
	if !reflect.DeepEqual(lookedUp, []string{"postgres.test", "direct.test"}) {
		t.Fatalf("did not resolve each original authority independently: %v", lookedUp)
	}
	for _, pair := range [][2]map[string]any{{pg, originalPg}, {maintenance, originalMaintenance}} {
		for _, key := range []string{"user", "password", "db"} {
			if pair[0][key] != pair[1][key] {
				t.Fatalf("fixture lost independent connection identity at %s", key)
			}
		}
	}
	assertScope := func(database, maintenanceDatabase string) {
		t.Helper()
		for _, tc := range []struct {
			name     string
			resource map[string]any
			database string
		}{{DefaultPgVaultResourceName, pg, database}, {MaintenancePgVaultResourceName, maintenance, maintenanceDatabase}} {
			active := Vault.RequireSimpleResource(tc.name)
			if active.RequireString("authority") != tc.resource["authority"] || active.RequireString("db") != tc.database {
				t.Fatalf("fixture resource scope changed for %s", tc.name)
			}
		}
	}
	assertScope(originalPg["db"].(string), originalMaintenance["db"].(string))
	popDatabase := pushTestPgResources(pg, maintenance, "test_ephemeral")
	assertScope("test_ephemeral", "test_ephemeral")
	PgReset()
	assertScope("test_ephemeral", "test_ephemeral")
	popDatabase()
	assertScope(originalPg["db"].(string), originalMaintenance["db"].(string))
	popDatabase() // Cleanup after an earlier teardown stage must be idempotent.
	pop()
	pop()
	if !reflect.DeepEqual(Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse(), originalPg) ||
		!reflect.DeepEqual(Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse(), originalMaintenance) {
		t.Fatal("fixture endpoint resources were not completely restored")
	}
}

func TestPrepareResolvedTestPgResourcesFailsBeforeMutation(t *testing.T) {
	for _, kind := range []string{"original-authority-mismatch", "maintenance-resolution-failure"} {
		t.Run(kind, func(t *testing.T) {
			pushTestEnvironmentPreflightResources(t)
			popMaintenance := Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte("authority: direct.test:15433\nuser: direct\npassword: direct\ndb: direct\n"))
			defer popMaintenance()
			originalPg := Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse()
			originalMaintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse()
			if kind == "original-authority-mismatch" {
				t.Setenv("BRINGYOUR_POSTGRES_HOSTNAME", "wrong.test")
			}
			lookupCalls := 0
			pg, maintenance, pop, err := prepareResolvedTestPgResources(context.Background(), func(_ context.Context, host string) ([]string, error) {
				lookupCalls++
				if host == "direct.test" {
					return nil, errors.New("injected maintenance resolver failure")
				}
				return []string{"127.0.0.1"}, nil
			})
			if err == nil || pg != nil || maintenance != nil || pop != nil {
				t.Fatal("invalid original fixture authority did not fail closed")
			}
			if kind == "original-authority-mismatch" && lookupCalls != 0 {
				t.Fatal("authority mismatch reached resolution")
			}
			if !reflect.DeepEqual(Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse(), originalPg) ||
				!reflect.DeepEqual(Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse(), originalMaintenance) {
				t.Fatal("failed fixture preparation changed resources")
			}
		})
	}
}

func TestTestPgResourcePairRollsBackConstructionAndCleanupPanics(t *testing.T) {
	for _, stage := range []string{"encode-maintenance", "initial-reset", "cleanup-reset"} {
		t.Run(stage, func(t *testing.T) {
			pushTestEnvironmentPreflightResources(t)
			popMaintenance := Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte("authority: direct.test:15433\nuser: direct\npassword: direct\ndb: direct\n"))
			defer popMaintenance()
			originalPg := Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse()
			originalMaintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse()
			pg := map[string]any{"authority": "127.0.0.1:5432", "user": "fixture", "password": "fixture"}
			maintenance := map[string]any{"authority": "[::1]:15433", "user": "direct", "password": "direct"}
			if stage == "encode-maintenance" {
				maintenance["unencodable"] = func() {}
			}
			panicked := false
			resetCalls := 0
			func() {
				defer func() { panicked = recover() != nil }()
				pop := pushTestPgResourcePairWithReset(pg, maintenance, "fixture", "fixture", func() {
					resetCalls++
					if stage == "initial-reset" || stage == "cleanup-reset" && resetCalls == 2 {
						panic("injected reset failure")
					}
				})
				defer pop()
				pop()
			}()
			if !panicked {
				t.Fatal("test did not exercise the requested constructor/cleanup failure")
			}
			if !reflect.DeepEqual(Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse(), originalPg) ||
				!reflect.DeepEqual(Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse(), originalMaintenance) {
				t.Fatal("failed fixture resource constructor or cleanup left an override behind")
			}
		})
	}
}

// PgReset closes the application and maintenance pools sequentially. Force an
// application reopen between those closes, as a canceled stack worker can do,
// without dialing PostgreSQL: both private pools have zero minimum connections.
func TestTestPgResourcePairRestoresBeforeConcurrentPoolReopen(t *testing.T) {
	pushTestEnvironmentPreflightResources(t)
	popMaintenance := Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte("authority: direct.test:15433\nuser: direct\npassword: direct\ndb: outer-maintenance\n"))
	defer popMaintenance()
	popConfig := Config.PushSimpleResource(DefaultPgConfigResourceName, []byte("min_connections: 0\nmax_connections: 1\n"))
	defer popConfig()
	popMaintenanceConfig := Config.PushSimpleResource(MaintenancePgConfigResourceName, []byte("min_connections: 0\nmax_connections: 1\n"))
	defer popMaintenanceConfig()
	pg := Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse()
	maintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse()
	appPool := &safePgPool{ctx: context.Background(), vaultResourceName: DefaultPgVaultResourceName, configResourceName: DefaultPgConfigResourceName}
	maintenancePool := &safePgPool{ctx: context.Background(), vaultResourceName: MaintenancePgVaultResourceName, configResourceName: MaintenancePgConfigResourceName}
	defer appPool.reset()
	defer maintenancePool.reset()

	appReset := make(chan struct{})
	continueReset := make(chan struct{})
	resumeReset := sync.OnceFunc(func() { close(continueReset) })
	resetCalls := 0
	pop := pushTestPgResourcePairWithReset(pg, maintenance, "test_ephemeral", "test_ephemeral", func() {
		appPool.reset()
		resetCalls++
		if resetCalls == 2 {
			close(appReset)
			<-continueReset
		}
		maintenancePool.reset()
	})
	defer func() {
		resumeReset()
		pop()
	}()
	for _, pool := range []*safePgPool{appPool, maintenancePool} {
		if got := pool.open().Config().ConnConfig.Database; got != "test_ephemeral" {
			t.Fatalf("initial pool database = %q, want test_ephemeral", got)
		}
	}

	popDone := make(chan struct{})
	go func() {
		defer close(popDone)
		pop()
	}()
	defer func() {
		resumeReset()
		select {
		case <-popDone:
		case <-time.After(5 * time.Second):
			t.Error("resource cleanup did not join after reset was released")
		}
	}()
	select {
	case <-appReset:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not reach the application/maintenance reset boundary")
	}
	reopened := appPool.open()
	resumeReset()
	select {
	case <-popDone:
	case <-time.After(5 * time.Second):
		t.Fatal("resource cleanup did not finish")
	}
	if got := reopened.Config().ConnConfig.Database; got != pg["db"] {
		t.Errorf("pool reopened during cleanup retained database %q, want restored %q", got, pg["db"])
	}
	if got := maintenancePool.open().Config().ConnConfig.Database; got != maintenance["db"] {
		t.Errorf("maintenance pool database = %q, want restored %q", got, maintenance["db"])
	}
	pop()
	if resetCalls != 2 || appPool.open() != reopened {
		t.Fatal("repeated cleanup invalidated the restored pool again")
	}
}

func retryTestEnv(rerunCount int) *TestEnv {
	return &TestEnv{
		ApplyDbMigrations: false,
		RerunCount:        rerunCount,
		RerunTimeout:      0,
	}
}

// Avoids provisioning PostgreSQL and Redis for tests concerned only with the
// retry state machine.
func runRetryTestEnv(t *testing.T, testEnv *TestEnv, callback func(testing.TB)) {
	testEnv.runWithSetup(
		t,
		callback,
		func() error {
			return nil
		},
		func() func() {
			return func() {}
		},
	)
}

// What a fixture registers to end before the teardown runs once the callback is over, the newest first, while the
// environment still stands, and one that ends its goroutine keeps none of the others from running.
func TestRunEndsFixturesBeforeTheTeardown(t *testing.T) {
	events := []string{}
	record := func(event string) func() {
		return func() { events = append(events, event) }
	}
	retryTestEnv(0).runWithSetup(t, func(tb testing.TB) {
		environment := tb.(interface{ BeforeTeardown(end func()) })
		environment.BeforeTeardown(record("world"))
		environment.BeforeTeardown(record("device"))
		events = append(events, "callback")
	}, func() error { return nil }, func() func() { return record("teardown") })
	if want := []string{"callback", "device", "world", "teardown"}; !slices.Equal(events, want) {
		t.Fatalf("the run went %v, want %v", events, want)
	}

	events = nil
	tb := &retryTB{TB: t}
	tb.BeforeTeardown(record("world"))
	tb.BeforeTeardown(runtime.Goexit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tb.runBeforeTeardown()
	}()
	<-done
	if !slices.Equal(events, []string{"world"}) {
		t.Fatalf("after an end that ended its goroutine the rest ran %v", events)
	}
}

// Retry-policy fixtures must consume their synthetic attempt records before
// a suite's clean-output audit sees them.
func TestRunRetryPolicyFixturesCaptureFailures(t *testing.T) {
	testNames := []string{
		"TestDefaultTestEnvReleaseFailFastConfiguration",
		"TestRunRetriesUntilPass",
		"TestRunFailsAfterExhaustion",
		"TestRunReportsPanicOriginAfterExhaustion",
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^("+strings.Join(testNames, "|")+")$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "WARP_TEST_ENV_FAIL_FAST=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("retry-policy fixtures failed: %v\n%s", err, out)
	}
	output := string(out)
	for _, testName := range testNames {
		if !strings.Contains(output, "--- PASS: "+testName) {
			t.Fatalf("retry-policy fixture did not finish: %s", testName)
		}
	}
	if strings.Contains(output, "[flaky]test failed iteration[") {
		t.Fatal("retry-policy fixtures leaked synthetic failed-attempt output")
	}
}

// Development defaults retain retries, with synthetic policy failures captured
// inside a child that explicitly selects development mode.
func TestDefaultTestEnvReleaseFailFastConfiguration(t *testing.T) {
	if os.Getenv("URNETWORK_RETRY_CONFIGURATION_CHILD") == "1" {
		var attempts atomic.Int32
		runRetryTestEnv(t, retryTestEnv(1), func(tb testing.TB) {
			if attempts.Add(1) == 1 {
				tb.Error("explicit retry-policy fixture failure")
			}
		})
		if attempts.Load() != 2 {
			t.Fatalf("development retry policy changed: attempts=%d", attempts.Load())
		}
		return
	}

	for _, value := range []string{"", "0", "1"} {
		t.Setenv("WARP_TEST_ENV_FAIL_FAST", value)
		testEnv := DefaultTestEnv()
		wantReruns := 4
		if value == "1" {
			wantReruns = 0
		}
		if testEnv.RerunCount != wantReruns || !testEnv.ApplyDbMigrations || testEnv.Warmup || testEnv.RerunTimeout != 15*time.Second {
			t.Fatalf("fail-fast setting %q changed default environment: %+v", value, testEnv)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDefaultTestEnvReleaseFailFastConfiguration$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "URNETWORK_RETRY_CONFIGURATION_CHILD=1", "WARP_TEST_ENV_FAIL_FAST=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("development retry-policy child failed: %v\n%s", err, out)
	}
	output := string(out)
	for _, signature := range []string{
		"explicit retry-policy fixture failure",
		"[flaky]test failed iteration[1/2] (assertion failure, see test log)",
		"[flaky]test passed iteration[2/2]",
		"--- PASS: TestDefaultTestEnvReleaseFailFastConfiguration",
	} {
		if count := strings.Count(output, signature); count != 1 {
			t.Fatalf("development retry-policy signature %q count = %d; want 1", signature, count)
		}
	}
}

// A misspelled release setting must not silently restore hidden retries.
func TestDefaultTestEnvReleaseFailFastRejectsMalformedSetting(t *testing.T) {
	for _, value := range []string{"true", "false", " 1", "1 ", "2", "-1"} {
		t.Setenv("WARP_TEST_ENV_FAIL_FAST", value)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			DefaultTestEnv()
		}()
		if recovered != "WARP_TEST_ENV_FAIL_FAST must be 0 or 1" {
			t.Fatalf("malformed fail-fast setting %q: panic=%v", value, recovered)
		}
	}
}

// A would-pass-on-retry assertion, fatal or panic must exit unsuccessfully on
// its first attempt, including explicit counts that bypass DefaultTestEnv.
// Subprocesses keep those intended failures isolated.
func TestDefaultTestEnvReleaseFailFastRejectsRecoveredFailure(t *testing.T) {
	if mode := os.Getenv("URNETWORK_RELEASE_FAIL_FAST_CHILD"); mode != "" {
		var attempts atomic.Int32
		testEnv := DefaultTestEnv()
		testEnv.RerunTimeout = 0
		if strings.HasPrefix(mode, "explicit-") {
			testEnv.RerunCount = 1
			mode = strings.TrimPrefix(mode, "explicit-")
		}
		runRetryTestEnv(t, testEnv, func(tb testing.TB) {
			attempt := attempts.Add(1)
			fmt.Printf("release fail-fast attempt=%d\n", attempt)
			if attempt != 1 {
				return
			}
			switch mode {
			case "assertion":
				tb.Error("release fixture assertion failure")
			case "fatal":
				tb.Fatal("release fixture fatal failure")
			case "panic":
				panic("release fixture panic failure")
			default:
				panic("invalid release fail-fast child mode")
			}
		})
		return
	}
	t.Setenv("WARP_TEST_ENV_FAIL_FAST", "1")
	for _, mode := range []string{"assertion", "fatal", "panic", "explicit-assertion", "explicit-fatal", "explicit-panic"} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDefaultTestEnvReleaseFailFastRejectsRecoveredFailure$", "-test.v")
		cmd.Env = append(os.Environ(), "URNETWORK_RELEASE_FAIL_FAST_CHILD="+mode)
		output, err := cmd.CombinedOutput()
		contextErr := ctx.Err()
		cancel()
		var exitErr *exec.ExitError
		if contextErr != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(output), "release fail-fast attempt=1") || strings.Contains(string(output), "release fail-fast attempt=2") || !strings.Contains(string(output), "--- FAIL: TestDefaultTestEnvReleaseFailFastRejectsRecoveredFailure") {
			t.Fatalf("%s did not fail exactly its first attempt: err=%v context=%v output=%s", mode, err, contextErr, output)
		}
	}
}

// The end-to-end runner quotes a failed test by the lines go test -json marks as
// its errors. A wrapped assertion must be one, and what the fixtures log after
// it must not.
func TestDefaultTestEnvReleaseFailFastMarksTheAssertion(t *testing.T) {
	if mode := os.Getenv("URNETWORK_RELEASE_MARK_CHILD"); mode != "" {
		runRetryTestEnv(t, DefaultTestEnv(), func(tb testing.TB) {
			defer tb.Log("fixture closed")
			switch mode {
			case "error":
				tb.Error("fixture assertion failure")
			case "errorf":
				tb.Errorf("fixture %s failure", "assertion")
			case "fatal":
				tb.Fatal("fixture assertion failure")
			case "fatalf":
				tb.Fatalf("fixture %s failure", "assertion")
			}
		})
		return
	}
	t.Setenv("WARP_TEST_ENV_FAIL_FAST", "1")
	for _, mode := range []string{"error", "errorf", "fatal", "fatalf"} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDefaultTestEnvReleaseFailFastMarksTheAssertion$", "-test.v=test2json")
		cmd.Env = append(os.Environ(), "URNETWORK_RELEASE_MARK_CHILD="+mode)
		output, err := cmd.CombinedOutput()
		cancel()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("%s did not fail its test: err=%v output=%q", mode, err, output)
		}
		// The testing package opens an error's line with ^O and closes it with ^N.
		if !regexp.MustCompile(`(?m)^\x0f    test_util_test\.go:\d+: fixture assertion failure\x0e$`).Match(output) {
			t.Errorf("%s did not mark its own line as the error: %q", mode, output)
		}
		// A fatal assertion's goroutine is ending as its defers log, so Go names panic.go for their line.
		if !regexp.MustCompile(`(?m)^    \w+\.go:\d+: fixture closed$`).Match(output) {
			t.Errorf("%s marked a fixture's line, or lost it: %q", mode, output)
		}
	}
}

// A successful callback cannot certify a release when its teardown has been
// abandoned. The teardown is held by an explicit barrier until Run returns.
func TestDefaultTestEnvReleaseFailFastRejectsAbandonedTeardown(t *testing.T) {
	if mode := os.Getenv("URNETWORK_RELEASE_TEARDOWN_CHILD"); mode != "" {
		releaseTeardown := make(chan struct{})
		teardownFinished := make(chan struct{})
		defer func() {
			close(releaseTeardown)
			<-teardownFinished
		}()
		DefaultTestEnv().runWithSetup(t, func(testing.TB) {
			fmt.Println("release teardown callback passed")
		}, func() error { return nil }, func() func() {
			return func() {
				defer close(teardownFinished)
				fmt.Println("release teardown entered blocking barrier")
				<-releaseTeardown
			}
		})
		return
	}
	for _, setting := range []string{"1", "0"} {
		t.Setenv("WARP_TEST_ENV_FAIL_FAST", setting)
		t.Setenv("WARP_TEST_TEARDOWN_BOUND_SECONDS", "1")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDefaultTestEnvReleaseFailFastRejectsAbandonedTeardown$", "-test.v")
		cmd.Env = append(os.Environ(), "URNETWORK_RELEASE_TEARDOWN_CHILD=1")
		output, err := cmd.CombinedOutput()
		contextErr := ctx.Err()
		cancel()
		wire := string(output)
		if contextErr != nil || !strings.Contains(wire, "release teardown callback passed") || !strings.Contains(wire, "release teardown entered blocking barrier") || !strings.Contains(wire, "abandoning teardown") {
			t.Fatalf("teardown barrier was not reached and abandoned: setting=%s err=%v context=%v output=%s", setting, err, contextErr, wire)
		}
		if setting == "0" {
			if err != nil {
				t.Fatalf("release-only teardown policy changed development behavior: %v output=%s", err, wire)
			}
			continue
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(wire, "--- FAIL: TestDefaultTestEnvReleaseFailFastRejectsAbandonedTeardown") {
			t.Fatalf("strict release accepted an abandoned teardown: err=%v output=%s", err, wire)
		}
	}
}

// Exercise every wrapper exit boundary in a real child testing.T. A skipped
// failure, unreturned attempt, invalid attempt count or post-attempt assertion
// must not be converted into a successful package exit.
func TestDefaultTestEnvReleaseFailFastRejectsFalseGreenExits(t *testing.T) {
	if mode := os.Getenv("URNETWORK_RELEASE_FALSE_GREEN_CHILD"); mode != "" {
		testEnv := DefaultTestEnv()
		testEnv.RerunTimeout = 0
		if mode == "negative-count" {
			testEnv.RerunCount = -1
		} else if mode == "overflow-count" {
			testEnv.RerunCount = int(^uint(0) >> 1)
		}
		lateFailure := make(chan struct{})
		lateFinished := make(chan struct{})
		testEnv.runWithSetup(t, func(tb testing.TB) {
			fmt.Println("release attempt callback entered")
			switch mode {
			case "failed-skip":
				tb.Error("fixture failure before skip")
				tb.Skip("later skip must not erase failure")
			case "callback-goexit":
				runtime.Goexit()
			case "callback-nil-panic":
				panic(nil)
			case "cleanup-failure":
				tb.Cleanup(func() { tb.Error("fixture cleanup failure") })
			case "late-failure":
				go func() {
					defer close(lateFinished)
					<-lateFailure
					tb.Error("fixture post-attempt failure")
				}()
			case "clean-skip":
				tb.Skip("intentional clean skip")
			}
		}, func() error {
			fmt.Println("release attempt preflight entered")
			return nil
		}, func() func() {
			if mode == "setup-goexit" {
				runtime.Goexit()
			}
			return func() {
				if mode == "teardown-goexit" {
					runtime.Goexit()
				}
			}
		})
		if mode == "late-failure" {
			close(lateFailure)
			<-lateFinished
		}
		return
	}
	t.Setenv("WARP_TEST_ENV_FAIL_FAST", "1")
	for _, testCase := range []struct {
		mode        string
		wantFailure bool
		wantOutput  string
	}{
		{mode: "failed-skip", wantFailure: true, wantOutput: "fixture failure before skip"},
		{mode: "negative-count", wantFailure: true, wantOutput: "invalid test rerun count"},
		{mode: "overflow-count", wantFailure: true, wantOutput: "invalid test rerun count"},
		{mode: "callback-goexit", wantFailure: true, wantOutput: "test attempt exited without returning"},
		{mode: "callback-nil-panic", wantFailure: true, wantOutput: "test attempt exited without returning"},
		{mode: "setup-goexit", wantFailure: true, wantOutput: "test attempt exited without returning"},
		{mode: "teardown-goexit", wantFailure: true, wantOutput: "test environment teardown exited without returning"},
		{mode: "cleanup-failure", wantFailure: true, wantOutput: "fixture cleanup failure"},
		{mode: "late-failure", wantFailure: true, wantOutput: "fixture post-attempt failure"},
		{mode: "clean-skip", wantOutput: "--- SKIP: TestDefaultTestEnvReleaseFailFastRejectsFalseGreenExits"},
		{mode: "zero-reruns", wantOutput: "release attempt callback entered"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDefaultTestEnvReleaseFailFastRejectsFalseGreenExits$", "-test.v")
		cmd.Env = append(os.Environ(), "URNETWORK_RELEASE_FALSE_GREEN_CHILD="+testCase.mode)
		if testCase.mode == "callback-nil-panic" {
			cmd.Env = append(cmd.Env, "GODEBUG=panicnil=1")
		}
		output, err := cmd.CombinedOutput()
		contextErr := ctx.Err()
		cancel()
		wire := string(output)
		var exitErr *exec.ExitError
		failed := errors.As(err, &exitErr) && exitErr.ExitCode() == 1
		if contextErr != nil || failed != testCase.wantFailure || err != nil && !failed || !strings.Contains(wire, testCase.wantOutput) {
			t.Errorf("%s false-green boundary: wantFailure=%t err=%v context=%v output=%s", testCase.mode, testCase.wantFailure, err, contextErr, wire)
		}
		if (testCase.mode == "negative-count" || testCase.mode == "overflow-count") && strings.Contains(wire, "release attempt preflight entered") {
			t.Errorf("%s performed preflight before rejecting invalid attempt count", testCase.mode)
		}
		if testCase.mode == "zero-reruns" && strings.Count(wire, "release attempt callback entered") != 1 {
			t.Errorf("zero reruns did not execute exactly one attempt: %s", wire)
		}
	}
}

// Pins the lifecycle ordering that os.Exit would otherwise cut short.
func TestRunTestMainTearsDownBeforeReturningStatus(t *testing.T) {
	events := []string{}
	status := runTestMain(
		func() func() {
			events = append(events, "setup")
			return func() {
				events = append(events, "teardown")
			}
		},
		func() int {
			events = append(events, "run")
			return 23
		},
	)
	connect.AssertEqual(t, status, 23)
	connect.AssertEqual(t, events, []string{"setup", "run", "teardown"})
}

// Accepts only identifiers generated by TestEnv setup, so cleanup SQL never
// interpolates a catalog name that merely shares the test_ prefix.
func TestParseTestPgDbNameValidatesFullIdentifier(t *testing.T) {
	millis, ok := parseTestPgDbName("test_123_00112233445566778899aabbccddeeff")
	connect.AssertEqual(t, millis, int64(123))
	connect.AssertEqual(t, ok, true)

	invalidNames := []string{
		"test_123_0011",
		"test_not-a-time_00112233445566778899aabbccddeeff",
		"test_123_00112233445566778899aabbccddeeff_extra",
		"test_123_00112233445566778899aabbccddeezz",
		"other_123_00112233445566778899aabbccddeeff",
	}
	for _, invalidName := range invalidNames {
		_, ok := parseTestPgDbName(invalidName)
		if ok {
			t.Errorf("accepted invalid test database name %q", invalidName)
		}
	}
}

func TestPgResourcesRedirectMaintenancePoolAndRestore(t *testing.T) {
	popBasePg := Vault.PushSimpleResource(DefaultPgVaultResourceName, []byte(`
authority: "app.example:5432"
user: "app"
password: "app-secret"
db: "app-db"
`))
	defer popBasePg()
	popBaseMaintenance := Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte(`
authority: "direct.example:5432"
user: "maintenance"
password: "maintenance-secret"
db: "maintenance-db"
`))
	defer popBaseMaintenance()

	app := Vault.RequireSimpleResource(DefaultPgVaultResourceName).Parse()
	maintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).Parse()
	popTest := pushTestPgResources(app, maintenance, "test_exact")

	testApp := Vault.RequireSimpleResource(DefaultPgVaultResourceName)
	testMaintenance := Vault.RequireSimpleResource(MaintenancePgVaultResourceName)
	if got := testApp.RequireString("db"); got != "test_exact" {
		t.Fatalf("test application database = %q, want test_exact", got)
	}
	if got := testMaintenance.RequireString("db"); got != "test_exact" {
		t.Fatalf("test maintenance database = %q, want test_exact", got)
	}
	if got := testMaintenance.RequireString("authority"); got != "direct.example:5432" {
		t.Fatalf("test maintenance authority = %q, want direct authority", got)
	}
	if got := testMaintenance.RequireString("user"); got != "maintenance" {
		t.Fatalf("test maintenance user = %q, want maintenance credentials", got)
	}

	popTest()
	if got := Vault.RequireSimpleResource(DefaultPgVaultResourceName).RequireString("db"); got != "app-db" {
		t.Fatalf("restored application database = %q, want app-db", got)
	}
	if got := Vault.RequireSimpleResource(MaintenancePgVaultResourceName).RequireString("db"); got != "maintenance-db" {
		t.Fatalf("restored maintenance database = %q, want maintenance-db", got)
	}
}

// Installs complete in-memory resources so preflight behavior can be tested
// without reading a developer's vault or opening network connections.
func pushTestEnvironmentPreflightResources(t *testing.T) {
	t.Helper()
	t.Setenv("WARP_TEST_ENV_PORTABLE_ROOT", "")
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", filepath.Join(t.TempDir(), "vault"))
	t.Setenv("WARP_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	t.Setenv("TEST_POSTGRES_HOST", "postgres.test")
	t.Setenv("TEST_REDIS_HOST", "redis.test")
	t.Setenv("BRINGYOUR_POSTGRES_HOSTNAME", "postgres.test")
	t.Setenv("BRINGYOUR_REDIS_HOSTNAME", "redis.test")
	popPg := Vault.PushSimpleResource(DefaultPgVaultResourceName, []byte(`
authority: "{{ env:TEST_POSTGRES_HOST }}:5432"
user: "test"
password: "not-a-secret"
db: "test"
`))
	popRedis := Vault.PushSimpleResource("redis.yml", []byte(`
authority: "{{ env:TEST_REDIS_HOST }}:6379"
password: ""
db: 0
cluster: false
`))
	popDbConfig := Config.PushSimpleResource(DefaultPgConfigResourceName, []byte(`
min_connections: 1
max_connections: 2
`))
	popRedisConfig := Config.PushSimpleResource("redis.yml", []byte(`
min_connections: 1
max_connections: 2
`))
	t.Cleanup(func() {
		popRedisConfig()
		popDbConfig()
		popRedis()
		popPg()
	})
}

// An unset or non-local environment is a deterministic configuration error,
// never a flaky test attempt.
func TestTestEnvironmentNameRequiresLocal(t *testing.T) {
	cases := []struct {
		env      string
		expected string
	}{
		{env: "", expected: "WARP_ENV must be set to local"},
		{env: "main", expected: `WARP_ENV must be local, got "main"`},
	}
	for _, c := range cases {
		t.Setenv("WARP_ENV", c.env)
		err := validateTestEnvironmentName()
		if err == nil || !strings.Contains(err.Error(), c.expected) {
			t.Errorf("WARP_ENV=%q error = %v; want %q", c.env, err, c.expected)
		}
	}
}

// Every PostgreSQL/Redis vault and pool resource consumed during setup must be
// named before any service probe or retry can begin.
func TestTestEnvironmentPreflightReportsEachMissingResource(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", filepath.Join(t.TempDir(), "vault"))
	t.Setenv("WARP_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	fixtures := []struct {
		resolver *Resolver
		name     string
		content  []byte
		expected string
	}{
		{
			resolver: Vault,
			name:     DefaultPgVaultResourceName,
			content:  []byte("authority: postgres.test:5432\nuser: test\npassword: test\ndb: test\n"),
			expected: "required vault resource pg.yml",
		},
		{
			resolver: Vault,
			name:     "redis.yml",
			content:  []byte("authority: redis.test:6379\npassword: \"\"\ndb: 0\ncluster: false\n"),
			expected: "required vault resource redis.yml",
		},
		{
			resolver: Config,
			name:     DefaultPgConfigResourceName,
			content:  []byte("min_connections: 1\nmax_connections: 2\n"),
			expected: "required config resource db.yml",
		},
		{
			resolver: Config,
			name:     "redis.yml",
			content:  []byte("min_connections: 1\nmax_connections: 2\n"),
			expected: "required config resource redis.yml",
		},
	}
	for missingIndex, missingFixture := range fixtures {
		pops := []func(){}
		for fixtureIndex, fixture := range fixtures {
			if fixtureIndex != missingIndex {
				pops = append(pops, fixture.resolver.PushSimpleResource(fixture.name, fixture.content))
			}
		}
		probeCalled := false
		err := preflightTestEnvironment(func(context.Context, string, testEnvironmentConfiguration) error {
			probeCalled = true
			return nil
		})
		for i := len(pops) - 1; 0 <= i; i -= 1 {
			pops[i]()
		}
		if err == nil || !strings.Contains(err.Error(), missingFixture.expected) {
			t.Errorf("missing %s error = %v; want %q", missingFixture.name, err, missingFixture.expected)
		}
		if probeCalled {
			t.Errorf("missing %s reached the service probe", missingFixture.name)
		}
	}
}

// A valid portable fixture expands environment-backed hostnames and probes
// both services in deterministic order.
func TestTestEnvironmentPreflightExpandsAndProbesPortableResources(t *testing.T) {
	pushTestEnvironmentPreflightResources(t)
	authorities := []string{}
	err := preflightTestEnvironment(func(
		ctx context.Context,
		serviceName string,
		configuration testEnvironmentConfiguration,
	) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("service probe context has no deadline")
		}
		authorities = append(authorities, testEnvironmentServiceAuthority(serviceName, configuration))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, authorities, []string{"postgres.test:5432", "redis.test:6379"})
}

// A missing environment value referenced by a fixture fails during resource
// validation rather than entering network setup or the flaky retry loop.
func TestTestEnvironmentPreflightReportsMissingFixtureEnvironment(t *testing.T) {
	pushTestEnvironmentPreflightResources(t)
	t.Setenv("TEST_POSTGRES_HOST", "")
	probeCalled := false
	err := preflightTestEnvironment(func(context.Context, string, testEnvironmentConfiguration) error {
		probeCalled = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "Missing env var TEST_POSTGRES_HOST") {
		t.Fatalf("preflight error = %v; want missing fixture environment", err)
	}
	if probeCalled {
		t.Fatal("invalid fixture reached the service probe")
	}
}

// An unavailable dependency is reported on its first bounded probe; Redis's
// two-minute transient operation retry is reserved for an environment that was
// reachable when the test started.
func TestTestEnvironmentPreflightReportsUnavailableService(t *testing.T) {
	pushTestEnvironmentPreflightResources(t)
	redisUnavailableErr := errors.New("redis test endpoint refused the connection")
	authorities := []string{}
	err := preflightTestEnvironment(func(
		ctx context.Context,
		serviceName string,
		configuration testEnvironmentConfiguration,
	) error {
		authority := testEnvironmentServiceAuthority(serviceName, configuration)
		authorities = append(authorities, authority)
		if authority == "redis.test:6379" {
			return redisUnavailableErr
		}
		return nil
	})
	if !errors.Is(err, redisUnavailableErr) {
		t.Fatalf("preflight error = %v; want Redis probe error", err)
	}
	connect.AssertEqual(t, authorities, []string{"postgres.test:5432", "redis.test:6379"})
}

// A hosts-file alias must not fall through to DNS when the native resolver is
// unavailable. The injected dial fails deterministically if files-first lookup
// does not answer localhost itself.
func TestTestEnvironmentProbeResolverReadsHostsBeforeDns(t *testing.T) {
	resolver := newTestEnvironmentProbeResolver()
	if !resolver.PreferGo {
		t.Fatal("test environment probe resolver does not prefer the Go resolver")
	}
	dnsDialed := false
	resolver.Dial = func(context.Context, string, string) (net.Conn, error) {
		dnsDialed = true
		return nil, errors.New("unexpected DNS lookup")
	}
	addresses, err := resolver.LookupHost(context.Background(), "localhost")
	if err != nil {
		t.Fatalf("resolve hosts-file localhost: %v", err)
	}
	if dnsDialed {
		t.Fatal("hosts-file localhost fell through to DNS")
	}
	if len(addresses) == 0 {
		t.Fatal("hosts-file localhost resolved without an address")
	}
}

// Both dependency clients must use the injected resolver path. Returning a
// marker error at each boundary reproduces a resolver outage without timing or
// host-network state.
func TestTestEnvironmentServiceProbeUsesInjectedNetwork(t *testing.T) {
	configuration := testEnvironmentConfiguration{
		postgresAuthority: "postgres-resolver.test:5432",
		postgresUser:      "test",
		postgresPassword:  "not-a-secret",
		postgresDatabase:  "test",
		// an address literal: go-redis resolves a host name when it builds a
		// client, outside the injected network
		redisAuthority: "192.0.2.1:6379",
	}
	tests := []struct {
		serviceName       string
		expectedHost      string
		expectedAuthority string
	}{
		{
			serviceName:       "postgres",
			expectedHost:      "postgres-resolver.test",
			expectedAuthority: "",
		},
		{
			serviceName:       "redis",
			expectedHost:      "",
			expectedAuthority: "192.0.2.1:6379",
		},
	}
	for _, test := range tests {
		marker := "injected " + test.serviceName + " resolver outage"
		lookupHosts := []string{}
		dialAuthorities := []string{}
		err := probeTestEnvironmentServiceWithNetwork(
			context.Background(),
			test.serviceName,
			configuration,
			func(ctx context.Context, host string) ([]string, error) {
				lookupHosts = append(lookupHosts, host)
				return nil, errors.New(marker)
			},
			func(ctx context.Context, network string, authority string) (net.Conn, error) {
				dialAuthorities = append(dialAuthorities, authority)
				return nil, errors.New(marker)
			},
		)
		if err == nil || !strings.Contains(err.Error(), marker) {
			t.Errorf("%s probe error = %v; want injected resolver error", test.serviceName, err)
		}
		if test.expectedHost == "" {
			if len(lookupHosts) != 0 {
				t.Errorf("%s probe unexpectedly used PostgreSQL lookup: %v", test.serviceName, lookupHosts)
			}
		} else {
			connect.AssertEqual(t, lookupHosts, []string{test.expectedHost})
		}
		if test.expectedAuthority == "" {
			if len(dialAuthorities) != 0 {
				t.Errorf("%s probe unexpectedly reached dial: %v", test.serviceName, dialAuthorities)
			}
		} else {
			if len(dialAuthorities) == 0 {
				t.Errorf("%s probe did not use the injected dialer", test.serviceName)
			}
			for _, authority := range dialAuthorities {
				if authority != test.expectedAuthority {
					t.Errorf(
						"%s dial authority = %q; want %q",
						test.serviceName,
						authority,
						test.expectedAuthority,
					)
				}
			}
		}
	}
}

// Redis-only integration tests diagnose their exact missing fixture without
// depending on the PostgreSQL or pool configuration resources.
func TestLoadTestRedisLeaseConfigurationReportsMissingFixture(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", filepath.Join(t.TempDir(), "vault"))
	_, err := loadTestRedisLeaseConfiguration()
	if err == nil || !strings.Contains(err.Error(), "required vault resource redis.yml") {
		t.Fatalf("Redis fixture error = %v; want missing redis.yml", err)
	}
}

// TestRunRetriesUntilPass checks every failure mode is retried: attempt 1
// panics, 2 calls t.Fail, 3 fails an assertion (assert.Equal -> FailNow ->
// runtime.Goexit), and 4 passes. Each failure is recorded only on the retryTB
// wrapper, so the real *testing.T never fails and the test passes.
func TestRunRetriesUntilPass(t *testing.T) {
	if os.Getenv("URNETWORK_RERUN_SUCCESS_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunRetriesUntilPass$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "URNETWORK_RERUN_SUCCESS_CHILD=1", "WARP_TEST_ENV_FAIL_FAST=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("retry child did not recover on its fourth attempt: %v\n%s", err, out)
		}
		output := string(out)
		for _, signature := range []string{
			"[flaky]test failed iteration[1/4] err = flaky panic on the first attempt",
			"TestRunRetriesUntilPass.func1",
			"[flaky]test failed iteration[2/4] (assertion failure, see test log)",
			"1 does not equal 2",
			"[flaky]test failed iteration[3/4] (assertion failure, see test log)",
			"[flaky]test passed iteration[4/4]",
			"--- PASS: TestRunRetriesUntilPass",
		} {
			if strings.Count(output, signature) != 1 {
				t.Fatalf("retry child signature %q count = %d; want 1", signature, strings.Count(output, signature))
			}
		}
		return
	}

	var attempts atomic.Int32
	var preflights atomic.Int32
	testEnv := retryTestEnv(3)
	testEnv.runWithSetup(t, func(tb testing.TB) {
		switch attempts.Add(1) {
		case 1:
			panic("flaky panic on the first attempt")
		case 2:
			tb.Fail()
		case 3:
			connect.AssertEqual(tb, 1, 2)
		}
		// the fourth attempt falls through and passes
	}, func() error {
		preflights.Add(1)
		return nil
	}, func() func() {
		return func() {}
	})
	if got := attempts.Load(); got != 4 {
		t.Fatalf("expected 4 attempts before success, got %d", got)
	}
	if got := preflights.Load(); got != 1 {
		t.Fatalf("preflight count = %d; want 1 outside the retry loop", got)
	}
}

// TestRunFailsAfterExhaustion checks retry does not swallow real failures: a
// failure that persists across every attempt must still fail the test. Run
// calls t.FailNow once reruns are exhausted, so we run that case in a subprocess
// and require it to exit non-zero.
func TestRunFailsAfterExhaustion(t *testing.T) {
	if os.Getenv("URNETWORK_RERUN_EXHAUSTION_CHILD") == "1" {
		// Child process: always fails, so Run exhausts its reruns and fails.
		runRetryTestEnv(t, retryTestEnv(1), func(tb testing.TB) {
			tb.Fatal("persistent failure")
		})
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunFailsAfterExhaustion$", "-test.v")
	cmd.Env = append(os.Environ(), "URNETWORK_RERUN_EXHAUSTION_CHILD=1", "WARP_TEST_ENV_FAIL_FAST=0")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected the child test to fail after exhausting reruns, but it passed:\n%s", out)
	}
	output := string(out)
	for _, expected := range []struct {
		signature string
		count     int
	}{
		{signature: "persistent failure", count: 2},
		{signature: "[flaky]test failed iteration[1/2] (assertion failure, see test log)", count: 1},
		{signature: "[flaky]test failed iteration[2/2] (assertion failure, see test log)", count: 1},
		{signature: "--- FAIL: TestRunFailsAfterExhaustion", count: 1},
	} {
		if count := strings.Count(output, expected.signature); count != expected.count {
			t.Fatalf(
				"exhausted retry child signature %q count = %d; want %d",
				expected.signature,
				count,
				expected.count,
			)
		}
	}
}

// TestRunReportsPanicOriginAfterExhaustion checks that retry recovery retains
// the callback stack. Without it, the final re-panic points only at TestEnv.Run
// and hides the line that actually failed.
func TestRunReportsPanicOriginAfterExhaustion(t *testing.T) {
	if os.Getenv("URNETWORK_RERUN_PANIC_CHILD") == "1" {
		runRetryTestEnv(t, retryTestEnv(0), func(tb testing.TB) {
			panic("persistent panic")
		})
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunReportsPanicOriginAfterExhaustion$", "-test.v")
	cmd.Env = append(os.Environ(), "URNETWORK_RERUN_PANIC_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected the child test to fail after the panic, but it passed:\n%s", out)
	}
	output := string(out)
	if !strings.Contains(output, "persistent panic") {
		t.Fatalf("expected panic value in child output:\n%s", out)
	}
	if !strings.Contains(output, "TestRunReportsPanicOriginAfterExhaustion.func1") {
		t.Fatalf("expected callback origin in child output:\n%s", out)
	}
	if strings.Count(output, "[flaky]test failed iteration[1/1] err = persistent panic") != 1 {
		t.Fatalf("expected one panic-attempt diagnostic in child output:\n%s", out)
	}
}

func TestRedisDbCandidatesExcludeCoordinatorAndReservedDatabases(t *testing.T) {
	candidates := testRedisDbCandidates(6, 3, 0)
	expected := []int{1, 2, 4, 5}
	connect.AssertEqual(t, candidates, expected)
}

func TestRedisDbCandidatesWrapTheirStartingOffset(t *testing.T) {
	candidates := testRedisDbCandidates(6, 3, 3)
	expected := []int{4, 5, 1, 2}
	connect.AssertEqual(t, candidates, expected)
}

func TestRedisDbCandidatesHandleNegativeOffsets(t *testing.T) {
	candidates := testRedisDbCandidates(5, 2, -1)
	expected := []int{4, 1, 3}
	connect.AssertEqual(t, candidates, expected)
}

// An exhausted client-level dial sequence is still one transient setup error;
// the bounded lease setup horizon must give it another operation attempt.
func TestRedisLeaseConnectionOperationRetriesTransientFailure(t *testing.T) {
	attemptCount := 0
	err := retryTestRedisLeaseConnectionOperation(context.Background(), func(ctx context.Context) error {
		attemptCount += 1
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("lease retry operation context has no deadline")
		}
		if attemptCount == 1 {
			return &net.DNSError{
				Err:       "i/o timeout",
				Name:      "local-redis.bringyour.com",
				IsTimeout: true,
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if attemptCount != 2 {
		t.Fatalf("operation attempts = %d; want 2", attemptCount)
	}
}

// Authentication, protocol, and configuration errors are not made flaky by
// retrying them as if they were transport failures.
func TestRedisLeaseConnectionOperationRejectsPermanentFailure(t *testing.T) {
	permanentErr := errors.New("redis lease configuration rejected")
	attemptCount := 0
	err := retryTestRedisLeaseConnectionOperation(context.Background(), func(context.Context) error {
		attemptCount += 1
		return permanentErr
	})
	if !errors.Is(err, permanentErr) {
		t.Fatalf("operation error = %v; want %v", err, permanentErr)
	}
	if attemptCount != 1 {
		t.Fatalf("operation attempts = %d; want 1", attemptCount)
	}
}

// Caller cancellation remains stronger than the setup retry budget.
func TestRedisLeaseConnectionOperationStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attemptCount := 0
	err := retryTestRedisLeaseConnectionOperation(ctx, func(context.Context) error {
		attemptCount += 1
		return &net.DNSError{
			Err:       "i/o timeout",
			Name:      "local-redis.bringyour.com",
			IsTimeout: true,
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("operation error = %v; want context cancellation", err)
	}
	if attemptCount != 0 {
		t.Fatalf("operation attempts = %d; want 0", attemptCount)
	}
}

func TestRedisDatabaseLeaseRenewsWhileOwnerIsActive(t *testing.T) {
	authority, password, reservedDb := testRedisLeaseConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	token := strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	lease := acquireTestRedisDbLease(
		ctx,
		authority,
		password,
		reservedDb,
		token,
		0,
		180*time.Millisecond,
	)
	defer lease.release(context.Background())

	time.Sleep(550 * time.Millisecond)
	value, err := lease.client.Get(ctx, lease.key).Result()
	if err != nil {
		t.Fatalf("read renewed lease: %v", err)
	}
	if value != token {
		t.Fatalf("renewed lease owner = %q; want %q", value, token)
	}
	ttl, err := lease.client.PTTL(ctx, lease.key).Result()
	if err != nil {
		t.Fatalf("read renewed lease ttl: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("renewed lease ttl = %s; want positive", ttl)
	}
}

// Reads and probes only the Redis dependency needed by lease integration
// tests, without imposing an unrelated PostgreSQL requirement.
func testRedisLeaseConfig(t *testing.T) (authority string, password string, reservedDb int) {
	t.Helper()
	configuration, err := loadTestRedisLeaseConfiguration()
	if err == nil {
		err = preflightTestEnvironmentService(
			"redis",
			configuration,
			probeTestEnvironmentService,
		)
	}
	if err != nil {
		t.Fatalf("redis integration test preflight: %v", err)
	}
	return configuration.redisAuthority,
		configuration.redisPassword,
		configuration.redisReservedDb
}

func testRedisLeaseToken() string {
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// TestRedisDatabaseLeaseReleaseSurvivesRetriedRelease simulates the release
// script executing server-side while its response is lost on a broken
// connection: go-redis then retries the script, and the retry must read the
// released marker as success instead of misreporting the lease as not owned.
func TestRedisDatabaseLeaseReleaseSurvivesRetriedRelease(t *testing.T) {
	authority, password, reservedDb := testRedisLeaseConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease := acquireTestRedisDbLease(
		ctx,
		authority,
		password,
		reservedDb,
		testRedisLeaseToken(),
		0,
		time.Minute,
	)

	first, err := lease.client.Eval(
		ctx,
		testRedisLeaseReleaseScript,
		[]string{lease.key, lease.releasedKey},
		lease.token,
		testRedisLeaseReleasedMarkerTtl.Milliseconds(),
	).Int64()
	if err != nil {
		t.Fatalf("first release attempt: %v", err)
	}
	if first != 1 {
		t.Fatalf("first release attempt = %d; want 1", first)
	}

	// the retried release must not panic
	lease.release(context.Background())
}

// TestRedisDatabaseLeaseAcquireClaimsOwnTokenAfterLostSetResponse simulates a
// SET NX that the server applied while the client's response was lost: the
// retried SET NX reports not-acquired even though the key holds this process's
// token, and acquisition must claim the lease instead of skipping the db.
func TestRedisDatabaseLeaseAcquireClaimsOwnTokenAfterLostSetResponse(t *testing.T) {
	authority, password, reservedDb := testRedisLeaseConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	token := testRedisLeaseToken()

	// Logical db 0 sends no SELECT; only the guard keeps a redial local.
	options := &redis.Options{
		Addr:     authority,
		Password: password,
		DB:       testRedisLeaseCoordinatorDb,
	}
	configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(5*time.Second).DialContext)
	client := redis.NewClient(options)
	defer client.Close()

	config, err := client.ConfigGet(ctx, "databases").Result()
	if err != nil {
		t.Fatal(err)
	}
	databaseCount, err := strconv.Atoi(config["databases"])
	if err != nil {
		t.Fatal(err)
	}

	// write the lost-response state into the first free candidate db
	preOwnedDb := -1
	for _, db := range testRedisDbCandidates(databaseCount, reservedDb, 0) {
		key := fmt.Sprintf("urnetwork:server-test:redis-db-lease:%d", db)
		acquired, err := client.SetNX(ctx, key, token, time.Minute).Result()
		if err != nil {
			t.Fatal(err)
		}
		if acquired {
			preOwnedDb = db
			break
		}
	}
	if preOwnedDb < 0 {
		t.Fatal("no free redis test db to stage the lost-response state")
	}

	// an offset of preOwnedDb-1 makes preOwnedDb the first candidate scanned
	lease := acquireTestRedisDbLease(
		ctx,
		authority,
		password,
		reservedDb,
		token,
		preOwnedDb-1,
		time.Minute,
	)
	defer lease.release(context.Background())

	if lease.db != preOwnedDb {
		t.Fatalf("acquire leased db %d; want it to claim its own token on db %d", lease.db, preOwnedDb)
	}
}

// TestRedisDatabaseLeaseReleaseDetectsForeignOwner: a lease key rewritten by
// another owner must fail release with the foreign-owner diagnostic.
func TestRedisDatabaseLeaseReleaseDetectsForeignOwner(t *testing.T) {
	authority, password, reservedDb := testRedisLeaseConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease := acquireTestRedisDbLease(
		ctx,
		authority,
		password,
		reservedDb,
		testRedisLeaseToken(),
		0,
		time.Minute,
	)

	err := lease.client.Set(ctx, lease.key, "foreign-token", time.Minute).Err()
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		r := recover()
		// release closes lease.client before panicking; clean the stomped
		// key with a fresh client so the db frees up for concurrent runs
		cleanupOptions := &redis.Options{
			Addr:     authority,
			Password: password,
			DB:       testRedisLeaseCoordinatorDb,
		}
		configureTestEnvRedisDial(currentTestEnvDialGuard(), cleanupOptions, NewDialer(5*time.Second).DialContext)
		cleanup := redis.NewClient(cleanupOptions)
		cleanup.Del(context.Background(), lease.key)
		cleanup.Close()
		if r == nil {
			t.Fatal("expected release to panic for a foreign-owned lease")
		}
		if !strings.Contains(fmt.Sprint(r), "owned by another process") {
			t.Fatalf("expected foreign-owner diagnostic, got: %v", r)
		}
	}()
	lease.release(context.Background())
}

// TestRedisDatabaseLeaseReleaseDetectsMissingKey: a lease key that vanished
// entirely (flush, expiry) must still fail release with the not-owned
// diagnostic.
func TestRedisDatabaseLeaseReleaseDetectsMissingKey(t *testing.T) {
	authority, password, reservedDb := testRedisLeaseConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lease := acquireTestRedisDbLease(
		ctx,
		authority,
		password,
		reservedDb,
		testRedisLeaseToken(),
		0,
		time.Minute,
	)

	if err := lease.client.Del(ctx, lease.key).Err(); err != nil {
		t.Fatal(err)
	}

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected release to panic for a missing lease key")
		}
		if !strings.Contains(fmt.Sprint(r), "was not owned during release") {
			t.Fatalf("expected not-owned diagnostic, got: %v", r)
		}
	}()
	lease.release(context.Background())
}

func TestRedisDatabaseLeaseSeparatesProcesses(t *testing.T) {
	const (
		roleEnv = "URNETWORK_REDIS_LEASE_TEST_ROLE"
		dirEnv  = "URNETWORK_REDIS_LEASE_TEST_DIR"
	)

	if role := os.Getenv(roleEnv); role != "" {
		if err := preflightTestEnvironment(probeTestEnvironmentService); err != nil {
			t.Fatalf("local integration test preflight: %v", err)
		}
		teardown := (&TestEnv{ApplyDbMigrations: false}).setup()
		defer teardown()

		dir := os.Getenv(dirEnv)
		path := filepath.Join(dir, role)
		err := os.WriteFile(path, []byte(strconv.Itoa(RedisDb())), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		// The peer has to finish a whole TestEnv setup (redis lease + pg
		// database creation) before it can write its marker, and that cost is
		// not bounded by anything this test controls: it is ~1.2s idle but was
		// observed at ~30s during a loaded -race suite against a pg carrying
		// abandoned test databases. This budget only has to be longer than a
		// pathological setup — the parent still bounds the test overall — so
		// keep it generous. A tight budget here fails the run for being slow,
		// which says nothing about lease separation.
		started := time.Now()
		deadline := started.Add(90 * time.Second)
		for {
			first, firstErr := os.ReadFile(filepath.Join(dir, "first"))
			second, secondErr := os.ReadFile(filepath.Join(dir, "second"))
			if firstErr == nil && secondErr == nil {
				if string(first) == string(second) {
					t.Fatalf("parallel processes leased the same redis db %s", first)
				}
				return
			}
			if deadline.Before(time.Now()) {
				t.Fatalf(
					"timed out after %s waiting for both lease markers: first=%v second=%v",
					time.Since(started),
					firstErr,
					secondErr,
				)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	dir := t.TempDir()
	newChild := func(role string) *exec.Cmd {
		cmd := exec.Command(
			os.Args[0],
			"-test.run=^TestRedisDatabaseLeaseSeparatesProcesses$",
			"-test.v",
		)
		cmd.Env = append(
			os.Environ(),
			roleEnv+"="+role,
			dirEnv+"="+dir,
		)
		return cmd
	}

	first := newChild("first")
	second := newChild("second")
	var firstOutput strings.Builder
	var secondOutput strings.Builder
	first.Stdout = &firstOutput
	first.Stderr = &firstOutput
	second.Stdout = &secondOutput
	second.Stderr = &secondOutput

	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	firstErr := first.Wait()
	secondErr := second.Wait()
	if firstErr != nil {
		t.Fatalf("first lease child failed: %v\n%s", firstErr, firstOutput.String())
	}
	if secondErr != nil {
		t.Fatalf("second lease child failed: %v\n%s", secondErr, secondOutput.String())
	}
}

// ---- test listen port allocator ------------------------------------------
//
// Deterministic pins for the two allocator rules from certification failure
// c12-1 (see the allocator doc in test_util.go). The scope test asserts the
// address passed to the OS and then occupies that exact address, avoiding
// platform-specific rules for overlapping wildcard and specific binds.

// TestReserveTestListenPortsStayBelowEphemeralRange: every allocated port
// must sit below the OS ephemeral range (macOS: 49152+, Linux default:
// 32768+). A port from the ephemeral range can be handed to any outbound
// dial in the release->bind window — that is the collision that killed
// c12-1 — so allocation from that range is a regression regardless of how
// rarely it collides.
func TestReserveTestListenPortsStayBelowEphemeralRange(t *testing.T) {
	ports, release, err := ReserveTestListenPorts(
		"tcp", "tcp", "tcp", "tcp", "udp", "udp",
	)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	defer release()
	for i, port := range ports {
		if port < testListenPortFloor || testListenPortCeiling <= port {
			t.Fatalf(
				"port[%d] = %d outside [%d, %d): an ephemeral-range port can be lost to the process's own outbound dials between release and server bind",
				i, port, testListenPortFloor, testListenPortCeiling,
			)
		}
	}
}

// The probe must use the wildcard address the servers actually bind and skip
// candidates already occupied at that scope. TCP and UDP have separate bind
// implementations, so both paths are pinned.
func TestReserveTestListenPortsProbeWildcardScope(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			// Start with a candidate the allocator proved wildcard-free.
			ports, release, err := ReserveTestListenPorts(network)
			if err != nil {
				t.Fatalf("reserve: %v", err)
			}
			occupiedPort := ports[0]
			release()

			expectedAddr := fmt.Sprintf("0.0.0.0:%d", occupiedPort)
			if actualAddr := testListenPortAddress(occupiedPort); actualAddr != expectedAddr {
				t.Fatalf("probe address = %q, want server wildcard %q", actualAddr, expectedAddr)
			}

			var occupier io.Closer
			switch network {
			case "tcp":
				occupier, err = net.Listen("tcp4", expectedAddr)
			case "udp":
				occupier, err = net.ListenPacket("udp4", expectedAddr)
			}
			if err != nil {
				t.Fatalf("occupy wildcard port %d: %v", occupiedPort, err)
			}
			defer occupier.Close()

			// Rewind so the occupied port is the next candidate. The matching
			// wildcard probe must skip it.
			atomic.StoreInt64(&testListenPortNext, int64(occupiedPort))
			if next := testNextListenPortCandidate(); next != occupiedPort {
				t.Fatalf("rewind: next candidate = %d, want %d", next, occupiedPort)
			}
			ports, release, err = ReserveTestListenPorts(network)
			if err != nil {
				t.Fatalf("reserve with occupied candidate: %v", err)
			}
			defer release()
			if ports[0] == occupiedPort {
				t.Fatalf("allocator returned wildcard-occupied port %d", occupiedPort)
			}
		})
	}
}

// An attempt's context ends LastWordsTimeout before the test's deadline, so that a wait on it still says what it waited
// for; without a setting, a deadline or the room for one it is the test's own.
func TestRunEndsTheAttemptsContextBeforeTheDeadline(t *testing.T) {
	testDeadline, limited := t.Deadline()
	for _, lastWords := range []time.Duration{0, 5 * time.Second, 1000 * time.Hour} {
		env := retryTestEnv(0)
		env.LastWordsTimeout = lastWords
		var deadline time.Time
		var ok bool
		runRetryTestEnv(t, env, func(tb testing.TB) {
			deadline, ok = tb.Context().Deadline()
		})
		want := limited && lastWords == 5*time.Second
		if ok != want || want && !deadline.Equal(testDeadline.Add(-lastWords)) {
			t.Errorf("with %s kept for last words the attempt's context ends at %s, %t; the test's deadline is %s, %t", lastWords, deadline, ok, testDeadline, limited)
		}
	}
}

// A fixture sizes its budget from the run's -timeout, so an attempt's wrapper
// reports the deadline of the test it wraps, which testing.TB leaves out.
func TestRunPassesTheTestDeadlineThrough(t *testing.T) {
	wantDeadline, wantOk := t.Deadline()
	var deadline time.Time
	var ok, exposed bool
	runRetryTestEnv(t, retryTestEnv(0), func(tb testing.TB) {
		var test interface{ Deadline() (time.Time, bool) }
		if test, exposed = tb.(interface{ Deadline() (time.Time, bool) }); exposed {
			deadline, ok = test.Deadline()
		}
	})
	if !exposed || ok != wantOk || !deadline.Equal(wantDeadline) {
		t.Fatalf("attempt deadline = %s, %t (exposed %t); the test's is %s, %t", deadline, ok, exposed, wantDeadline, wantOk)
	}
	// a wrapped value with no deadline of its own reports none
	if deadline, ok := (&retryTB{TB: struct{ testing.TB }{t}}).Deadline(); ok || !deadline.IsZero() {
		t.Fatalf("a wrapper without a deadline reported %s, %t", deadline, ok)
	}
}
