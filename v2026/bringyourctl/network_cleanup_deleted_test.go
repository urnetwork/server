package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Removes the fixture's network, user and sign-ins as every deletion did
// before 2026-11-16, with nothing queued after it.
func removeNetworkAsBefore(t testing.TB, fixture *model.Testing_DeletedNetworkFixture) {
	t.Helper()
	ctx := t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user WHERE user_id = $1`, fixture.UserId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE network_id = $1`, fixture.NetworkId))
	})
}

// `bringyourctl network cleanup-deleted`: the dry run finds the networks that
// deletions before 2026-11-16 left behind, writes their sorted list, counts
// what they left and changes nothing; the commit refuses a digest that does
// not name the list, and with the dry run's digest cleans each listed network,
// queuing the taskworker for the clients it deactivated. A network that exists
// is never listed or touched.
func TestNetworkCleanupDeletedDryRunThenCommit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		deletedA := model.Testing_CreateDeletedNetworkFixture(ctx, "synthetic-a-"+server.NewId().String()[24:])
		deletedB := model.Testing_CreateDeletedNetworkFixture(ctx, "synthetic-b-"+server.NewId().String()[24:])
		live := model.Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		removeNetworkAsBefore(t, deletedA)
		removeNetworkAsBefore(t, deletedB)
		// a deleted network that left rows but no client or device
		rowsOnlyNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_preferences (network_id, product_updates) VALUES ($1, true)`, rowsOnlyNetworkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_referral_code (network_id, referral_code) VALUES ($1, $2)`, rowsOnlyNetworkId, "SYN"+server.NewId().String()[24:]))
		})
		rowsOnlyCount := func() (n int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT (SELECT count(*) FROM account_preferences WHERE network_id = $1) + (SELECT count(*) FROM network_referral_code WHERE network_id = $1)`,
					rowsOnlyNetworkId,
				).Scan(&n))
			})
			return
		}
		rowsBefore := map[server.Id]map[string]int64{}
		for _, fixture := range []*model.Testing_DeletedNetworkFixture{deletedA, deletedB, live} {
			rowsBefore[fixture.NetworkId] = model.Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
		}

		idsFile := filepath.Join(t.TempDir(), "deleted-network-ids.txt")
		parse := func(args ...string) *networkCleanupDeletedOptions {
			opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "cleanup-deleted"}, args...), "test")
			if err != nil {
				t.Fatal(err)
			}
			options, err := parseNetworkCleanupDeletedOptions(opts)
			if err != nil {
				t.Fatal(err)
			}
			return options
		}

		var stdout, stderr bytes.Buffer
		options := parse("--ids_file="+idsFile, "--page=1", "--count_chunk=1")
		if code := runNetworkCleanupDeleted(ctx, &stdout, &stderr, options); code != 0 {
			t.Fatalf("dry run exited %d: %s %s", code, stdout.String(), stderr.String())
		}
		wantIds := sortedUniqueNetworkIds([]server.Id{deletedA.NetworkId, deletedB.NetworkId, rowsOnlyNetworkId})
		listed, err := readNetworkIdsFile(idsFile)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, listed, wantIds)
		digest := networkCleanupDeletedDigest(wantIds)
		out := stdout.String()
		if !strings.Contains(out, "deleted networks: 3\n") || !strings.Contains(out, "digest: "+digest+"\n") || !strings.Contains(out, "clients: 4 active") {
			t.Fatalf("dry run output = %q", out)
		}
		connect.AssertEqual(t, rowsOnlyCount(), int64(2))
		for _, fixture := range []*model.Testing_DeletedNetworkFixture{deletedA, deletedB, live} {
			connect.AssertEqual(t, model.Testing_CountDeletedNetworkFixtureRows(ctx, fixture), rowsBefore[fixture.NetworkId])
		}

		// a digest that does not name the list changes nothing
		stdout.Reset()
		stderr.Reset()
		options = parse("--ids_file="+idsFile, "--commit", "--expect=0000000000000000")
		if code := runNetworkCleanupDeleted(ctx, &stdout, &stderr, options); code != 1 {
			t.Fatalf("a commit with another digest exited %d", code)
		}
		for _, fixture := range []*model.Testing_DeletedNetworkFixture{deletedA, deletedB, live} {
			connect.AssertEqual(t, model.Testing_CountDeletedNetworkFixtureRows(ctx, fixture), rowsBefore[fixture.NetworkId])
		}

		// the commit: everything but the clients, which wait, deactivated
		stdout.Reset()
		stderr.Reset()
		options = parse("--ids_file="+idsFile, "--network_pause=0s", "--count_chunk=2", "--commit", "--expect="+digest)
		if code := runNetworkCleanupDeleted(ctx, &stdout, &stderr, options); code != 0 {
			t.Fatalf("commit exited %d: %s %s", code, stdout.String(), stderr.String())
		}
		out = stdout.String()
		if strings.Count(out, "queued for the taskworker") != 2 || !strings.Contains(out, "1 networks without clients or devices: account_preferences=1 network_referral_code=1\n") || !strings.Contains(out, "done: 3 networks\n") {
			t.Fatalf("commit output = %q", out)
		}
		connect.AssertEqual(t, rowsOnlyCount(), int64(0))
		for _, fixture := range []*model.Testing_DeletedNetworkFixture{deletedA, deletedB} {
			rows := model.Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
			connect.AssertEqual(t, rows["network_client"], int64(2))
			connect.AssertEqual(t, rows["network_client_active"], int64(0))
			for _, table := range []string{"account_preferences", "account_api_key", "network_referral_code", "auth_code", "user_auth_reset"} {
				if 0 < rows[table] {
					t.Fatalf("%s still has %d rows after the commit", table, rows[table])
				}
			}
			var queued int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*) FROM pending_task WHERE args_json::jsonb->'deleted_network'->>'network_id' = $1`,
					fixture.NetworkId.String(),
				).Scan(&queued))
			})
			connect.AssertEqual(t, queued, 1)
		}
		connect.AssertEqual(t, model.Testing_CountDeletedNetworkFixtureRows(ctx, live), rowsBefore[live.NetworkId])

		// --start_after resumes after a listed network
		stdout.Reset()
		options = parse("--ids_file="+idsFile, "--start_after="+wantIds[0].String(), "--commit", "--expect="+digest)
		if code := runNetworkCleanupDeleted(ctx, &stdout, &stderr, options); code != 0 || !strings.Contains(stdout.String(), "done: 2 networks\n") {
			t.Fatalf("a resumed commit exited %d: %s", code, stdout.String())
		}
		if slices.Contains(wantIds, live.NetworkId) {
			t.Fatal("the live network was listed")
		}
		if _, err := os.Stat(idsFile); err != nil {
			t.Fatal(err)
		}
	})
}

