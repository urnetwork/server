package monitor

// The monitor's readers of the services' logs, now that the services' logs
// carry no id (server scrub.go hashes every id a service writes, owner
// 2026-12-08: "Make no logs true - logs should not include unhashed ids."):
// an id is logged as its keyed token, "h:" and 12 hex digits, or without a
// key as the marker "[id]". Each reader that found an id finds these too, and
// the probes that join a logged task attempt with its rows put the id back by
// hashing the rows' ids with the same key.

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A visibly synthetic key: test data never holds a deployment's key.
var testingTaskLogIdKey = []byte("synthetic-log-id-key-for-tests-only-0123456789")

// The services' hasher under the synthetic key, as their logs hash ids.
func testingTaskLogIdHasher() *connect.LogIdHasher {
	settings := connect.DefaultLogIdHashSettings()
	settings.Key = testingTaskLogIdKey
	return connect.NewLogIdHasher(settings)
}

// Pushes the synthetic key as the deployment's log key, which the monitor's
// own hasher reads (server ProcessLogIdHasher), for the rest of the test.
func pushTestingTaskLogIdKey(t *testing.T) {
	t.Helper()
	logYaml := "id_hash_key: " + base64.StdEncoding.EncodeToString(testingTaskLogIdKey) + "\n"
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte(logYaml)))
}

func testingTaskLogToken(t *testing.T, taskID string, at time.Time) string {
	t.Helper()
	id, err := connect.ParseId(taskID)
	if err != nil {
		t.Fatal(err)
	}
	return testingTaskLogIdHasher().HashId(id, at)
}

// The services' tokens and marker are the shapes the readers match.
func TestLogIdPatternsMatchTheServicesTokens(t *testing.T) {
	id := connect.NewId()
	token := testingTaskLogIdHasher().HashId(id, time.Now())
	if !regexp.MustCompile(`^` + logIdTokenPattern + `$`).MatchString(token) {
		t.Fatalf("the services' token %q is not the shape logIdTokenPattern matches", token)
	}
	marker := connect.NewLogIdHasher(connect.DefaultLogIdHashSettings()).HashId(id, time.Now())
	if !regexp.MustCompile(`^` + logIdMarkerPattern + `$`).MatchString(marker) {
		t.Fatalf("the services' marker %q is not the shape logIdMarkerPattern matches", marker)
	}
}

// A heartbeat or a failure that names its attempt by token names an attempt:
// the parsers took only a raw id, so a hashed line named none.
func TestTaskLifecycleParsesAHashedTaskId(t *testing.T) {
	token := "h:0123456789ab"
	log := "[edge-1][taskworker][g2][cid:hot][I][2026-08-30T20:09:24.977311Z][task.go:1938][" + token + "]eval active(251.78s) github.com/urnetwork/server/taskworker/work.CloseExpiredContracts({})\n" +
		"[edge-1][taskworker][g2][cid:hot][I][2026-08-30T20:10:24Z][task.go:1930][" + token + "]eval error(1800.83s) (reschedule) github.com/urnetwork/server/taskworker/work.CloseExpiredContracts({}) = Timeout [" + token + "]"
	if active := parseTaskActiveRun(log, "CloseExpiredContracts"); active.taskID != token {
		t.Errorf("the hashed heartbeat named attempt %q, want %q", active.taskID, token)
	}
	terminal := parseTaskTerminalRun(log, "CloseExpiredContracts")
	if terminal.taskID != token {
		t.Errorf("the hashed failure named attempt %q, want %q", terminal.taskID, token)
	}
	if terminal.errorClass != "deadline-timeout" {
		t.Errorf("the hashed timeout was classed %q, want deadline-timeout", terminal.errorClass)
	}
	// a marker names no attempt, and is no SQL literal
	if active := parseTaskActiveRun(strings.ReplaceAll(log, token, "[id]"), "CloseExpiredContracts"); active.taskID != "" {
		t.Errorf("a marker named attempt %q", active.taskID)
	}
	if literal := taskIDLiteral(token); literal != "NULL" {
		t.Errorf("a token became the SQL literal %s", literal)
	}
}

