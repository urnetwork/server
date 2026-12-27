//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The world's shared clock (INTEGRATION.md 10.8 item 14; README.md, "Time"): sidecartest's CaseClock, given to the parts
// of a world that take one, with the taskworker's passes run at their own times on the way.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
)

// A world's one clock. Its parts take it as a sidecar.Clock; a device or a service whose clock is wrong takes Skewed's.
type caseWorldClock struct {
	*sidecartest.CaseClock
	t testing.TB

	stateLock sync.Mutex
	// each grace pass that sent, started or queued something, at its time
	gracePasses []*caseGracePass
}

// One page of a downgrades' grace pass, and what it did.
type caseGracePass struct {
	at     time.Time
	result model.DowngradeGracePassResult
}

// closing nil keeps the clock's log to itself.
func newCaseWorldClock(t testing.TB, closing *caseClose) *caseWorldClock {
	t.Helper()
	var log *sidecartest.CaseLog
	if closing != nil {
		log = closing.Log()
	}
	return &caseWorldClock{CaseClock: sidecartest.NewCaseClock(log, nil), t: t}
}

// Steps the world to at, or leaves it where time has already run past at.
func (self *caseWorldClock) advanceTo(at time.Time) {
	self.t.Helper()
	if !self.Now().Before(at) {
		return
	}
	if err := self.AdvanceTo(self.t.Context(), at); err != nil {
		self.t.Fatal(err)
	}
}

// Gives every sidecar of the world the clock, before NewWorld. api judges a device's proofs at real time, so a case that
// steps further than a proof's age keeps its devices off it.
func (self *caseWorldClock) runDevices(settings *WorldSettings) {
	if settings.T3 == nil {
		settings.T3 = sidecart3.DefaultT3WorldSettings()
	}
	settings.T3.Sidecar.DeviceClock = self
}

// Gives the world's hosted log its clock: api's sequencer, which stamps each entry and opens and ends recovery windows,
// and the worker that activates them. TLS and service tokens keep real time, so a step expires neither.
func (self *caseWorldClock) runSequencer(world *World) *model.ConfigLogSequencer {
	self.t.Helper()
	host := *world.T3().Host()
	host.Clock = self
	if budget := world.T3().ApiWriteBudget(); budget != nil {
		host.Budget = budget
	}
	cluster, err := host.Blobs.FirstCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	sequencer := controller.NewHostedConfigLogSequencer(&host, cluster, model.NewApiConfigLogSettings())
	model.SetConfigLogSequencer(sequencer)
	world.T3().OnClose(model.InstallWorkerConfigLogSequencer(sequencer))
	return sequencer
}

// Runs the taskworker's downgrade grace pass, as it is deployed, at every hour the clock passes.
func (self *caseWorldClock) runGraceWorker() {
	self.t.Helper()
	if err := self.Every("downgrade grace pass", work.DefaultDowngradeGracePassWorkSettings().PassInterval, self.passGrace); err != nil {
		self.t.Fatal(err)
	}
}

// Runs the grace pass over every network as of now, and keeps each page of it that did something.
func (self *caseWorldClock) passGrace(ctx context.Context, now time.Time) error {
	args := &work.DowngradeGracePassArgs{}
	for {
		result, err := work.DowngradeGracePassAt(ctx, now, args)
		if err != nil {
			return err
		}
		if 0 < result.StartedCount+result.KindCount+result.WarnedCount+result.MovedCount+result.QueuedCount+result.ClearedCount {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.gracePasses = append(self.gracePasses, &caseGracePass{at: now, result: result.DowngradeGracePassResult})
			}()
		}
		if result.LastNetworkId == nil {
			return nil
		}
		args.AfterNetworkId = result.LastNetworkId
	}
}

// When each warning of a grace went out.
func (self *caseWorldClock) graceWarnings() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	times := []time.Time{}
	for _, pass := range self.gracePasses {
		for range pass.result.WarnedCount {
			times = append(times, pass.at)
		}
	}
	return times
}

