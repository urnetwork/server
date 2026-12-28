package sidecarrestore

// §19.10's close step (OPS-M3-05) on a fake store with no database: it waits 30 days after the hardware step and for
// reseed to be off; it names each projected repo nothing re-seeded and each that came back only under an EvsReseed, in
// the incident and its network's admin events, never a repo the log shreds; it says what it cannot name; and a rerun
// adds nothing (QD-214's flag by repo, FI-5's stated residual).

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A fake store of one metadata cluster and a segment cluster, on a fake clock.
func testCloseBlobs() *sidecartest.FakeBlobs {
	return sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
}

// Places repoId on the store's first cluster and writes its repo/ there, active, as a re-seed's first calls leave it; with
// underStatement, a Signed EvsReseed under reseed/<repo>/<ref> too. lostRefIds are the refs evs names there as back
// without some of their content.
func testCloseReseedRepo(t testing.TB, ctx context.Context, blobs *sidecartest.FakeBlobs, networkId server.Id, repoId sidecar.Id, underStatement bool, lostRefIds ...sidecar.Id) {
	t.Helper()
	testClosePlaceRepo(t, ctx, blobs, networkId, repoId, protocol.EvsRepoState_EVS_REPO_ACTIVE, lostRefIds...)
	if !underStatement {
		return
	}
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutIfNoneMatch(ctx, evsservice.ReseedKey(repoId, sidecar.NewId()), []byte("a signed EvsReseed"), nil); err != nil {
		t.Fatal(err)
	}
}