// Each token in a run-id position is put back as the candidate id whose token
// it is: at the line's time, at the period before for a line hashed just
// before a period's end, and at now for a line without a time. A token no
// candidate's matches, a raw id, and every line under a hasher without a key
// stay as they were.
func TestResolveTaskLogIdsPutsBackTheIdOfEachToken(t *testing.T) {
	hasher := testingTaskLogIdHasher()
	taskID := "01a05446-9d23-9e06-7cd9-1e3db5d91423"
	otherID := "01a0530c-65aa-153e-19d8-82ad3698cf40"
	strangerID := "01a05309-e28a-5167-4cda-a92d0b371ff7"
	candidates := []connect.Id{}
	for _, raw := range []string{otherID, taskID} {
		id, err := connect.ParseId(raw)
		if err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, id)
	}
	lineTime := time.Date(2026, 8, 30, 20, 9, 24, 0, time.UTC)
	// periods start at multiples of the rotation since the Unix epoch
	periodNanos := int64(connect.DefaultLogIdHashSettings().RotationPeriod)
	periodEnd := time.Unix(0, lineTime.UnixNano()/periodNanos*periodNanos).UTC()
	if testingTaskLogToken(t, taskID, periodEnd) == testingTaskLogToken(t, taskID, periodEnd.Add(-time.Second)) {
		t.Fatalf("no period ends at %s", periodEnd)
	}
	now := lineTime.Add(time.Minute)
	line := func(at time.Time, id string) string {
		return "[edge-1][taskworker][g2][cid:hot][I][" + at.Format(time.RFC3339Nano) + "][task.go:1938][" + id + "]eval active(1.00s) x.CloseExpiredContracts({})"
	}
	for _, c := range []struct {
		name string
		in   string
		want string
	}{
		{name: "at the line's time", in: line(lineTime, testingTaskLogToken(t, taskID, lineTime)), want: line(lineTime, taskID)},
		{name: "hashed before a period's end", in: line(periodEnd.Add(time.Second), testingTaskLogToken(t, taskID, periodEnd.Add(-time.Second))), want: line(periodEnd.Add(time.Second), taskID)},
		{name: "no time", in: "[" + testingTaskLogToken(t, otherID, now) + "]eval active(1.00s) x.CloseExpiredContracts({})", want: "[" + otherID + "]eval active(1.00s) x.CloseExpiredContracts({})"},
		{name: "no candidate's", in: line(lineTime, testingTaskLogToken(t, strangerID, lineTime)), want: line(lineTime, testingTaskLogToken(t, strangerID, lineTime))},
		{name: "a raw id", in: line(lineTime, strangerID), want: line(lineTime, strangerID)},
	} {
		if got := resolveTaskLogIds(c.in, hasher, candidates, now); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	both := line(lineTime, testingTaskLogToken(t, taskID, lineTime)) + "\n" + line(lineTime, testingTaskLogToken(t, otherID, lineTime))
	if got, want := resolveTaskLogIds(both, hasher, candidates, now), line(lineTime, taskID)+"\n"+line(lineTime, otherID); got != want {
		t.Errorf("two lines:\n got %q\nwant %q", got, want)
	}
	noKey := connect.NewLogIdHasher(connect.DefaultLogIdHashSettings())
	if got := resolveTaskLogIds(both, noKey, candidates, now); got != both {
		t.Errorf("a hasher without a key rewrote the log: %q", got)
	}
}

// A completed run supersedes its own heartbeat by the task id the heartbeat
// names, past the two-minute fallback, when the heartbeat names it by token:
// the probe hashes the function's task ids and finds the one. The hashed
// heartbeat named no attempt, so the stale heartbeat resurfaced as active.
func TestCloseDurationSignalJoinsAHashedHeartbeatWithItsRow(t *testing.T) {
	pushTestingTaskLogIdKey(t)
	taskID := "01a05446-9d23-9e06-7cd9-1e3db5d91423"
	otherID := "01a0530c-65aa-153e-19d8-82ad3698cf40"
	lineTime := time.Date(2026, 8, 30, 20, 9, 24, 977311000, time.UTC)
	token := testingTaskLogToken(t, taskID, lineTime)
	source := &syntheticSource{
		postgresFn: func(sql string) ([]Row, error) {
			if strings.Contains(sql, "FROM pending_task") {
				return []Row{{otherID}, {taskID}}, nil
			}
			// The completion has aged beyond the two-minute compatibility
			// fallback, so only its exact task id makes it authoritative.
			return []Row{{taskID, "completed", "253", "131", "1788106166"}}, nil
		},
		localFn: func(string, ...string) (string, error) {
			return "[edge-1][taskworker][g2][cid:hot][I][" + lineTime.Format(time.RFC3339Nano) + "][task.go:1938][" + token + "]eval active(251.78s) github.com/urnetwork/server/taskworker/work.CloseExpiredContracts({})", nil
		},
	}

	alerts, err := NewCloseDurationSignal().Run(context.Background(), syntheticSettings(source))
	if err != nil {
		t.Fatal(err)
	}
	alert := requireAlertClass(t, alerts, "close-duration-overrun")
	if !strings.Contains(alert.Observed, "phase=completed duration_s=253") ||
		!strings.Contains(alert.Observed, "completed_age_s=131") {
		t.Fatalf("the hashed heartbeat resurfaced after its run completed: %+v", alert)
	}
	requireAlertOmits(t, alert, taskID)
}