// HOME-8's shared clock: a network whose card failed brought its storage home on the day it fell to Community, and the
// deployed hourly pass sends its notices 30, 7 and 1 days before what is left of the old storage goes, each on its day and
// once, over 90 days of the world's clock. Files that stay with our servers have days of their own
// (TestE2eCaseClockTellsThePlansEndOnItsDays).
func TestE2eCaseClockSendsTheGraceNoticesOnTheirDays(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		graceSettings := model.DefaultNetworkDowngradeGraceSettings()
		graceSettings.SnapshotTtl = 0
		t.Cleanup(model.Testing_SetNetworkDowngradeGraceSettings(graceSettings))
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  downgrade_grace: {mode: warn}\n"))
		t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		t.Cleanup(model.Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) {
			return time.Time{}, true, nil
		}))

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("grace%s", networkId), server.NewId())
		fell := server.NowUtc().Add(-time.Hour)
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: networkId, StartTime: fell.AddDate(0, -1, 0), EndTime: fell,
			StartBalanceByteCount: 1024 * 1024, BalanceByteCount: 1024 * 1024, NetRevenue: 100_000_000, Pro: true,
		})
		chain := sha256.Sum256(networkId.Bytes())
		if advanced, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false); err != nil || !advanced {
			t.Fatalf("keep the network's hosted log: %v", err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, fell)
		})
		if err := model.SetNetworkStoredByteCount(ctx, networkId, 4096); err != nil {
			t.Fatal(err)
		}

		clock := newCaseWorldClock(t, nil)
		clock.runGraceWorker()
		clock.advanceTo(fell.Add(26 * time.Hour))
		grace, err := model.GetNetworkDowngradeGrace(ctx, networkId)
		if err != nil || grace == nil || grace.EffectiveKind() != model.NetworkDowngradeGraceKindLapse {
			t.Fatalf("a day after the fall the grace is %+v, %v", grace, err)
		}
		end := grace.EndTime
		if days := end.Sub(grace.DowngradeTime) / (24 * time.Hour); days != 90 {
			t.Fatalf("a lapse keeps what is left of the old storage %d days, want 90", days)
		}

		clock.advanceTo(end.Add(-31 * 24 * time.Hour))
		if warnings := clock.graceWarnings(); len(warnings) != 0 {
			t.Fatalf("a notice went out at %v, before its day", warnings)
		}
		clock.advanceTo(end.Add(-time.Hour))
		warnings := clock.graceWarnings()
		if len(warnings) != 3 {
			t.Fatalf("the grace sent notices at %v, want three", warnings)
		}
		for index, leadDays := range []int{30, 7, 1} {
			due := end.Add(-time.Duration(leadDays) * 24 * time.Hour)
			if late := warnings[index].Sub(due); late < 0 || time.Hour < late {
				t.Errorf("the %d-day notice went out %s after its time, want within the pass's hour", leadDays, late)
			}
		}
		after, err := model.GetNetworkDowngradeGrace(ctx, networkId)
		if err != nil || after == nil || !after.EndTime.Equal(end) {
			t.Fatalf("the notices moved the end from %s: %+v, %v", end, after, err)
		}
		if passes := clock.PassCount("downgrade grace pass"); passes < 89*24 || 90*24 < passes {
			t.Errorf("the hourly pass ran %d times over 90 days", passes)
		}
	})
}

// A device on the world's clock signs its files at the clock's time, as far ahead of real time as a step inside a
// proof's age takes it.
func TestE2eCaseClockRunsTheDevices(t *testing.T) {
	const step = 30 * time.Second
	e2eTestEnv().Run(t, func(t testing.TB) {
		clock := newCaseWorldClock(t, nil)
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		clock.runDevices(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		evs, err := network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo := evs.Repo(repoId)
		write := func(body string) time.Time {
			t.Helper()
			if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: "note.txt", Content: strings.NewReader(body), Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true})
			if err != nil || len(history.Versions) == 0 {
				t.Fatalf("the note's history: %+v, %v", history, err)
			}
			return history.Versions[0].Time
		}
		if signed := write("before the step"); time.Now().Add(step / 2).Before(signed) {
			t.Fatalf("a file written before the step is signed at %s", signed)
		}
		clock.advanceTo(clock.Now().Add(step))
		began := clock.Now().Truncate(time.Millisecond)
		if signed := write("after the step"); signed.Before(began) || clock.Now().Before(signed) || signed.Before(time.Now().Add(step/2)) {
			t.Fatalf("a file written between %s and %s on the world's clock is signed at %s", began, clock.Now(), signed)
		}
	})
}

var _ sidecar.Clock = (*caseWorldClock)(nil)
