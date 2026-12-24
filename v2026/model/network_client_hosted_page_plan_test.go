package model

// The pages of the two hosted client reaps, against the texts they replaced:
//   - a page asks its two questions with index lookups for its own rows, never
//     from a hash of the whole proxy_device_config or of every open connection;
//   - the answers and their order are the ones the EXISTS texts gave.
//
// The rows are generated, with ids from md5, on the migrated test schema.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// retiredHostedNetworkClientPageSql as it ran with EXISTS.
const retiredHostedNetworkClientPageExistsSql = `
	SELECT
		network_client.client_id,
		network_client.deactivate_time,
		EXISTS (
			SELECT 1 FROM proxy_device_config
			WHERE proxy_device_config.client_id = network_client.source_client_id
		) AND NOT EXISTS (
			SELECT 1 FROM network_client_connection
			WHERE
				network_client_connection.client_id = network_client.client_id AND
				network_client_connection.connected
		)
	FROM network_client
	WHERE
		NOT network_client.active AND
		network_client.source_client_id IS NOT NULL AND
		(network_client.deactivate_time, network_client.client_id) > ($1, $2) AND
		network_client.deactivate_time < $3
	ORDER BY network_client.deactivate_time, network_client.client_id
	LIMIT $4
`

// hostedProxyReapPageSql as it ran with EXISTS.
const hostedProxyReapPageExistsSql = `
	SELECT
		proxy_device_config.proxy_id,
		network_client.client_id,
		COALESCE(
			NOT network_client.active AND
			COALESCE(network_client.deactivate_time, network_client.create_time) < $2 AND
			NOT EXISTS (
				SELECT 1 FROM network_client_connection
				WHERE
					network_client_connection.client_id = network_client.client_id AND
					network_client_connection.connected
			),
			false
		)
	FROM proxy_device_config
	LEFT JOIN network_client ON network_client.client_id = proxy_device_config.client_id
	WHERE proxy_device_config.proxy_id > $1
	ORDER BY proxy_device_config.proxy_id
	LIMIT $3
`

// A plan node of EXPLAIN (ANALYZE, BUFFERS, VERBOSE, FORMAT JSON).
type hostedPagePlanNode struct {
	NodeType     string               `json:"Node Type"`
	RelationName string               `json:"Relation Name"`
	ActualRows   float64              `json:"Actual Rows"`
	ActualLoops  float64              `json:"Actual Loops"`
	FilteredRows float64              `json:"Rows Removed by Filter"`
	SharedHits   int64                `json:"Shared Hit Blocks"`
	SharedReads  int64                `json:"Shared Read Blocks"`
	Plans        []hostedPagePlanNode `json:"Plans"`
}

// One run of a page: whether its plan answers a question from a hash of a
// whole table, the rows it visited in each table, and the pages it read.
type hostedPagePlan struct {
	hashed       bool
	visitedRows  map[string]float64
	sharedBlocks int64
}

// Runs the statement in a transaction that rolls back, so a delete's plan can
// be read too.
func explainHostedPage(t testing.TB, ctx context.Context, sql string, args ...any) hostedPagePlan {
	t.Helper()
	plan := hostedPagePlan{visitedRows: map[string]float64{}}
	server.Db(ctx, func(conn server.PgConn) {
		tx, err := conn.Begin(ctx)
		server.Raise(err)
		defer tx.Rollback(context.WithoutCancel(ctx))
		var raw []byte
		server.Raise(tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, VERBOSE, TIMING OFF, FORMAT JSON) "+sql, args...).Scan(&raw))
		// the target list, where the page asks, prints a hashed question so
		plan.hashed = strings.Contains(string(raw), "hashed SubPlan")
		var plans []struct {
			Plan hostedPagePlanNode `json:"Plan"`
		}
		server.Raise(json.Unmarshal(raw, &plans))
		var walk func(node hostedPagePlanNode)
		walk = func(node hostedPagePlanNode) {
			if node.RelationName != "" {
				plan.visitedRows[node.RelationName] += (node.ActualRows + node.FilteredRows) * node.ActualLoops
			}
			for _, child := range node.Plans {
				walk(child)
			}
		}
		walk(plans[0].Plan)
		plan.sharedBlocks = plans[0].Plan.SharedHits + plans[0].Plan.SharedReads
	}, server.OptNoRetry())
	return plan
}