// A deadline timeout names its task in brackets, which a service logs as the
// task's token or a marker: the class matched only a raw id, so a hashed
// timeout was no deadline timeout.
func TestTaskDeadlineTimeoutClassReadsAHashedTaskId(t *testing.T) {
	for _, value := range []string{"Timeout", "timeout [01a05446-9d23-9e06-7cd9-1e3db5d91423]", "Timeout [h:0123456789ab]", "timeout [[id]]"} {
		if class := classifyTaskError("CloseExpiredContracts", value); class != "deadline-timeout" {
			t.Errorf("%q was classed %q, want deadline-timeout", value, class)
		}
	}
	if class := classifyTaskError("CloseExpiredContracts", "timeout [h:0123456789]"); class == "deadline-timeout" {
		t.Errorf("a short token was classed a deadline timeout")
	}
}

// A zero-failure payer summary names its run by token, or a marker, and is
// still a counter record, not a novel error.
func TestPayerDueCloseZeroFailureSummaryWithAHashedIdDoesNotBecomeNovel(t *testing.T) {
	for _, runId := range []string{"h:0123456789ab", "[id]"} {
		summary := "[payer-due-close]" + runId + " due=0 closed=0 already_closed=0 busy=0 failed=0 more=false"
		line := "[synthetic-host][taskworker][g1][cid:synthetic-correlation][I][2026-11-02T01:00:00.123456Z][subscription_payer_due_close.go:467]" + summary
		tailer := newLogTailer("taskworker", nil)
		for occurrence := 0; occurrence < novelRateThreshold; occurrence += 1 {
			tailer.classify(line)
		}
		if novel := findingByClass(t, tailer.drainWindow(), "novel"); !novel.healthy {
			t.Errorf("a zero-failure payer summary naming its run %s became novel", runId)
		}
	}
}

// One error repeating at rate is one novel shape when each line names a
// different id by token: tokens are normalized as ids are, where each token
// had been a shape of its own and the repeating failure went unseen.
func TestNovelLogShapesGroupLinesThatDifferOnlyByAHashedId(t *testing.T) {
	hasher := testingTaskLogIdHasher()
	tailer := newLogTailer("api", nil)
	for occurrence := 0; occurrence < novelRateThreshold; occurrence += 1 {
		token := hasher.HashId(connect.NewId(), time.Now())
		tailer.classify(fmt.Sprintf("[synthetic-host][api][g1][cid:012345abcdef][E][2026-11-02T01:00:00Z][handler.go:10]synthetic upstream failed for %s, retrying", token))
	}
	novel := findingByClass(t, tailer.drainWindow(), "novel")
	if novel.healthy {
		t.Fatalf("%d lines differing only by a token were not one novel shape", novelRateThreshold)
	}
	if strings.Contains(novel.evidence, "h:") {
		t.Fatalf("the novel sample kept a token rather than normalizing it: %q", novel.evidence)
	}
}

// The task-overdue check reads a task's active run from the taskworker's log,
// which names the task by its token. The token is put back as the overdue
// row's id (resolveTaskLogIds), so a task that waited in the due queue and
// only just started is not reported from its due time. The raw-id copy is
// TestTaskCanariesSignalDoesNotMistakeDueQueueDelayForExecutionTime; this one
// failed with a false task-overdue WARN (2026-12-09 second review).
func TestTaskCanariesSignalDoesNotMistakeDueQueueDelayForExecutionTimeWithAHashedId(t *testing.T) {
	pushTestingTaskLogIdKey(t)
	taskID := "01a052d2-9c33-c78e-1e37-66e411e45c1e"
	lineTime, err := time.Parse(time.RFC3339, "2026-08-30T15:03:44Z")
	if err != nil {
		t.Fatal(err)
	}
	token := testingTaskLogToken(t, taskID, lineTime)
	source := &syntheticSource{
		postgresFn: func(query string) ([]Row, error) {
			switch {
			case strings.Contains(query, "UpdateClientLocations"):
				return []Row{{"12"}}, nil
			case strings.Contains(query, "WITH history AS"):
				return []Row{{"RemoveDisconnectedNetworkClients", "6283", "3552", "t", "14400", "42", taskID}}, nil
			default:
				return nil, nil
			}
		},
		localFn: func(string, ...string) (string, error) {
			return "[edge-1][taskworker][g1][cid:new][I][2026-08-30T15:03:44Z][task.go:1938][" + token + "]eval active(600.00s) github.com/urnetwork/server/taskworker/work.RemoveDisconnectedNetworkClients({})", nil
		},
	}

	alerts, err := NewTaskCanariesSignal().Run(context.Background(), syntheticSettings(source))
	if err != nil {
		t.Fatal(err)
	}
	for _, alert := range alerts {
		if alert.Class == "task-overdue" {
			t.Fatalf("600s execution was misreported from 6283s-old due time: %+v", alert)
		}
	}
}