// The command's usage parses in both forms, with every option, and a commit
// needs the list the dry run wrote.
func TestNetworkCleanupDeletedUsageParses(t *testing.T) {
	parse := func(args ...string) (*networkCleanupDeletedOptions, error) {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "cleanup-deleted"}, args...), "test")
		if err != nil {
			t.Fatal(err)
		}
		return parseNetworkCleanupDeletedOptions(opts)
	}
	options, err := parse()
	if err != nil || options.commit || options.pageCount != 10000 || options.countChunk != 200 || options.cleanup.ClientBatchCount != 200 {
		t.Fatalf("defaults = %+v, %v", options, err)
	}
	options, err = parse(
		"--ids_file=ids.txt", "--page=5", "--count_chunk=7", "--client_batch=3", "--row_batch=11",
		"--network_pause=1s", "--start_after=00000000-0000-0000-0000-000000000001", "--max_networks=9",
		"--commit", "--expect=0123456789abcdef",
	)
	if err != nil || !options.commit || options.expectDigest != "0123456789abcdef" || options.idsFile != "ids.txt" ||
		options.pageCount != 5 || options.countChunk != 7 || options.cleanup.ClientBatchCount != 3 ||
		options.cleanup.RowBatchCount != 11 || options.pause != time.Second || options.startAfter == nil || options.maxNetworks != 9 {
		t.Fatalf("options = %+v, %v", options, err)
	}
	if _, err := parse("--commit", "--expect=0123456789abcdef"); err == nil {
		t.Fatal("a commit without the dry run's list parsed")
	}
	if _, err := parse("--count_chunk=0"); err == nil {
		t.Fatal("a zero chunk parsed")
	}
	// the digest names the exact list, in order
	a, b := server.NewId(), server.NewId()
	if networkCleanupDeletedDigest([]server.Id{a, b}) == networkCleanupDeletedDigest([]server.Id{a}) ||
		networkCleanupDeletedDigest(sortedUniqueNetworkIds([]server.Id{b, a, b})) != networkCleanupDeletedDigest(sortedUniqueNetworkIds([]server.Id{a, b})) {
		t.Fatal("the digest does not name the sorted list")
	}
}