// count hosted proxies retired three days before now, each with one window
// retired as long ago, and an open connection of another client for each.
func insertHostedPagePlanRows(t testing.TB, ctx context.Context, now time.Time, count int) {
	t.Helper()
	retired := now.Add(-72 * time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time, active, deactivate_time, source_client_id)
			SELECT md5('hosted-page-proxy-'||n)::uuid, md5('hosted-page-network')::uuid, md5('hosted-page-device-'||n)::uuid, 'test',
				$1::timestamp, $1::timestamp, false, $1::timestamp + n * interval '1 millisecond', NULL::uuid
			FROM generate_series(1, $2::integer) AS n
			UNION ALL
			SELECT md5('hosted-page-window-'||n)::uuid, md5('hosted-page-network')::uuid, md5('hosted-page-device-'||n)::uuid, 'test',
				$1::timestamp, $1::timestamp, false, $1::timestamp + n * interval '1 millisecond', md5('hosted-page-proxy-'||n)::uuid
			FROM generate_series(1, $2::integer) AS n
		`, retired, count))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json)
			SELECT md5('hosted-page-config-'||n)::uuid, md5('hosted-page-proxy-'||n)::uuid, md5('hosted-page-instance-'||n)::uuid, '{}'
			FROM generate_series(1, $1::integer) AS n
		`, count))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, connection_host, connection_service, connection_block)
			SELECT md5('hosted-page-other-'||n)::uuid, md5('hosted-page-connection-'||n)::uuid, true, $1::timestamp, 'connect.example', 'connect', 'test'
			FROM generate_series(1, $2::integer) AS n
		`, now, count))
	})
	server.Db(ctx, func(conn server.PgConn) {
		server.RaisePgResult(conn.Exec(ctx, `ANALYZE network_client; ANALYZE proxy_device_config; ANALYZE network_client_connection`))
	})
}

// Root cause: PostgreSQL chose how to answer a page's EXISTS by every retired
// child it expected below the LIMIT, so each page hashed every proxy config
// and every open connection before its first row. A page of 100 now visits at
// most one row of each table for each of its rows, however large they are.
// Before the change this failed with "the page answers from a hash of a whole
// table".
func TestHostedReapPagesReadOnlyTheirOwnRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		const count = 6000
		const pageCount = 100
		insertHostedPagePlanRows(t, ctx, now, count)
		horizon := now.Add(-48 * time.Hour)

		for _, page := range []struct {
			name      string
			sql       string
			existsSql string
			args      []any
			// the tables the page asks about
			tables []string
		}{
			{
				name:      "retired windows",
				sql:       retiredHostedNetworkClientPageSql,
				existsSql: retiredHostedNetworkClientPageExistsSql,
				args:      []any{time.Time{}, server.Id{}, horizon, pageCount},
				tables:    []string{"proxy_device_config", "network_client_connection"},
			},
			{
				name:      "hosted proxies",
				sql:       hostedProxyReapPageSql,
				existsSql: hostedProxyReapPageExistsSql,
				args:      []any{server.Id{}, horizon, pageCount},
				tables:    []string{"network_client_connection"},
			},
		} {
			// the fixture is large enough to show the root cause
			existsPlan := explainHostedPage(t, ctx, page.existsSql, page.args...)
			if !existsPlan.hashed {
				t.Fatalf("%s: the EXISTS text is not answered from a hash; the test no longer sees the root cause", page.name)
			}
			plan := explainHostedPage(t, ctx, page.sql, page.args...)
			if plan.hashed {
				t.Fatalf("%s: the page answers from a hash of a whole table", page.name)
			}
			for _, table := range page.tables {
				if existsPlan.visitedRows[table] < count {
					t.Fatalf("%s: the EXISTS text visited %.0f rows of %s, not all %d; the test no longer sees the root cause", page.name, existsPlan.visitedRows[table], table, count)
				}
				if pageCount < plan.visitedRows[table] {
					t.Fatalf("%s: a page of %d visited %.0f rows of %s", page.name, pageCount, plan.visitedRows[table], table)
				}
				t.Logf("%s: a page of %d visited %.0f rows of %s, %.0f with EXISTS", page.name, pageCount, plan.visitedRows[table], table, existsPlan.visitedRows[table])
			}
		}

		// a full page of the default size stays within a few lookups a row; an
		// upper bound only, since hashing test-sized tables is cheap too
		settings := DefaultRetiredHostedNetworkClientReapSettings()
		plan := explainHostedPage(t, ctx, retiredHostedNetworkClientPageSql, time.Time{}, server.Id{}, horizon, settings.BatchCount)
		if 20*int64(settings.BatchCount) <= plan.sharedBlocks {
			t.Fatalf("a full page of %d read %d database pages", settings.BatchCount, plan.sharedBlocks)
		}
		t.Logf("a full page of %d read %d database pages", settings.BatchCount, plan.sharedBlocks)

		// the proxies' delete takes a page's ids; its plan is logged, not pinned
		clientIds := []server.Id{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT client_id FROM network_client WHERE source_client_id IS NULL ORDER BY client_id LIMIT $1`, pageCount)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					server.Raise(result.Scan(&clientId))
					clientIds = append(clientIds, clientId)
				}
			})
		})
		deletePlan := explainHostedPage(t, ctx, removeHostedProxyClientsSql, clientIds, horizon)
		t.Logf("the delete of %d proxies visited %.0f open connections of %d", len(clientIds), deletePlan.visitedRows["network_client_connection"], count)
	})
}