// Places repoId on the store's first cluster and writes its repo/ there in state, naming lostRefIds.
func testClosePlaceRepo(t testing.TB, ctx context.Context, blobs *sidecartest.FakeBlobs, networkId server.Id, repoId sidecar.Id, state protocol.EvsRepoState, lostRefIds ...sidecar.Id) {
	t.Helper()
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	placement, err := (&sidecar.EvsRepoPlace{ClusterId: first.ClusterId(), CreatorSidecarId: sidecar.NewId()}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutIfNoneMatch(ctx, sidecar.EvsPlaceKey(repoId), placement, nil); err != nil {
		t.Fatal(err)
	}
	lostRefs := [][]byte{}
	for _, refId := range lostRefIds {
		lostRefs = append(lostRefs, refId.Bytes())
	}
	object, err := sidecar.MarshalEvsRepoObject(&protocol.EvsRepoObject{
		RepoId:    repoId.Bytes(),
		Kind:      protocol.RepoKind_REPO_KIND_GENERAL,
		NetworkId: sidecar.Id(networkId).Bytes(),
		State:     state,
		Format:    sidecar.EvsRepoFormat2,

		LostRefIds: lostRefs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutIfNoneMatch(ctx, sidecar.EvsRepoObjectKey(repoId), object, nil); err != nil {
		t.Fatal(err)
	}
}

// Writes an entry key under networkId's log on the store's first cluster, so the step lists the network.
func testCloseLogEntry(t testing.TB, ctx context.Context, blobs *sidecartest.FakeBlobs, networkId server.Id) {
	t.Helper()
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.PutIfNoneMatch(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId))+"0000000000000001", []byte("an entry"), nil); err != nil {
		t.Fatal(err)
	}
}

// A repo row, deleted at deletedAt with now or not, or live when deletedAt is zero.
func testCloseRepoRow(repoId sidecar.Id, deletedAt time.Time, now bool) *protocol.AclRepo {
	row := &protocol.AclRepo{RepoId: repoId.Bytes()}
	if !deletedAt.IsZero() {
		row.Deletion = &protocol.AclRepoDeletionRow{DeletionId: sidecar.NewId().Bytes(), Now: now, DeletedAt: 3, DeletedTimeMs: deletedAt.UnixMilli()}
	}
	return row
}

// A site incident with qualified hardware and a completed API replay.
func testSiteIncidentPastHardware(t testing.TB) *Incident {
	t.Helper()
	incident := testIncident(t, IncidentKindSite)
	frame := NewFrame()
	for _, step := range []string{StepHardware, StepOps, StepAbuse, StepDns, StepApi} {
		if err := frame.EndStepByHand(incident, step, "by hand in this test"); err != nil {
			t.Fatal(err)
		}
	}
	return incident
}

func TestCloseStepNamesWhatTheRestoreCouldNotBringBack(t *testing.T) {
	ctx := t.Context()
	blobs := testCloseBlobs()
	networkId := server.NewId()
	back, missing, underReseed, restorable, shreddedNow, shreddedOld := sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
	// one back without some content, and one that is that and under a statement too
	contentLost, bothFound := sidecar.NewId(), sidecar.NewId()
	testCloseLogEntry(t, ctx, blobs, networkId)
	testCloseReseedRepo(t, ctx, blobs, networkId, back, false)
	testCloseReseedRepo(t, ctx, blobs, networkId, underReseed, true)
	testCloseReseedRepo(t, ctx, blobs, networkId, contentLost, false, sidecar.NewId())
	testCloseReseedRepo(t, ctx, blobs, networkId, bothFound, true, sidecar.NewId(), sidecar.NewId())

	incident := testSiteIncidentPastHardware(t)
	reseedStart, err := reseedWindowStart(incident)
	connect.AssertEqual(t, err, nil)
	now := reseedStart.Add(29 * 24 * time.Hour)
	reseedOn := true
	events := []*model.AdminEvent{}
	deps := &CloseStepDeps{
		RepoRows: func(ctx context.Context, logNetworkId server.Id) ([]*protocol.AclRepo, bool, error) {
			connect.AssertEqual(t, logNetworkId, networkId)
			return []*protocol.AclRepo{
				testCloseRepoRow(back, time.Time{}, false),
				testCloseRepoRow(missing, time.Time{}, false),
				testCloseRepoRow(underReseed, time.Time{}, false),
				testCloseRepoRow(restorable, now.Add(-2*24*time.Hour), false),
				testCloseRepoRow(shreddedNow, now.Add(-time.Hour), true),
				testCloseRepoRow(shreddedOld, now.Add(-8*24*time.Hour), false),
			}, true, nil
		},
		Blobs:    blobs,
		ReseedOn: func() bool { return reseedOn },
		AddEvent: func(ctx context.Context, event *model.AdminEvent) error {
			events = append(events, event)
			return nil
		},
		Now:        func() time.Time { return now },
		SkipMarker: true,
	}
	run := &StepRun{Incident: incident, Out: &bytes.Buffer{}}

	// 29 days after the hardware step: re-seeding still runs
	connect.AssertEqual(t, errors.Is(RunCloseStep(ctx, deps, run), ErrCloseTooEarly), true)
	now = reseedStart.Add(31 * 24 * time.Hour)
	deps.RepoRows = func(ctx context.Context, logNetworkId server.Id) ([]*protocol.AclRepo, bool, error) {
		return []*protocol.AclRepo{
			testCloseRepoRow(back, time.Time{}, false),
			testCloseRepoRow(missing, time.Time{}, false),
			testCloseRepoRow(underReseed, time.Time{}, false),
			testCloseRepoRow(contentLost, time.Time{}, false),
			testCloseRepoRow(bothFound, time.Time{}, false),
			testCloseRepoRow(restorable, now.Add(-2*24*time.Hour), false),
			testCloseRepoRow(shreddedNow, now.Add(-time.Hour), true),
			testCloseRepoRow(shreddedOld, now.Add(-8*24*time.Hour), false),
		}, true, nil
	}
	// reseed still on
	connect.AssertEqual(t, errors.Is(RunCloseStep(ctx, deps, run), ErrCloseReseedOn), true)
	connect.AssertEqual(t, len(events), 0)
	reseedOn = false

	for range 2 {
		connect.AssertEqual(t, RunCloseStep(ctx, deps, run), nil)
	}
	notReseeded := map[string]bool{}
	for _, row := range incident.RowsOfKind(ListKindCloseNotReseeded) {
		notReseeded[row.RowId] = true
		connect.AssertEqual(t, row.Detail, "network "+networkId.String())
	}
	connect.AssertEqual(t, notReseeded, map[string]bool{missing.String(): true, restorable.String(): true})
	named := func(kind string) map[string]bool {
		repoIds := map[string]bool{}
		for _, row := range incident.RowsOfKind(kind) {
			repoIds[row.RowId] = true
		}
		return repoIds
	}
	connect.AssertEqual(t, len(incident.RowsOfKind(ListKindCloseUnderReseed)), 2)
	connect.AssertEqual(t, named(ListKindCloseUnderReseed), map[string]bool{underReseed.String(): true, bothFound.String(): true})
	connect.AssertEqual(t, len(incident.RowsOfKind(ListKindCloseContentLost)), 2)
	connect.AssertEqual(t, named(ListKindCloseContentLost), map[string]bool{contentLost.String(): true, bothFound.String(): true})
	// one event a finding, in its network's chain, written once
	connect.AssertEqual(t, len(events), 6)
	actions := map[string]int{}
	for _, event := range events {
		actions[event.Action] += 1
		connect.AssertEqual(t, event.NetworkId, networkId)
		connect.AssertEqual(t, event.ActorKind, model.AdminEventActorSystem)
		connect.AssertEqual(t, event.TargetKind, closeAdminEventTargetRepo)
		connect.AssertEqual(t, event.TargetId == nil, false)
	}
	connect.AssertEqual(t, actions, map[string]int{closeAdminEventActionNotReseeded: 2, closeAdminEventActionUnderReseed: 2, closeAdminEventActionContentLost: 2})
	// the report says what it cannot name, never an erasure
	report := []string{}
	for _, row := range incident.RowsOfKind(ListKindCloseReport) {
		report = append(report, row.Detail)
	}
	connect.AssertEqual(t, report, []string{closeReportEraseResidual, closeReportDrops})
	for _, row := range incident.Rows() {
		connect.AssertEqual(t, strings.Contains(row.Detail, "erased "), false)
	}
}

// A device that places a lost repo again and gets no further, its group being gone with the store, brings nothing of it
// back: the repo stands keying as the list is written, and is named to its network's admins like one nobody placed.
func TestCloseStepNamesALostRepoThatADeviceOnlyPlacedAgain(t *testing.T) {
	ctx := t.Context()
	blobs := testCloseBlobs()
	networkId := server.NewId()
	back, placedAgain := sidecar.NewId(), sidecar.NewId()
	testCloseLogEntry(t, ctx, blobs, networkId)
	testCloseReseedRepo(t, ctx, blobs, networkId, back, false)
	testClosePlaceRepo(t, ctx, blobs, networkId, placedAgain, protocol.EvsRepoState_EVS_REPO_KEYING)

	incident := testSiteIncidentPastHardware(t)
	reseedStart, err := reseedWindowStart(incident)
	connect.AssertEqual(t, err, nil)
	told := []server.Id{}
	deps := &CloseStepDeps{
		RepoRows: func(ctx context.Context, networkId server.Id) ([]*protocol.AclRepo, bool, error) {
			return []*protocol.AclRepo{testCloseRepoRow(back, time.Time{}, false), testCloseRepoRow(placedAgain, time.Time{}, false)}, true, nil
		},
		Blobs:    blobs,
		ReseedOn: func() bool { return false },
		AddEvent: func(ctx context.Context, event *model.AdminEvent) error {
			connect.AssertEqual(t, event.Action, closeAdminEventActionNotReseeded)
			told = append(told, *event.TargetId)
			return nil
		},
		Now:        func() time.Time { return reseedStart.Add(31 * 24 * time.Hour) },
		SkipMarker: true,
	}
	connect.AssertEqual(t, RunCloseStep(ctx, deps, &StepRun{Incident: incident, Out: &bytes.Buffer{}}), nil)
	named := []string{}
	for _, row := range incident.RowsOfKind(ListKindCloseNotReseeded) {
		named = append(named, row.RowId)
	}
	connect.AssertEqual(t, named, []string{placedAgain.String()})
	connect.AssertEqual(t, told, []server.Id{server.Id(placedAgain)})
}

// The close waits for the hardware step's end, which the list must record.
func TestCloseStepNeedsTheHardwareStepsEnd(t *testing.T) {
	incident := testIncident(t, IncidentKindSite)
	deps := &CloseStepDeps{Blobs: testCloseBlobs(), ReseedOn: func() bool { return false }, SkipMarker: true}
	err := RunCloseStep(t.Context(), deps, &StepRun{Incident: incident, Out: &bytes.Buffer{}})
	connect.AssertEqual(t, errors.Is(err, ErrCloseNoHardwareEnd), true)
}

// The protected replay can take days. A newer incident opens at api, and an older one opened at hardware.
func TestCloseWindowStartsAfterBothHardwareAndApi(t *testing.T) {
	start := time.Date(2026, time.November, 6, 0, 0, 0, 0, time.UTC)
	for _, order := range [][]string{{StepHardware, StepApi}, {StepApi, StepHardware}} {
		incident := testIncident(t, IncidentKindSite)
		for index, step := range order {
			if err := incident.recordStepEnded(step, start.Add(time.Duration(index)*24*time.Hour), stepEndedRan); err != nil {
				t.Fatal(err)
			}
		}
		got, err := reseedWindowStart(incident)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, got, start.Add(24*time.Hour))
	}
}