// --count_statement_timeout bounds the dry run's counts only, and --run_tag
// names the run's sessions with a tag an operator can match without quoting.
func TestNetworkCleanupDeletedRunTagAndCountTimeoutParse(t *testing.T) {
	parse := func(args ...string) (*networkCleanupDeletedOptions, error) {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "cleanup-deleted"}, args...), "test")
		if err != nil {
			t.Fatal(err)
		}
		return parseNetworkCleanupDeletedOptions(opts)
	}
	options, err := parse()
	if err != nil || options.cleanup.CountStatementTimeout != 0 || options.runTag != fmt.Sprintf("pid%d", os.Getpid()) {
		t.Fatalf("defaults = %+v, %v", options, err)
	}
	options, err = parse("--count_chunk=20", "--count_statement_timeout=10s", "--run_tag=d52-dry-1763390000")
	if err != nil || options.countChunk != 20 || options.cleanup.CountStatementTimeout != 10*time.Second || options.runTag != "d52-dry-1763390000" {
		t.Fatalf("options = %+v, %v", options, err)
	}
	connect.AssertEqual(t, networkCleanupDeletedApplicationName(options.runTag), "cleanup-deleted d52-dry-1763390000")
	// the commit takes a run tag, and no count timeout: it does not count
	options, err = parse("--ids_file=ids.txt", "--commit", "--expect=0123456789abcdef", "--run_tag=d52-canary-1")
	if err != nil || options.runTag != "d52-canary-1" {
		t.Fatalf("commit options = %+v, %v", options, err)
	}
	if _, err := parse("--ids_file=ids.txt", "--commit", "--expect=0123456789abcdef", "--count_statement_timeout=10s"); err == nil {
		t.Fatal("a commit with a count timeout parsed")
	}
	for _, timeout := range []string{"0s", "-1s", "ten"} {
		if _, err := parse("--count_statement_timeout=" + timeout); err == nil {
			t.Fatalf("--count_statement_timeout=%s parsed", timeout)
		}
	}
	for _, runTag := range []string{"a b", "x';--", "tag%", strings.Repeat("t", 41)} {
		if _, err := parse("--run_tag=" + runTag); err == nil {
			t.Fatalf("--run_tag=%q parsed", runTag)
		}
	}
	// the longest tag fits in application_name's 63 bytes
	if name := networkCleanupDeletedApplicationName(strings.Repeat("t", 40)); 63 < len(name) {
		t.Fatalf("application_name %q is %d bytes", name, len(name))
	}
}

// --skip_counts leaves named counts out of the dry run: it takes only the
// labels of the dry run's counts, and every one of them, and the commit, which
// does not count, refuses it.
func TestNetworkCleanupDeletedSkipCountsParse(t *testing.T) {
	parse := func(args ...string) (*networkCleanupDeletedOptions, error) {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "cleanup-deleted"}, args...), "test")
		if err != nil {
			t.Fatal(err)
		}
		return parseNetworkCleanupDeletedOptions(opts)
	}
	options, err := parse()
	if err != nil || options.skipCounts != nil || options.cleanup.CountSkipTables != nil {
		t.Fatalf("defaults = %+v, %v", options, err)
	}
	options, err = parse("--count_chunk=200", "--skip_counts=provide_key, network_extender,ctf_award_unlinked")
	want := map[string]bool{"provide_key": true, "network_extender": true, "ctf_award_unlinked": true}
	if err != nil || !maps.Equal(options.skipCounts, want) || !maps.Equal(options.cleanup.CountSkipTables, want) {
		t.Fatalf("options = %+v, %v", options, err)
	}
	// every count the dry run reports can be skipped
	for _, label := range model.DeletedNetworkCountLabels() {
		if _, err := parse("--skip_counts=" + label); err != nil {
			t.Fatalf("--skip_counts=%s: %v", label, err)
		}
	}
	// a label that names no count is refused, so a typo never counts what it
	// meant to skip
	for _, skip := range []string{"provide_keys", "network", "ctf_award", "pg_class", "Provide_Key", "provide_key,", "provide_key;drop"} {
		if _, err := parse("--skip_counts=" + skip); err == nil {
			t.Fatalf("--skip_counts=%q parsed", skip)
		}
	}
	if _, err := parse("--ids_file=ids.txt", "--commit", "--expect=0123456789abcdef", "--skip_counts=provide_key"); err == nil {
		t.Fatal("a commit with --skip_counts parsed")
	}
}