// The rows a page statement returns, each as text, in order.
func hostedPageRows(ctx context.Context, sql string, args ...any) (rows []string) {
	server.Db(ctx, func(conn server.PgConn) {
		rows = nil
		result, err := conn.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				values, err := result.Values()
				server.Raise(err)
				rows = append(rows, fmt.Sprintf("%v", values))
			}
		})
	})
	return
}

// Every combination the pages decide on: a parent that is not hosted, hosted
// with one config, with two, or hosted without a client row; no connection,
// only closed ones, one open, and open and closed together; active, inactive
// and undated clients on both sides of the horizon; and deactivation times
// that several clients share. At every page size the pages return the rows,
// the order and the answers of the EXISTS texts.
func TestHostedReapPagesAnswerAsTheExistsTexts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		horizon := now.Add(-48 * time.Hour)
		const count = 960
		server.Tx(ctx, func(tx server.PgTx) {
			// parent n: n%4 is 0 not hosted, 1 one config, 2 two configs, 3 one
			// config and no client row
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json)
				SELECT md5('hosted-page-config-'||n||'-'||config)::uuid, md5('hosted-page-proxy-'||n)::uuid, md5('hosted-page-instance-'||n||'-'||config)::uuid, '{}'
				FROM generate_series(1, $1::integer) AS n
				CROSS JOIN generate_series(1, 2) AS config
				WHERE n % 4 <> 0 AND (config = 1 OR n % 4 = 2)
			`, count))
			// n/16%4 is 0 active, 1 before the horizon, 2 after it, 3 inactive
			// without a deactivation time; three in a row share a time
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time, active, deactivate_time, source_client_id)
				SELECT
					md5('hosted-page-'||kind||'-'||n)::uuid, md5('hosted-page-network')::uuid, md5('hosted-page-device-'||n)::uuid, 'test',
					$1::timestamp - interval '1 day', $1::timestamp, n / 16 % 4 = 0,
					CASE n / 16 % 4
						WHEN 1 THEN $1::timestamp - (n / 3) * interval '1 second' - interval '1 second'
						WHEN 2 THEN $1::timestamp + (n / 3) * interval '1 second'
					END,
					CASE WHEN kind = 'window' THEN md5('hosted-page-proxy-'||n)::uuid END
				FROM generate_series(1, $2::integer) AS n
				CROSS JOIN unnest(ARRAY['proxy', 'window']) AS kind
				WHERE kind = 'window' OR n % 4 <> 3
			`, horizon, count))
			// n/4%4 is 0 no connection, 1 one closed, 2 one open, 3 two open and
			// one closed
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, disconnect_time, connection_host, connection_service, connection_block)
				SELECT
					md5('hosted-page-'||kind||'-'||n)::uuid, md5('hosted-page-connection-'||kind||'-'||n||'-'||connection)::uuid,
					connection > 1, $1::timestamp, CASE WHEN connection = 1 THEN $1::timestamp END, 'connect.example', 'connect', 'test'
				FROM generate_series(1, $2::integer) AS n
				CROSS JOIN unnest(ARRAY['proxy', 'window']) AS kind
				CROSS JOIN generate_series(1, 3) AS connection
				WHERE CASE n / 4 % 4 WHEN 0 THEN false WHEN 1 THEN connection = 1 WHEN 2 THEN connection = 2 ELSE true END
			`, horizon, count))
		})

		compare := func(name string, sql string, existsSql string, args ...any) []string {
			rows := hostedPageRows(ctx, sql, args...)
			existsRows := hostedPageRows(ctx, existsSql, args...)
			if !slices.Equal(rows, existsRows) {
				t.Fatalf("%s: the page returned\n%s\nwant\n%s", name, strings.Join(rows, "\n"), strings.Join(existsRows, "\n"))
			}
			return rows
		}
		reapable := func(rows []string) (count int) {
			for _, row := range rows {
				if strings.HasSuffix(row, " true]") {
					count += 1
				}
			}
			return
		}

		// a quarter of the windows are before the horizon; of those three in
		// four are hosted and two in four hold no open connection
		windows := compare("retired windows", retiredHostedNetworkClientPageSql, retiredHostedNetworkClientPageExistsSql, time.Time{}, server.Id{}, horizon, count)
		if len(windows) != count/4 || reapable(windows) != count/4*3/4/2 {
			t.Fatalf("retired windows: %d rows, %d reapable", len(windows), reapable(windows))
		}
		// one config for two in four parents, two for one in four; of the
		// clients that exist a quarter is inactive before the horizon and a
		// quarter undated but created before it, half without an open connection
		proxies := compare("hosted proxies", hostedProxyReapPageSql, hostedProxyReapPageExistsSql, server.Id{}, horizon, 2*count)
		if len(proxies) != count || reapable(proxies) != count*3/4/2/2 {
			t.Fatalf("hosted proxies: %d rows, %d reapable", len(proxies), reapable(proxies))
		}

		// the same from cursors within the pages, ties included
		for _, pageCount := range []int{1, 7, 64} {
			cursor := RetiredHostedNetworkClientCursor{}
			for walked := 0; walked < 3*64; walked += pageCount {
				compare("retired windows", retiredHostedNetworkClientPageSql, retiredHostedNetworkClientPageExistsSql, cursor.DeactivateTime, cursor.ClientId, horizon, pageCount)
				server.Db(ctx, func(conn server.PgConn) {
					var reapable bool
					server.Raise(conn.QueryRow(ctx, retiredHostedNetworkClientPageSql+` OFFSET $5`,
						cursor.DeactivateTime, cursor.ClientId, horizon, 1, pageCount-1).Scan(&cursor.ClientId, &cursor.DeactivateTime, &reapable))
				})
			}
			proxyId := server.Id{}
			for walked := 0; walked < 3*64; walked += pageCount {
				compare("hosted proxies", hostedProxyReapPageSql, hostedProxyReapPageExistsSql, proxyId, horizon, pageCount)
				server.Db(ctx, func(conn server.PgConn) {
					var clientId *server.Id
					var reapable bool
					server.Raise(conn.QueryRow(ctx, hostedProxyReapPageSql+` OFFSET $4`,
						proxyId, horizon, 1, pageCount-1).Scan(&proxyId, &clientId, &reapable))
				})
			}
		}
	})
}
