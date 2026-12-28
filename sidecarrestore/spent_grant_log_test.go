//go:build sidecar_pending

package sidecarrestore

// A log in which somebody used an approval, and the next settings its Owner signed, at each of our own tools that
// replays a stored log: the restore's api step, its closing step and its search for logs without an account, a legal
// hold's snapshot, the count of deleted networks' storage, and the check of every log. Each takes it as api and the apps
// do, and each still refuses the two logs beside it whose newest base is forged. The tools are built with the settings
// their commands build them with, none of which names a spend check. The heads are MG2's, so this builds under
// sidecar_pending.

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The storage after a loss: the log of an account that is there, and the log of one that is not. Where forged names
// one, the newest base of both is that forgery.
type testSpentGrantStorage struct {
	host  *sidecartest.FakeHost
	first sidecar.BlobCluster
	clock *sidecartest.FakeClock
	kept  *sidecartest.SpentGrantLog
	gone  *sidecartest.SpentGrantLog
}

func newTestSpentGrantStorage(t testing.TB, ctx context.Context, forged string) *testSpentGrantStorage {
	t.Helper()
	self := &testSpentGrantStorage{clock: sidecartest.NewFakeClock(server.NowUtc().Truncate(time.Millisecond))}
	self.host = sidecartest.NewFakeHost(ctx, self.clock, nil, nil, nil)
	self.host.Tasks.Register(OrphanLogJobName, func(ctx context.Context, args []byte) error { return nil })
	first, err := self.host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	self.first = first
	self.kept = sidecartest.NewSpentGrantLog(ctx, t, self.clock, first)
	self.gone = sidecartest.NewSpentGrantLog(ctx, t, self.clock, first)
	for _, log := range []*sidecartest.SpentGrantLog{self.kept, self.gone} {
		t.Cleanup(log.Close)
		if forged != "" {
			log.ReplaceBase(log.ForgedBases()[forged])
		}
	}
	networkId := server.Id(self.kept.NetworkId())
	model.Testing_CreateNetwork(ctx, networkId, "spent-"+networkId.String()[:8], server.Id(self.kept.Admission.Owner().MemberId))
	return self
}

// The network's row of kind in the incident's list, "" for none.
func testSpentGrantListed(incident *Incident, kind string, log *sidecartest.SpentGrantLog) string {
	for _, row := range incident.RowsOfKind(kind) {
		if row.RowId == log.NetworkId().String() {
			return row.Detail
		}
	}
	return ""
}

// Runs one tool over the honest log and over each forged one. refused answers why the tool refused a log, "" where it
// took it; a tool that did neither fails the test itself.
func testSpentGrantTool(t *testing.T, refused func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string) {
	for _, forged := range []string{"", "everybody is an Owner", "the approval was refused"} {
		name := forged
		if name == "" {
			name = "honest"
		}
		t.Run(name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := t.Context()
				why := refused(t, ctx, newTestSpentGrantStorage(t, ctx, forged))
				if forged == "" && why != "" {
					t.Fatalf("an honest log with an approval in it was taken for a forged one: %s", why)
				}
				// what refuses it is the comparison of the base with the log, and nothing on the way there
				if forged != "" && !strings.Contains(why, "base") {
					t.Fatalf("the forged log was not refused for its base: %q", why)
				}
			})
		})
	}
}

func TestTheRestoresApiStepReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		incident := testIncident(t, IncidentKindPostgres)
		testMarkRestoredDatabase(t, ctx, incident.IncidentId())
		err := RunApiStep(ctx, &ApiStepDeps{
			Sequencer:    model.NewConfigLogSequencer(storage.first, nil, model.AdvanceNetworkAclHead),
			FirstCluster: storage.first,
			RestoreHeld:  func() bool { return true },
			RestoredSince: func() time.Time {
				// the older snapshot of testIncidentList
				return time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
			},
			Now: server.NowUtc,
		}, &StepRun{Incident: incident, Out: &bytes.Buffer{}})
		head, headErr := model.GetNetworkAclHead(ctx, server.Id(storage.kept.NetworkId()))
		if headErr != nil {
			t.Fatal(headErr)
		}
		if why := testSpentGrantListed(incident, ListKindAclHeadRefused, storage.kept); why != "" {
			// the removals of a log that does not replay stay owed, so the step does not end
			if err == nil || head != nil {
				t.Fatalf("the step ended over a refused log (%v), its head %+v", err, head)
			}
			return why
		}
		if err != nil {
			return err.Error()
		}
		if head == nil || head.Version != storage.kept.BaseAt {
			t.Fatalf("the head is %+v, want the log's tip %d", head, storage.kept.BaseAt)
		}
		return ""
	})
}

func TestTheRestoresClosingStepReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		incident := testSiteIncidentPastHardware(t)
		reseedStart, err := reseedWindowStart(incident)
		if err != nil {
			t.Fatal(err)
		}
		sequencer := model.NewConfigLogSequencer(storage.first, nil, nil)
		if err := RunCloseStep(ctx, &CloseStepDeps{
			RepoRows:   sequencer.RestoreRepoRows,
			Blobs:      storage.host.Blobs,
			ReseedOn:   func() bool { return false },
			AddEvent:   func(ctx context.Context, event *model.AdminEvent) error { return nil },
			Now:        func() time.Time { return reseedStart.Add(31 * 24 * time.Hour) },
			SkipMarker: true,
		}, &StepRun{Incident: incident, Out: &bytes.Buffer{}}); err != nil {
			t.Fatal(err)
		}
		kept, gone := testSpentGrantListed(incident, ListKindCloseLogUnreadable, storage.kept), testSpentGrantListed(incident, ListKindCloseLogUnreadable, storage.gone)
		if (kept == "") != (gone == "") {
			t.Fatalf("one of two logs of one kind was refused: %q and %q", kept, gone)
		}
		return kept
	})
}

func TestTheSearchForLogsWithoutAnAccountReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		incident := testIncident(t, IncidentKindPostgres)
		testMarkRestoredDatabase(t, ctx, incident.IncidentId())
		if err := RunOpsStep(ctx, &OrphanLogDeps{
			Blobs:     evsservice.NewBudgetedBlobs(storage.host.Blobs),
			Sequencer: model.NewConfigLogSequencer(storage.first, nil, nil),
			Tasks:     storage.host.Tasks,
			Now:       storage.clock.Now,
		}, &StepRun{Incident: incident, Out: &bytes.Buffer{}}); err != nil {
			t.Fatal(err)
		}
		why, listed := testSpentGrantListed(incident, ListKindOrphanLogUnreadable, storage.gone), testSpentGrantListed(incident, ListKindOrphanLog, storage.gone)
		if (why == "") == (listed == "") {
			t.Fatalf("the log without an account is listed as unreadable %q and as read %q", why, listed)
		}
		return why
	})
}

func TestAHoldsSnapshotReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		networkId := server.Id(storage.kept.NetworkId())
		// the head Postgres records is the log's tip, whoever signed it, so only the replay can refuse
		if _, err := model.AdvanceNetworkAclHead(ctx, networkId, storage.kept.Tip.GetVersion(), storage.kept.Tip.GetChain(), false); err != nil {
			t.Fatal(err)
		}
		source := model.NewAbuseHoldSoftStateSource(storage.host.ServiceHost(), nil)
		var err error
		server.Tx(ctx, func(tx server.PgTx) {
			_, err = source.NetworkRepoIds(ctx, tx, networkId, storage.clock.Now())
		})
		if err != nil {
			return err.Error()
		}
		return ""
	})
}

func TestTheCountOfDeletedStorageReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		survey, err := SurveyDeletedNetworkStorage(ctx, &DeletedNetworkStorageDeps{
			Blobs:     storage.host.Blobs,
			Tasks:     storage.host.Tasks,
			Sequencer: model.NewConfigLogSequencer(storage.first, nil, nil),
			Pending:   func(ctx context.Context) ([]*sidecar.TaskRequest, error) { return nil, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if survey.LogCount != 2 || survey.NetworkCount != 1 || len(survey.Unrecorded) != 1 || survey.Unrecorded[0].Record.NetworkId != server.Id(storage.gone.NetworkId()) {
			t.Fatalf("the survey found other networks: %+v", survey)
		}
		if err := survey.Unrecorded[0].Err; err != nil {
			return err.Error()
		}
		return ""
	})
}

func TestTheCheckOfEveryLogReplaysALogWithAnApproval(t *testing.T) {
	testSpentGrantTool(t, func(t testing.TB, ctx context.Context, storage *testSpentGrantStorage) string {
		checked, err := CheckLogs(ctx, &CheckLogsDeps{FirstCluster: storage.first})
		if err != nil {
			t.Fatal(err)
		}
		if checked.LogCount != 2 || checked.GoneCount != 1 || checked.WholeCount+len(checked.Refused) != 1 {
			t.Fatalf("the check came to %+v", checked)
		}
		if len(checked.Refused) == 0 {
			return ""
		}
		fork := checked.Refused[0].Refused
		if !fork.RefusedBase || fork.N != storage.kept.BaseAt {
			t.Fatalf("the log stops at %+v, want its base at %d", fork, storage.kept.BaseAt)
		}
		return fork.Error()
	})
}
