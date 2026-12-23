// The relay walk's slice reads (GetStEpochExtenderRelay) run without JIT
// compilation, each in a read-only transaction of its own, and leave the
// maintenance session's own setting as it was.
//
// The defect (2026-12-17): each slice's statement was planned with JIT on Main.
// Its join reads two tables of 25 partitions each, so an hour's slice compiled
// about 1,400 functions, past every JIT threshold, about 90% of the slice's
// time, and the relay walks of epochs 9 and 10 took 1,286 s of the 1,518 s
// build of epoch 10's B-24h shadow close.
package model

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The setting a statement runs under, read on its own connection.
const stRelayJitProbeSql = `SELECT current_setting('jit') AS st_relay_jit_probe`

// One relay slice statement exactly as the walk sent it, and what its
// connection held when it started.
type stRelayJitRead struct {
	sql  string
	args []any
	// the connection's transaction status: 'T' in a transaction block
	txStatus byte
	// the jit setting in the statement's own transaction, read just before it
	jit string
	// the settings its transaction applied before it
	settings []string
	// the session's jit setting before its transaction began and after it
	// ended; empty when it ran in no transaction of its own
	sessionBefore, sessionAfter string
}

// Observes the walk's statements on every connection of the test database:
// each transaction's settings since its BEGIN, and at each relay slice
// statement, the transaction status and the jit setting on the same
// connection, inside the same transaction, just before the statement runs.
type stRelayJitCapture struct {
	stateLock     sync.Mutex
	connSettings  map[*pgx.Conn][]string
	sessionBefore map[*pgx.Conn]string
	open          map[*pgx.Conn][]*stRelayJitRead
	reads         []*stRelayJitRead
}

func newStRelayJitCapture() *stRelayJitCapture {
	return &stRelayJitCapture{
		connSettings:  map[*pgx.Conn][]string{},
		sessionBefore: map[*pgx.Conn]string{},
		open:          map[*pgx.Conn][]*stRelayJitRead{},
	}
}

// The jit setting on conn now, from the tracer itself: the connection is idle
// between statements when a trace starts or ends.
func stRelayJitProbe(ctx context.Context, conn *pgx.Conn) string {
	var jit string
	if err := conn.QueryRow(ctx, stRelayJitProbeSql).Scan(&jit); err != nil {
		return "unreadable: " + err.Error()
	}
	return jit
}

func (self *stRelayJitCapture) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := strings.ToLower(strings.TrimSpace(data.SQL))
	switch {
	case data.SQL == stRelayJitProbeSql:
	case strings.HasPrefix(sql, "begin"):
		before := stRelayJitProbe(ctx, conn)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.connSettings[conn] = nil
		self.sessionBefore[conn] = before
	case strings.HasPrefix(sql, "set ") || strings.Contains(sql, "set_config("):
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.connSettings[conn] = append(self.connSettings[conn], data.SQL)
	case data.SQL == stEpochExtenderRelaySql:
		read := &stRelayJitRead{sql: data.SQL, args: append([]any(nil), data.Args...), txStatus: conn.PgConn().TxStatus()}
		read.jit = stRelayJitProbe(ctx, conn)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		read.settings = append([]string(nil), self.connSettings[conn]...)
		if read.txStatus == 'T' {
			read.sessionBefore = self.sessionBefore[conn]
			self.open[conn] = append(self.open[conn], read)
		}
		self.reads = append(self.reads, read)
	}
	return ctx
}

// Once a transaction ends, the session's own setting is read again for the
// relay statements it ran.
func (self *stRelayJitCapture) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	tag := strings.ToLower(data.CommandTag.String())
	if tag != "rollback" && tag != "commit" {
		return
	}
	self.stateLock.Lock()
	open := self.open[conn]
	delete(self.open, conn)
	self.connSettings[conn] = nil
	self.stateLock.Unlock()
	if len(open) == 0 {
		return
	}
	after := stRelayJitProbe(ctx, conn)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, read := range open {
		read.sessionAfter = after
	}
}

// Whether a setting statement holds only for its transaction.
func stRelayJitSettingIsLocal(setting string) bool {
	sql := strings.ToLower(strings.Join(strings.Fields(setting), " "))
	return strings.HasPrefix(sql, "set local ") || (strings.Contains(sql, "set_config(") && strings.Contains(sql, ", true)"))
}

// Whether a setting statement turns JIT off.
func stRelayJitSettingTurnsJitOff(setting string) bool {
	sql := strings.ToLower(strings.Join(strings.Fields(setting), " "))
	return strings.Contains(sql, "jit = off") || strings.Contains(sql, "jit to off") || strings.Contains(sql, "'jit', 'off'")
}