// A heartbeat whose task the monitor cannot name, as when its log key is not
// the services' (a token left as it is) or the services have none (the
// marker), is matched with a finished run by its duration and age, as an
// unlabelled heartbeat is: the exact-id rule compared the finished row's id
// with the token, which never match, so a finished run read as still running
// (2026-12-09 second review).
func TestCompletedTaskSupersedesAHeartbeatWhoseIdIsNotResolved(t *testing.T) {
	completedTaskID := "01a052d2-9c33-c78e-1e37-66e411e45c1e"
	for _, activeTaskID := range []string{"h:0123456789ab", "[id]"} {
		active := taskActiveRun{seconds: 30, taskID: activeTaskID}
		if !completedTaskSupersedesHeartbeat(completedTaskID, 45, 60, active, 5*time.Minute) {
			t.Errorf("a heartbeat named %q was not matched with the finished run", activeTaskID)
		}
	}
	// a real id still decides by itself
	other := taskActiveRun{seconds: 30, taskID: "01a052d2-9c33-c78e-1e37-000000000000"}
	if completedTaskSupersedesHeartbeat(completedTaskID, 45, 60, other, 5*time.Minute) {
		t.Error("another task's heartbeat was matched with the finished run")
	}
}

// Pushes a log key other than the services' as the monitor's, so no token in
// their logs is put back as an id (resolveTaskLogIds), as when the monitor's
// log.yml is not the services'.
func pushOtherTaskLogIdKey(t *testing.T) {
	t.Helper()
	logYaml := "id_hash_key: " + base64.StdEncoding.EncodeToString([]byte("another-synthetic-log-id-key-for-tests-only-012345")) + "\n"
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte(logYaml)))
}

// A heartbeat named by a token the monitor cannot put back is matched with a
// finished run by its duration and age, as an unlabelled one is, in both
// signals that join them: the run's exact-id completion, which a token never
// names, was taken instead, so a finished run read as still running
// (2026-12-09 recheck).
func TestCloseAndNetEscrowSignalsSupersedeAHeartbeatWhoseIdIsNotResolved(t *testing.T) {
	pushOtherTaskLogIdKey(t)
	taskID := "01a05446-9d23-9e06-7cd9-1e3db5d91423"
	lineTime := time.Date(2026, 8, 30, 20, 9, 24, 977311000, time.UTC)
	token := testingTaskLogToken(t, taskID, lineTime)
	heartbeat := func(seconds string, task string) string {
		return "[edge-1][taskworker][g2][cid:hot][I][" + lineTime.Format(time.RFC3339Nano) + "][task.go:1938][" + token + "]eval active(" + seconds + "s) github.com/urnetwork/server/taskworker/work." + task + "({})"
	}

	closeSource := &syntheticSource{
		postgresFn: func(sql string) ([]Row, error) {
			if strings.Contains(sql, "FROM pending_task") {
				return []Row{{taskID}}, nil
			}
			return []Row{{taskID, "completed", "253", "60", "1788106166"}}, nil
		},
		localFn: func(string, ...string) (string, error) {
			return heartbeat("251.78", "CloseExpiredContracts"), nil
		},
	}
	alerts, err := NewCloseDurationSignal().Run(context.Background(), syntheticSettings(closeSource))
	if err != nil {
		t.Fatal(err)
	}
	if alert := requireAlertClass(t, alerts, "close-duration-overrun"); !strings.Contains(alert.Observed, "phase=completed duration_s=253") {
		t.Errorf("close-duration: a finished run read as still running: %+v", alert)
	}

	netEscrowSource := &syntheticSource{
		postgresFn: func(sql string) ([]Row, error) {
			if strings.Contains(sql, "FROM pending_task") {
				return []Row{{taskID}}, nil
			}
			return []Row{{"completed", "1492", "60", taskID, "1788000000"}}, nil
		},
		localFn: func(string, ...string) (string, error) {
			return heartbeat("1481.89", "ReconcileNetEscrow"), nil
		},
	}
	alerts, err = NewNetEscrowSignal().Run(context.Background(), syntheticSettings(netEscrowSource))
	if err != nil {
		t.Fatal(err)
	}
	if alert := requireAlertClass(t, alerts, "netescrow-reconcile-overrun"); !strings.Contains(alert.Observed, "phase=completed") {
		t.Errorf("net escrow: a finished run read as still running: %+v", alert)
	}
}

