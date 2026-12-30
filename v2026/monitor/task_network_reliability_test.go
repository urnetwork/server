// The daily rebuild of the seven-day network reliability window is not an
// overrun; the same length without a due rebuild, or a rebuild past its
// allowance, still is.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const taskNetworkReliabilityTestId = "01a0546b-c769-9420-2055-cd95e18fab76"

// One live run of task, with a history of short runs: the median-tail guard is
// at its floor of 1,200 seconds.
type taskNetworkReliabilityFixture struct {
	task           string
	overdueSeconds int
	// zero: no heartbeat was found
	activeSeconds int
	// the marker's age in blocks and its trust, as the query reports them
	marker    Row
	markerErr error

	markerReads int
}

func (self *taskNetworkReliabilityFixture) run(t *testing.T) Alerts {
	t.Helper()
	source := &syntheticSource{
		postgresFn: func(query string) ([]Row, error) {
			switch {
			case strings.Contains(query, "UpdateClientLocations"):
				return []Row{{"12"}}, nil
			case strings.Contains(query, "WITH history AS"):
				return []Row{{self.task, strconv.Itoa(self.overdueSeconds), "900", "t", "14400", "240", taskNetworkReliabilityTestId}}, nil
			case strings.Contains(query, "monitor_network_reliability_rebuild"):
				self.markerReads += 1
				if self.markerErr != nil {
					return nil, self.markerErr
				}
				return []Row{self.marker}, nil
			default:
				return nil, nil
			}
		},
		localFn: func(name string, args ...string) (string, error) {
			if self.activeSeconds == 0 {
				return "", nil
			}
			return fmt.Sprintf(
				"[edge-1][taskworker][g2][cid:4cf91fd25a2e][I][2026-08-30T15:03:44.466258Z][task.go:1938][%s]eval active(%d.25s) github.com/urnetwork/server/taskworker/work.%s({})",
				taskNetworkReliabilityTestId, self.activeSeconds, self.task,
			), nil
		},
	}
	alerts, err := NewTaskCanariesSignal().Run(context.Background(), syntheticSettings(source))
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

func taskNetworkReliabilityHasClass(alerts Alerts, class string) bool {
	for _, alert := range alerts {
		if alert.Class == class {
			return true
		}
	}
	return false
}

// A rebuild the server plans runs far past the median-tail guard and does not
// warn, by its heartbeat or, without one, by its due time.
func TestTaskNetworkReliabilityPlannedRebuildDoesNotWarn(t *testing.T) {
	for _, test := range []struct {
		name          string
		activeSeconds int
		// zero: ten seconds more than the run's length
		overdueSeconds int
		marker         Row
	}{
		{name: "daily rebuild", activeSeconds: 4500, marker: Row{"1525", "true"}},
		{name: "due in the block the run began", activeSeconds: 4500, marker: Row{"1515", "true"}},
		{name: "due in the block the run began, just before the next block", activeSeconds: 4559, marker: Row{"1515", "true"}},
		{name: "at the allowance", activeSeconds: 10800, marker: Row{"1630", "true"}},
		{name: "no heartbeat", marker: Row{"1525", "true"}},
		{name: "no window yet", activeSeconds: 4500, marker: Row{"0", "false"}},
		{name: "marker revoked", activeSeconds: 4500, marker: Row{"900", "false"}},
		{name: "rebuilt, scores still computed", activeSeconds: 4500, marker: Row{"75", "true"}},
		{name: "rebuilt behind a drain ten minutes back, no heartbeat", marker: Row{"86", "true"}},
		{name: "rebuilt after an hour in the due queue", activeSeconds: 4500, overdueSeconds: 8100, marker: Row{"85", "true"}},
	} {
		fixture := &taskNetworkReliabilityFixture{
			task:           networkReliabilityTask,
			overdueSeconds: max(4510, test.activeSeconds, test.overdueSeconds),
			activeSeconds:  test.activeSeconds,
			marker:         test.marker,
		}
		alerts := fixture.run(t)
		if taskNetworkReliabilityHasClass(alerts, "task-overdue") || taskNetworkReliabilityHasClass(alerts, "cannot-observe") {
			t.Fatalf("%s: a planned rebuild warned: %+v", test.name, alerts)
		}
		if fixture.markerReads != 1 {
			t.Fatalf("%s: marker reads = %d, want 1", test.name, fixture.markerReads)
		}
	}
}

// The rule excuses nothing but the rebuild.
func TestTaskNetworkReliabilityStuckRunStillWarns(t *testing.T) {
	for _, test := range []struct {
		name          string
		activeSeconds int
		marker        Row
		want          string
	}{
		{name: "rolling run", activeSeconds: 4500, marker: Row{"300", "true"}, want: "network_window_rebuild_due=false"},
		{name: "rebuilt by the run before", activeSeconds: 4500, marker: Row{"106", "true"}, want: "network_window_rebuild_due=false"},
		{name: "rebuilt, then past its allowance", activeSeconds: 10801, marker: Row{"181", "true"}, want: "network_window_rebuild_due=true"},
		{name: "came of age during the run", activeSeconds: 4500, marker: Row{"1450", "true"}, want: "network_window_rebuild_due=false"},
		{name: "rebuild past its allowance", activeSeconds: 10801, marker: Row{"1630", "true"}, want: "network_window_rebuild_due=true"},
	} {
		fixture := &taskNetworkReliabilityFixture{
			task:           networkReliabilityTask,
			overdueSeconds: test.activeSeconds + 10,
			activeSeconds:  test.activeSeconds,
			marker:         test.marker,
		}
		alert := requireAlertClass(t, fixture.run(t), "task-overdue")
		for _, want := range []string{test.want, "rebuild_allowance_s=10800"} {
			if !strings.Contains(alert.Observed, want) {
				t.Fatalf("%s: observed values have no %q: %s", test.name, want, alert.Observed)
			}
		}
		requireAlertOmits(t, alert, taskNetworkReliabilityTestId)
	}
}

// Another task of the same length keeps the guard and never reads the marker.
func TestTaskNetworkReliabilityRuleIsForItsTaskOnly(t *testing.T) {
	fixture := &taskNetworkReliabilityFixture{
		task:           "UpdateClientScores",
		overdueSeconds: 4510,
		activeSeconds:  4500,
		marker:         Row{"1525", "true"},
	}
	requireAlertClass(t, fixture.run(t), "task-overdue")
	if fixture.markerReads != 0 {
		t.Fatalf("marker reads = %d, want 0", fixture.markerReads)
	}
}

// An unread or malformed marker is unknown: neither an overrun nor health.
func TestTaskNetworkReliabilityUnreadMarkerIsUnknown(t *testing.T) {
	for _, test := range []struct {
		name      string
		marker    Row
		markerErr error
	}{
		{name: "read failed", markerErr: errors.New("permission denied")},
		{name: "no distance", marker: Row{"", "true"}},
		{name: "no trust state", marker: Row{"1525", ""}},
		{name: "missing column", marker: Row{"1525"}},
	} {
		fixture := &taskNetworkReliabilityFixture{
			task:           networkReliabilityTask,
			overdueSeconds: 4510,
			activeSeconds:  4500,
			marker:         test.marker,
			markerErr:      test.markerErr,
		}
		alerts := fixture.run(t)
		if taskNetworkReliabilityHasClass(alerts, "task-overdue") {
			t.Fatalf("%s: an unread marker became an overrun: %+v", test.name, alerts)
		}
		unknown := requireAlertClass(t, alerts, "cannot-observe")
		if unknown.Target != "pg-1/task-network-reliability" {
			t.Fatalf("%s: target = %q", test.name, unknown.Target)
		}
	}
}

// The query reads the marker that the server's own pass writes, and follows its
// age and the guard's revocation.
func TestTaskNetworkReliabilityMarkerNative(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		read := func() (blocks int64, trusted bool) {
			t.Helper()
			rows, err := (&egressSitePoolDatabaseSource{}).PostgreSQL(ctx, networkReliabilityRebuildQuery)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || len(rows[0]) != 2 {
				t.Fatalf("marker rows = %v", rows)
			}
			blocks, err = strconv.ParseInt(rows[0][0], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			trusted, err = strconv.ParseBool(rows[0][1])
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		write := func(sql string) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql))
			})
		}

		if blocks, trusted := read(); blocks != 0 || trusted {
			t.Fatalf("without a marker: blocks=%d trusted=%t", blocks, trusted)
		}

		model.UpdateNetworkReliabilityRunningCheckpointed(ctx, server.NowUtc())
		blocks, trusted := read()
		// the marker is the rebuilt window's end, so its age starts at zero
		if blocks < 0 || 5 < blocks || !trusted {
			t.Fatalf("after a rebuild: blocks=%d trusted=%t", blocks, trusted)
		}

		write(`
			UPDATE client_reliability_running_window
			SET last_recompute_block = last_recompute_block - 1440,
				degraded_classification_write_token = gen_random_uuid()
			WHERE lookback_index = 1000
		`)
		if aged, trusted := read(); aged < blocks+1440 || blocks+1445 < aged || !trusted {
			t.Fatalf("a day later: blocks=%d trusted=%t", aged, trusted)
		}

		// the marker of another classification: the server rebuilds the window
		write(fmt.Sprintf(`
			UPDATE client_reliability_running_window
			SET degraded_classification_version = %d,
				degraded_classification_write_token = gen_random_uuid()
			WHERE lookback_index = 1000
		`, model.ReliabilityDegradedClassificationVersion-1))
		if _, trusted := read(); trusted {
			t.Fatal("the marker of another classification version is trusted")
		}
		write(fmt.Sprintf(`
			UPDATE client_reliability_running_window
			SET degraded_classification_version = %d,
				degraded_classification_write_token = gen_random_uuid()
			WHERE lookback_index = 1000
		`, model.ReliabilityDegradedClassificationVersion))
		if _, trusted := read(); !trusted {
			t.Fatal("a current marker is not trusted")
		}

		// a writer that does not rotate the token loses the window's trust
		write(`
			UPDATE client_reliability_running_window
			SET last_recompute_block = last_recompute_block
			WHERE lookback_index = 1000
		`)
		if _, trusted := read(); trusted {
			t.Fatal("a revoked marker is still trusted")
		}
	})
}