// The dry run's list and digest do not depend on --skip_counts. With it, the
// named counts are left out and reported as skipped, and every other count is
// as without it.
func TestNetworkCleanupDeletedSkipCountsKeepTheDigest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		deletedA := model.Testing_CreateDeletedNetworkFixture(ctx, "synthetic-a-"+server.NewId().String()[24:])
		deletedB := model.Testing_CreateDeletedNetworkFixture(ctx, "synthetic-b-"+server.NewId().String()[24:])
		removeNetworkAsBefore(t, deletedA)
		removeNetworkAsBefore(t, deletedB)
		networkIds := "--network_ids=" + deletedA.NetworkId.String() + "," + deletedB.NetworkId.String()
		// the dry run's output lines, by what comes before ": "
		run := func(args ...string) map[string]string {
			opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "cleanup-deleted"}, args...), "test")
			if err != nil {
				t.Fatal(err)
			}
			options, err := parseNetworkCleanupDeletedOptions(opts)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := runNetworkCleanupDeleted(ctx, &stdout, &stderr, options); code != 0 {
				t.Fatalf("dry run exited %d: %s %s", code, stdout.String(), stderr.String())
			}
			lines := map[string]string{}
			for _, line := range strings.Split(stdout.String(), "\n") {
				if key, value, ok := strings.Cut(line, ": "); ok {
					lines[key] = value
				}
			}
			return lines
		}
		all := run(networkIds, "--count_chunk=1", "--count_statement_timeout=10s")
		skipped := run(networkIds, "--count_chunk=1", "--count_statement_timeout=10s", "--skip_counts=provide_key,account_preferences,network_client")

		connect.AssertEqual(t, all["digest"], networkCleanupDeletedDigest(sortedUniqueNetworkIds([]server.Id{deletedA.NetworkId, deletedB.NetworkId})))
		connect.AssertEqual(t, skipped["digest"], all["digest"])
		connect.AssertEqual(t, skipped["deleted networks"], all["deleted networks"])
		connect.AssertEqual(t, all["rows provide_key"], "4")
		connect.AssertEqual(t, all["rows account_preferences"], "2")
		connect.AssertEqual(t, all["clients"], "4 active (deactivated first), 0 inactive and due, 0 inactive and waiting for the client delay")
		connect.AssertEqual(t, skipped["clients"], "0 active (deactivated first), 0 inactive and due, 0 inactive and waiting for the client delay")
		for _, label := range []string{"provide_key", "account_preferences", "network_client"} {
			if value, ok := skipped["rows "+label]; ok {
				t.Fatalf("the skipped count %s printed %s", label, value)
			}
			connect.AssertEqual(t, skipped["skipped "+label], "not counted (--skip_counts)")
		}
		for key, value := range all {
			if strings.HasPrefix(key, "rows ") && key != "rows provide_key" && key != "rows account_preferences" {
				connect.AssertEqual(t, skipped[key], value)
			}
		}
		connect.AssertEqual(t, all["skipped provide_key"], "")
	})
}

// The run's direct sessions, on the maintenance pool where the cleanup's
// counting and deleting run, carry the run's application_name, so an operator
// who stops the run finds exactly its backends. A session on the pooled
// default resource does not: through PgBouncer its server connection serves
// other clients too, and a cancel by the name could reach them.
func TestNetworkCleanupDeletedDirectSessionsCarryTheRunName(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		pushDirectMaintenanceResource(t)
		name := networkCleanupDeletedApplicationName("test-" + server.NewId().String()[24:])
		server.SetPgDirectApplicationName(name)
		t.Cleanup(func() { server.SetPgDirectApplicationName("") })
		var mainName, maintenanceName string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&mainName))
		})
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			server.Raise(tx.QueryRow(ctx, `SELECT current_setting('application_name')`).Scan(&maintenanceName))
		})
		connect.AssertEqual(t, maintenanceName, name)
		if mainName == name {
			t.Fatalf("a session on the pooled default resource carries the run's name %q", name)
		}
	})
}