// Without the deployment's log key the taskworker names each run by the
// marker, so the overdue row's run cannot be found in its log: the check
// counted the row's 6283 s since its due time as execution time and warned
// (the canary). That run is not observable from logs, so it does not warn. A
// task whose log shows no run at all still warns from its due time.
func TestTaskCanariesSignalDoesNotWarnForARunNamedByTheMarker(t *testing.T) {
	taskID := "01a052d2-9c33-c78e-1e37-66e411e45c1e"
	for _, test := range []struct {
		name string
		log  string
		warn bool
	}{
		{"marker", "[edge-1][taskworker][g1][cid:new][I][2026-08-30T15:03:44Z][task.go:1938][[id]]eval active(600.00s) github.com/urnetwork/server/taskworker/work.RemoveDisconnectedNetworkClients({})", false},
		{"no lines", "", true},
	} {
		source := &syntheticSource{
			postgresFn: func(query string) ([]Row, error) {
				switch {
				case strings.Contains(query, "UpdateClientLocations"):
					return []Row{{"12"}}, nil
				case strings.Contains(query, "WITH history AS"):
					return []Row{{"RemoveDisconnectedNetworkClients", "6283", "3552", "t", "14400", "42", taskID}}, nil
				default:
					return nil, nil
				}
			},
			localFn: func(string, ...string) (string, error) {
				return test.log, nil
			},
		}
		alerts, err := NewTaskCanariesSignal().Run(context.Background(), syntheticSettings(source))
		if err != nil {
			t.Fatal(err)
		}
		overdue := requireAlertClassCount(alerts, "task-overdue")
		if !test.warn && overdue != 0 {
			t.Errorf("%s: a run the log names by the marker raised task-overdue: %+v", test.name, alerts)
		}
		if test.warn && (overdue != 1 || !strings.Contains(requireAlertClass(t, alerts, "task-overdue").Observed, "elapsed_source=run-at-fallback")) {
			t.Errorf("%s: a task whose log shows no run did not warn from its due time: %+v", test.name, alerts)
		}
	}
}

// Close-duration and net-escrow join a heartbeat with its finished run by the
// run's id. The marker names no run, so a heartbeat it names is matched with a
// finished run by its duration and age, as an unlabelled one is, and a run
// that finished is not read as still running.
func TestCloseAndNetEscrowSignalsMatchAHeartbeatNamedByTheMarkerAsUnlabelled(t *testing.T) {
	taskID := "01a05446-9d23-9e06-7cd9-1e3db5d91423"
	heartbeat := func(seconds string, task string) string {
		return "[edge-1][taskworker][g2][cid:hot][I][2026-08-30T20:09:24.977311Z][task.go:1938][[id]]eval active(" + seconds + "s) github.com/urnetwork/server/taskworker/work." + task + "({})"
	}
	closeSource := &syntheticSource{
		postgresFn: func(sql string) ([]Row, error) {
			return []Row{{taskID, "completed", "253", "60", "1788106166"}}, nil
		},
		localFn: func(string, ...string) (string, error) {
			return heartbeat("251.78", "CloseExpiredContracts"), nil
		},
	}
	alerts, err := NewCloseDurationSignal().Run(context.Background(), syntheticSettings(closeSource))
	if err != nil {
		t.Fatal(err)
	}
	if alert := requireAlertClass(t, alerts, "close-duration-overrun"); !strings.Contains(alert.Observed, "phase=completed duration_s=253") {
		t.Errorf("close-duration: a finished run read as still running: %+v", alert)
	}
	netEscrowSource := &syntheticSource{
		postgresFn: func(sql string) ([]Row, error) {
			return []Row{{"completed", "1492", "60", taskID, "1788000000"}}, nil
		},
		localFn: func(string, ...string) (string, error) {
			return heartbeat("1481.89", "ReconcileNetEscrow"), nil
		},
	}
	alerts, err = NewNetEscrowSignal().Run(context.Background(), syntheticSettings(netEscrowSource))
	if err != nil {
		t.Fatal(err)
	}
	if alert := requireAlertClass(t, alerts, "netescrow-reconcile-overrun"); !strings.Contains(alert.Observed, "phase=completed") {
		t.Errorf("net escrow: a finished run read as still running: %+v", alert)
	}
}
