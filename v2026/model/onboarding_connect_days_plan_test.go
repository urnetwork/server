package model

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// One statement that names network_client_connection, with its arguments.
type connectionReadStatement struct {
	sql  string
	args []any
}

// Records the statements that name network_client_connection.
type connectionReadTrace struct {
	stateLock  sync.Mutex
	statements []connectionReadStatement
}

func (self *connectionReadTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "network_client_connection") {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.statements = append(self.statements, connectionReadStatement{sql: data.SQL, args: slices.Clone(data.Args)})
	}
	return ctx
}

// Nothing to record after a statement.
func (self *connectionReadTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// NetworkConnectDays runs once per network of a scan, so it reads a network's
// connections by its clients' ids and never walks the connections of all
// networks. The planner is offered no nested loop: a statement it may join
// another way then reads every connection, whatever the tables hold, and one
// that probes per client has no other plan.
func TestNetworkConnectDaysReadsOnlyTheNetworksConnections(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()

		trace := &connectionReadTrace{}
		scope, err := server.NewTestPgQueryScope(ctx, trace)
		server.Raise(err)
		func() {
			defer func() { server.Raise(scope.Close()) }()
			NetworkConnectDays(ctx, server.NewId(), time.Time{})
		}()
		if len(trace.statements) != 1 {
			t.Fatalf("%d statements read the connections, want 1", len(trace.statements))
		}
		statement := trace.statements[0]

		type planNode struct {
			NodeType       string            `json:"Node Type"`
			Relation       string            `json:"Relation Name"`
			IndexCondition string            `json:"Index Cond"`
			Plans          []json.RawMessage `json:"Plans"`
		}
		var plans []struct {
			Plan json.RawMessage `json:"Plan"`
		}
		var raw []byte
		server.Tx(ctx, func(tx server.PgTx) {
			for _, setting := range []string{
				`SET LOCAL enable_nestloop = off`,
				`SET LOCAL enable_seqscan = off`,
				`SET LOCAL enable_bitmapscan = off`,
			} {
				server.RaisePgResult(tx.Exec(ctx, setting))
			}
			server.Raise(tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+statement.sql, statement.args...).Scan(&raw))
		})
		server.Raise(json.Unmarshal(raw, &plans))
		if len(plans) != 1 {
			t.Fatalf("%d plans for one statement", len(plans))
		}

		reads := 0
		var inspect func(nodeJson json.RawMessage)
		inspect = func(nodeJson json.RawMessage) {
			var node planNode
			server.Raise(json.Unmarshal(nodeJson, &node))
			if node.Relation == "network_client_connection" {
				reads += 1
				if !strings.Contains(node.IndexCondition, "client_id = network_client.client_id") {
					t.Errorf("%s reads the connections of every network (index condition %q)", node.NodeType, node.IndexCondition)
				}
			}
			for _, child := range node.Plans {
				inspect(child)
			}
		}
		inspect(plans[0].Plan)
		if reads != 1 {
			t.Errorf("the plan reads the connections %d times, want 1", reads)
		}
		if t.Failed() {
			t.Logf("%s\n%s", statement.sql, raw)
		}
	})
}