// As in production, the maintenance resource reaches the database directly;
// the local test vault has none, so this points one at the same database until
// the test ends.
func pushDirectMaintenanceResource(t testing.TB) {
	t.Helper()
	pg := server.Vault.RequireSimpleResource(server.DefaultPgVaultResourceName)
	quoted := func(key string) string {
		b, err := json.Marshal(pg.RequireString(key))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	maintenance := fmt.Sprintf("authority: %s\nuser: %s\npassword: %s\ndb: %s\n", quoted("authority"), quoted("user"), quoted("password"), quoted("db"))
	t.Cleanup(server.PgReset)
	t.Cleanup(server.Vault.PushSimpleResource(server.MaintenancePgVaultResourceName, []byte(maintenance)))
}

// Every session the dry run opens starts with the dry run's bounds, whatever
// its role's defaults: statement_timeout 30 s, transaction_timeout 2 minutes
// and idle_in_transaction_session_timeout 30 s, as startup parameters, on both
// pools (a read-only process opens both on the direct maintenance resource)
// and through every entry point. The commit's sessions are left to the role's
// defaults, and a run tag names them all.
func TestNetworkCleanupDeletedDryRunSessionsAreBounded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		pushDirectMaintenanceResource(t)
		t.Cleanup(func() { server.SetPgDirectApplicationName("") })
		t.Cleanup(server.Testing_ReleasePgReadOnly)

		type sessionBounds struct {
			ApplicationName string
			// each bound's value in milliseconds, and where it came from
			StatementTimeout         string
			StatementSource          string
			TransactionTimeout       string
			TransactionSource        string
			IdleInTransactionTimeout string
			IdleInTransactionSource  string
		}
		const boundsSql = `
			SELECT
				current_setting('application_name'),
				(SELECT setting FROM pg_settings WHERE name = 'statement_timeout'),
				(SELECT source FROM pg_settings WHERE name = 'statement_timeout'),
				(SELECT setting FROM pg_settings WHERE name = 'transaction_timeout'),
				(SELECT source FROM pg_settings WHERE name = 'transaction_timeout'),
				(SELECT setting FROM pg_settings WHERE name = 'idle_in_transaction_session_timeout'),
				(SELECT source FROM pg_settings WHERE name = 'idle_in_transaction_session_timeout')
		`
		read := func(query interface {
			QueryRow(context.Context, string, ...any) pgx.Row
		}) sessionBounds {
			var b sessionBounds
			server.Raise(query.QueryRow(ctx, boundsSql).Scan(
				&b.ApplicationName,
				&b.StatementTimeout, &b.StatementSource,
				&b.TransactionTimeout, &b.TransactionSource,
				&b.IdleInTransactionTimeout, &b.IdleInTransactionSource,
			))
			return b
		}
		// the sessions of every entry point: the main pool and the
		// maintenance pool, each with and without a transaction
		sessions := func() map[string]sessionBounds {
			out := map[string]sessionBounds{}
			server.Db(ctx, func(conn server.PgConn) { out["Db"] = read(conn) })
			server.Tx(ctx, func(tx server.PgTx) { out["Tx"] = read(tx) })
			server.MaintenanceDb(ctx, func(conn server.PgConn) { out["MaintenanceDb"] = read(conn) })
			server.MaintenanceTx(ctx, func(tx server.PgTx) { out["MaintenanceTx"] = read(tx) })
			return out
		}

		dryRun := &networkCleanupDeletedOptions{runTag: "test-dry-" + server.NewId().String()[24:]}
		name := configureNetworkCleanupDeletedSessions(dryRun)
		connect.AssertEqual(t, name, networkCleanupDeletedApplicationName(dryRun.runTag))
		want := sessionBounds{
			ApplicationName:          name,
			StatementTimeout:         "30000",
			StatementSource:          "client",
			TransactionTimeout:       "120000",
			TransactionSource:        "client",
			IdleInTransactionTimeout: "30000",
			IdleInTransactionSource:  "client",
		}
		for entry, got := range sessions() {
			if got != want {
				t.Fatalf("a dry run session through %s has %+v, want %+v", entry, got, want)
			}
		}

		// the commit writes: its process is not read only, and its sessions
		// keep the role's own bounds
		server.Testing_ReleasePgReadOnly()
		commit := &networkCleanupDeletedOptions{runTag: "test-commit-" + server.NewId().String()[24:], commit: true}
		configureNetworkCleanupDeletedSessions(commit)
		for entry, got := range sessions() {
			if got.StatementSource == "client" || got.TransactionSource == "client" || got.IdleInTransactionSource == "client" {
				t.Fatalf("a commit session through %s carries the dry run's bounds: %+v", entry, got)
			}
		}
	})
}