// The plan of one relay statement replayed in a transaction where JIT is on
// and every threshold is zero, a stand-in for Main's cost of an hour's slice
// (about a million, past jit_optimize_above_cost), after the given settings:
// whether JIT is available, the jit setting the statement runs under, and its
// JIT section, nil when nothing was compiled.
func stRelayJitReplay(ctx context.Context, read *stRelayJitRead, settings []string) (available bool, jit string, compiled any) {
	var planJson string
	server.Tx(ctx, func(tx server.PgTx) {
		for _, setting := range []string{`SET LOCAL jit = on`, `SET LOCAL jit_above_cost = 0`, `SET LOCAL jit_inline_above_cost = 0`, `SET LOCAL jit_optimize_above_cost = 0`} {
			server.RaisePgResult(tx.Exec(ctx, setting))
		}
		for _, setting := range settings {
			server.RaisePgResult(tx.Exec(ctx, setting))
		}
		server.Raise(tx.QueryRow(ctx, `SELECT pg_jit_available(), current_setting('jit')`).Scan(&available, &jit))
		server.Raise(tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+read.sql, read.args...).Scan(&planJson))
	})
	var plans []map[string]any
	if err := json.Unmarshal([]byte(planJson), &plans); err != nil || len(plans) != 1 {
		panic("unreadable plan " + planJson)
	}
	return available, jit, plans[0]["JIT"]
}

// Every slice of the walk reads its statement in a read-only transaction of
// its own with JIT off, set for that transaction alone: inside it, the
// statement runs with jit=off, and replayed under the same settings at a cost
// past every threshold it compiles nothing. The session keeps its own setting
// after each slice, and the totals are the walk's as before.
func TestStExtenderDbRelaySliceReadsRunWithoutJit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newStRelayDbFixture(t)

		capture := newStRelayJitCapture()
		var relay *StEpochExtenderRelay
		func() {
			scope, err := server.NewTestPgQueryScope(ctx, capture)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := scope.Close(); err != nil {
					t.Error(err)
				}
			}()
			relay, err = GetStEpochExtenderRelay(ctx, 8, f.start, f.end, f.amendment, f.measurement, DefaultStEpochRelaySettings())
			if err != nil {
				t.Fatal(err)
			}
		}()
		if !maps.Equal(relay.ClientIdRelayBytes, f.want) || relay.Contracts != 4 {
			t.Fatalf("relay %v in %d contracts, want %v in 4", relay.ClientIdRelayBytes, relay.Contracts, f.want)
		}
		// the window's three hours and the day's lookback, an hour a slice
		if len(capture.reads) != 27 {
			t.Fatalf("the walk sent %d slice statements, want 27", len(capture.reads))
		}

		for i, read := range capture.reads {
			if read.txStatus != 'T' {
				t.Fatalf("slice statement %d ran outside a transaction of its own (status %c), with jit=%s", i, read.txStatus, read.jit)
			}
			if read.jit != "off" {
				t.Fatalf("slice statement %d ran with jit=%s; settings before it: %q", i, read.jit, read.settings)
			}
			turnsJitOff := false
			for _, setting := range read.settings {
				if !stRelayJitSettingIsLocal(setting) {
					t.Fatalf("slice statement %d's transaction applied a session setting: %s", i, setting)
				}
				turnsJitOff = turnsJitOff || stRelayJitSettingTurnsJitOff(setting)
			}
			if !turnsJitOff {
				t.Fatalf("slice statement %d's transaction did not turn JIT off itself: %q", i, read.settings)
			}
			if read.sessionBefore == "" || read.sessionAfter != read.sessionBefore {
				t.Fatalf("slice statement %d's session jit was %q before its transaction and %q after", i, read.sessionBefore, read.sessionAfter)
			}

			available, jit, compiled := stRelayJitReplay(ctx, read, read.settings)
			if jit != "off" || compiled != nil {
				t.Fatalf("slice statement %d replayed under its settings ran with jit=%s (available %t) and compiled %v", i, jit, available, compiled)
			}
		}

		// the stand-in compiles the statement without the slice's settings,
		// where the server has JIT
		available, jit, compiled := stRelayJitReplay(ctx, capture.reads[0], nil)
		if jit != "on" {
			t.Fatalf("the replay without the slice's settings ran with jit=%s", jit)
		}
		if available && compiled == nil {
			t.Fatalf("the replay at a zero threshold compiled nothing with JIT on")
		}
		if !available {
			t.Logf("this server has no JIT provider; the slices' settings are checked, the compile is not")
		}
	})
}
