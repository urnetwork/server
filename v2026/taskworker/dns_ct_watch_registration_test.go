package taskworker

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// The production worker registers the DNS and CT watches of our domains
// (CLOUDFLARE.md G14 in the xops repo); the subnet operator's workload, which
// serves none of them, does not.
func TestDnsAndCtWatchesAreRegistered(t *testing.T) {
	functionNames := []string{
		task.NewTaskTarget(work.DnsWatch).TargetFunctionName(),
		task.NewTaskTarget(work.CtWatch).TargetFunctionName(),
	}
	for _, c := range []struct {
		profile WorkloadProfile
		want    bool
	}{
		{profile: WorkloadProfileProduction, want: true},
		{profile: WorkloadProfileSubnetOperator, want: false},
	} {
		worker, err := InitTaskWorkerForProfile(context.Background(), nil, c.profile)
		if err != nil {
			t.Fatal(err)
		}
		for _, functionName := range functionNames {
			if worker.HasTarget(functionName) != c.want {
				t.Errorf("profile %q registers %s: %t, want %t", c.profile, functionName, !c.want, c.want)
			}
		}
		worker.Close()
	}
}

// Startup schedules each watch one cadence out. A restart keeps the pending
// run's time and its arguments, the state the watch carries from run to run:
// the DNS watch's mismatch streaks and the CT watch's cursors.
func TestDnsAndCtWatchesAreScheduledAtStartup(t *testing.T) {
	t.Setenv("WARP_DOMAIN", "dns-ct-watch.example")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		controller.SetStConfig(&controller.StConfig{Enabled: false})
		defer controller.SetStConfig(nil)

		readSchedule := func(functionName string) (count int, runAt *time.Time, argsJson string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT count(*), max(run_at), coalesce(max(args_json::text), '') FROM pending_task WHERE function_name = $1`,
					functionName,
				).Scan(&count, &runAt, &argsJson))
			})
			return
		}
		beforeInit := server.NowUtc()
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		afterInit := server.NowUtc()
		for _, c := range []struct {
			functionName string
			cadence      time.Duration
		}{
			{functionName: task.NewTaskTarget(work.DnsWatch).TargetFunctionName(), cadence: work.DefaultDnsWatchSettings().Cadence},
			{functionName: task.NewTaskTarget(work.CtWatch).TargetFunctionName(), cadence: work.DefaultCtWatchSettings().Cadence},
		} {
			count, runAt, _ := readSchedule(c.functionName)
			if count != 1 || runAt == nil || runAt.Before(beforeInit.Add(c.cadence)) || afterInit.Add(c.cadence).Before(*runAt) {
				t.Fatalf("startup scheduled %d runs of %s at %v, want one %s after %s", count, c.functionName, runAt, c.cadence, beforeInit)
			}
		}

		// the pending runs carry state, as a post schedules them
		dnsFunctionName := task.NewTaskTarget(work.DnsWatch).TargetFunctionName()
		ctFunctionName := task.NewTaskTarget(work.CtWatch).TargetFunctionName()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE function_name = ANY($1)`, []string{dnsFunctionName, ctFunctionName}))
			clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
			defer clientSession.Cancel()
			runAt := server.NowUtc().Add(time.Minute)
			task.ScheduleTaskInTx(tx, work.DnsWatch, &work.DnsWatchArgs{MismatchStreaks: map[string]int{"9.9.9.9 ur.io MX": 1}}, clientSession,
				task.RunOnce("dns_watch"), task.RunAt(runAt))
			task.ScheduleTaskInTx(tx, work.CtWatch, &work.CtWatchArgs{Domains: map[string]*work.CtWatchDomainState{"ur.io": {After: "17000000002"}}}, clientSession,
				task.RunOnce("ct_watch"), task.RunAt(runAt))
		})
		_, dnsRunAt, _ := readSchedule(dnsFunctionName)
		if err := InitTasksForProfile(ctx, WorkloadProfileProduction); err != nil {
			t.Fatal(err)
		}
		dnsCount, restartRunAt, dnsArgsJson := readSchedule(dnsFunctionName)
		var dnsArgs work.DnsWatchArgs
		if err := json.Unmarshal([]byte(dnsArgsJson), &dnsArgs); err != nil {
			t.Fatal(err)
		}
		if dnsCount != 1 || restartRunAt == nil || !restartRunAt.Equal(*dnsRunAt) || dnsArgs.MismatchStreaks["9.9.9.9 ur.io MX"] != 1 {
			t.Fatalf("a restart left %d dns watch runs at %v with %s", dnsCount, restartRunAt, dnsArgsJson)
		}
		ctCount, _, ctArgsJson := readSchedule(ctFunctionName)
		var ctArgs work.CtWatchArgs
		if err := json.Unmarshal([]byte(ctArgsJson), &ctArgs); err != nil {
			t.Fatal(err)
		}
		if ctCount != 1 || ctArgs.Domains["ur.io"] == nil || ctArgs.Domains["ur.io"].After != "17000000002" {
			t.Fatalf("a restart left %d ct watch runs with %s", ctCount, ctArgsJson)
		}
	})
}
