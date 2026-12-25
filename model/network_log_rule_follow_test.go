//go:build sidecar_pending

package model

// The rule for new networks as each process follows it (network_log_rule_follow.go): sidecar.yml's own_storage starts it
// once, every process that looks finds it, one that starts later has it before it serves, and the file cannot take it
// back. Without the switch nothing starts it. Under -tags sidecar_pending, since network_log_rule is MG2's.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Since when the database holds the rule, nil for not yet.
func testingOwnStorageRuleTime(ctx context.Context) (ruleTime *time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT own_storage_time FROM network_log_rule WHERE rule_id = 1`).Scan(&ruleTime))
	})
	return
}

// A process that follows the rule from its start, quickly.
func testingFollowOwnStorageRule(ctx context.Context) (stop func()) {
	return FollowNetworkOwnStorageRule(ctx, &NetworkOwnStorageRuleSettings{PollInterval: 10 * time.Millisecond, ReadTimeout: 5 * time.Second})
}

// Waits until this process follows the rule.
func testingAwaitOwnStorageRule(t testing.TB) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !GetNetworkLogLocalSettings().CommunityLocal; time.Sleep(5 * time.Millisecond) {
		if deadline.Before(time.Now()) {
			t.Fatal("the process does not follow the rule")
		}
	}
}

// No file, a file without the key, one that says false and one that does not parse: nothing starts the rule, at a
// process's start or at any look after it.
func TestOwnStorageRuleIsOffUntilTheFileSaysSo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
		settings := DefaultNetworkOwnStorageRuleSettings()
		look := func(name string) {
			t.Helper()
			for range 3 {
				on, err := lookNetworkOwnStorageRule(ctx, settings)
				if on || err != nil {
					t.Fatalf("%s: on %t, %v", name, on, err)
				}
			}
			if GetNetworkLogLocalSettings().CommunityLocal || testingOwnStorageRuleTime(ctx) != nil {
				t.Fatalf("%s: the rule is on", name)
			}
		}
		server.Testing_ForgetSidecarConfig()
		look("no file")
		for _, yaml := range []string{
			"sidecar:\n  dnsedge: {enabled: true}\n",
			"sidecar:\n  own_storage: {enabled: false}\n",
			"sidecar:\n  own_storage: {}\n",
			"sidecar:\n  own_storage: {enabled: true\n",
		} {
			func() {
				defer server.Testing_PushSidecarConfig(yaml)()
				look(yaml)
			}()
		}

		stop := testingFollowOwnStorageRule(ctx)
		time.Sleep(100 * time.Millisecond)
		stop()
		connect.AssertEqual(t, GetNetworkLogLocalSettings().CommunityLocal, false)
		connect.AssertEqual(t, testingOwnStorageRuleTime(ctx) == nil, true)
	})
}

// The switch turned on under a running process starts the rule at once and for good: a log our servers hold stays, the
// other setting of the process is left as it was, a second process keeps the first one's start, and with the switch off
// again, or the file broken, one that starts later follows the rule before its install returns.
func TestOwnStorageRuleStartsOnceAndIsFollowedByEveryProcess(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true})()
		held := testingSidecarLimitNetwork(t, ctx)
		testDnsCommunityHead(ctx, held)
		connect.AssertEqual(t, testingLogHeld(ctx, held), false)

		pop := server.Testing_PushSidecarConfig("sidecar:\n  own_storage: {enabled: false}\n")
		defer pop()
		stop := testingFollowOwnStorageRule(ctx)
		defer stop()
		time.Sleep(50 * time.Millisecond)
		connect.AssertEqual(t, testingOwnStorageRuleTime(ctx) == nil, true)
		before := server.NowUtc().Add(-time.Second)
		popOn := server.Testing_PushSidecarConfig("sidecar:\n  own_storage: {enabled: true}\n")
		testingAwaitOwnStorageRule(t)
		connect.AssertEqual(t, GetNetworkLogLocalSettings().MoveHome, true)
		ruleTime := testingOwnStorageRuleTime(ctx)
		if ruleTime == nil || ruleTime.Before(before) || server.NowUtc().Add(time.Second).Before(*ruleTime) {
			t.Fatalf("the rule started at %v", ruleTime)
		}
		connect.AssertEqual(t, testingLogHeld(ctx, held), true)

		process := func(name string) {
			t.Helper()
			defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
			defer FollowNetworkOwnStorageRule(ctx, nil)()
			if !GetNetworkLogLocalSettings().CommunityLocal {
				t.Fatalf("%s: a process that starts does not follow the rule", name)
			}
			if again := testingOwnStorageRuleTime(ctx); again == nil || !again.Equal(*ruleTime) {
				t.Fatalf("%s: the rule's start moved from %v to %v", name, ruleTime, again)
			}
		}
		process("the switch on")
		popOn()
		process("the switch off again")
		func() {
			defer server.Testing_PushSidecarConfig("sidecar: [")()
			process("a broken file")
		}()
		func() {
			defer server.Testing_PushSidecarConfig("sidecar:\n  dnsedge: {enabled: true}\n")()
			process("the key gone")
		}()
	})
}

// A process whose first read of the row fails starts without the rule and follows it at a later look, and a stop ends
// the looks, which an ended context does as well.
func TestOwnStorageRuleIsFollowedAfterAFailedRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())()
		defer server.Testing_PushSidecarConfig("sidecar:\n  own_storage: {enabled: false}\n")()
		rename := func(from string, to string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to))
			})
		}
		if _, err := StartNetworkOwnStorageRule(ctx, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())

		rename("network_log_rule", "network_log_rule_away")
		on, err := lookNetworkOwnStorageRule(ctx, DefaultNetworkOwnStorageRuleSettings())
		if on || err == nil {
			t.Fatalf("a look with no row to read: on %t, %v", on, err)
		}
		stop := testingFollowOwnStorageRule(ctx)
		defer stop()
		connect.AssertEqual(t, GetNetworkLogLocalSettings().CommunityLocal, false)
		rename("network_log_rule_away", "network_log_rule")
		testingAwaitOwnStorageRule(t)

		Testing_SetNetworkLogLocalSettings(DefaultNetworkLogLocalSettings())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_log_rule SET own_storage_time = NULL WHERE rule_id = 1`))
		})
		endedCtx, end := context.WithCancel(ctx)
		stopEnded := testingFollowOwnStorageRule(endedCtx)
		stopStopped := testingFollowOwnStorageRule(ctx)
		end()
		stopEnded()
		stopStopped()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_log_rule SET own_storage_time = $1 WHERE rule_id = 1`, server.NowUtc()))
		})
		time.Sleep(100 * time.Millisecond)
		connect.AssertEqual(t, GetNetworkLogLocalSettings().CommunityLocal, false)
	})
}
