//go:build sidecar_pending

// `sidecarctl network plan-end-storage` on real rows: it counts networks and bytes by where they stand, a page at a time,
// names each with --list, refuses another env, and changes nothing.

package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A network for each standing and one that credit pays for: each is counted where it stands, the paid one is not, those
// that --list names are there, and no row, mail or task is different afterwards.
func TestNetworkPlanEndStorageCountsAndChangesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		tb.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		now := server.NowUtc().Truncate(time.Microsecond)
		ended := func(set string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "ended"+networkId.String()[24:], server.NewId())
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over) VALUES ($1, 8192, false)
				`, networkId))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_plan_end (network_id, plan_end_time, chosen, unpaid_time) VALUES ($1, $2, false, $2)
				`, networkId, now.Add(-24*time.Hour)))
				if set != "" {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO network_plan_end_deletion (network_id, unpaid_time, chosen, delete_time, byte_count) VALUES ($1, $2, false, $3, 4096)
					`, networkId, now.Add(-24*time.Hour), now.Add(48*time.Hour)))
					server.RaisePgResult(tx.Exec(ctx, `UPDATE network_plan_end_deletion SET `+set+` WHERE network_id = $1`, networkId))
				}
			})
			return networkId
		}
		newId := ended("")
		ended(`told_lead_days = 7, told_time = unpaid_time`)
		heldId := ended(`held_reason = 'no_address', held_time = unpaid_time`)
		dueId := ended(`told_lead_days = 1, told_time = unpaid_time - interval '1 day', delete_time = unpaid_time`)
		// credit pays, so it is none of these
		paidId := ended(`held_reason = 'no_address'`)
		rows := func() (text string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT string_agg(deletion::text, ' ' ORDER BY network_id) || (SELECT count(*) FROM account_message_outbox) || (SELECT count(*) FROM pending_task)
					FROM network_plan_end_deletion deletion
				`).Scan(&text))
			})
			return
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time) VALUES ($1, 1000000000, 1, 0, 1, now())
			`, paidId))
		})
		before := rows()

		settings := defaultNetworkPlanEndStorageSettings()
		settings.pageSize, settings.now = 2, func() time.Time { return now }
		settings.env = func() (string, error) { return "test-env", nil }
		commands := newSidecarctlCommandSet()
		commands.add(&sidecarctlCommand{
			words: "network plan-end-storage", usage: "<env>", summary: "the command under test",
			run: func(args []string, out io.Writer) error {
				return runNetworkPlanEndStorageWithSettings(ctx, args, settings, out)
			},
		})
		run := func(args ...string) (int, string, string) {
			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			code := commands.run(append([]string{"network", "plan-end-storage"}, args...), stdout, stderr)
			return code, stdout.String(), stderr.String()
		}
		code, stdout, stderr := run("test-env", "--list")
		if code != 0 {
			tb.Fatalf("the count exited %d: %s", code, stderr)
		}
		lines := []string{"held: 1 for no_address", "nothing was deleted, queued or sent"}
		for standing, count := range map[string]int{
			model.NetworkPlanEndStandingNew: 1, model.NetworkPlanEndStandingKept: 1, model.NetworkPlanEndStandingHeld: 1,
			model.NetworkPlanEndStandingDue: 1, model.NetworkPlanEndStandingDeleted: 0,
		} {
			lines = append(lines, fmt.Sprintf("%-9s %8d networks", standing, count))
		}
		for _, line := range lines {
			if !strings.Contains(stdout, line) {
				tb.Fatalf("no %q in:\n%s", line, stdout)
			}
		}
		for _, networkId := range []server.Id{newId, heldId, dueId} {
			if !strings.Contains(stdout, networkId.String()) {
				tb.Fatalf("%s is not named in:\n%s", networkId, stdout)
			}
		}
		if strings.Contains(stdout, paidId.String()) {
			tb.Fatalf("a network that pays is named in:\n%s", stdout)
		}
		if code, _, _ := run("another-env"); code == 0 {
			tb.Fatal("another env was counted")
		}
		if after := rows(); after != before {
			tb.Fatalf("the count changed the rows from\n%s\nto\n%s", before, after)
		}
	})
}