// A log the step cannot read is listed, its repos unnamed, and the report goes on.
func TestCloseStepListsALogItCannotRead(t *testing.T) {
	ctx := t.Context()
	blobs := testCloseBlobs()
	networkId := server.NewId()
	testCloseLogEntry(t, ctx, blobs, networkId)
	incident := testSiteIncidentPastHardware(t)
	reseedStart, _ := reseedWindowStart(incident)
	deps := &CloseStepDeps{
		RepoRows: func(ctx context.Context, networkId server.Id) ([]*protocol.AclRepo, bool, error) {
			return nil, true, model.ErrRestoreRepoIdsUnreadable
		},
		Blobs:      blobs,
		ReseedOn:   func() bool { return false },
		AddEvent:   func(ctx context.Context, event *model.AdminEvent) error { return errors.New("no event expected") },
		Now:        func() time.Time { return reseedStart.Add(31 * 24 * time.Hour) },
		SkipMarker: true,
	}
	connect.AssertEqual(t, RunCloseStep(ctx, deps, &StepRun{Incident: incident, Out: &bytes.Buffer{}}), nil)
	unreadable := incident.RowsOfKind(ListKindCloseLogUnreadable)
	connect.AssertEqual(t, len(unreadable), 1)
	connect.AssertEqual(t, unreadable[0].RowId, networkId.String())
}

// The process's frame holds the close step's function, which `sidecarctl sidecar restore close` runs.
func TestCloseStepIsRegisteredInTheProcesssFrame(t *testing.T) {
	for _, step := range DefaultFrame().Steps() {
		if step.Name == StepClose {
			connect.AssertEqual(t, step.Function != nil, true)
			connect.AssertEqual(t, step.SiteOnly, true)
		}
	}
}
