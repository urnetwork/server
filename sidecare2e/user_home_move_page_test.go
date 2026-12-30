//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4 on ur.io: the move of the store that another device holds, as the storage page's own view shows it (DESIGN 18.10;
// the browser is SITE-3's, user_page_island_test.go).
package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The move that ur.io's storage page shows.
type home4PageMove struct {
	StepId         string `json:"step_id"`
	DirectionId    string `json:"direction_id"`
	RepoCount      int64  `json:"repo_count"`
	ByteCount      int64  `json:"byte_count"`
	MovedRepoCount int64  `json:"moved_repo_count"`
	MovedByteCount int64  `json:"moved_byte_count"`
	// the device that makes it, and what this browser may do with it
	DoneByName string `json:"done_by_name"`
	CanStart   bool   `json:"can_start"`
	CanPause   bool   `json:"can_pause"`
	CanResume  bool   `json:"can_resume"`
}

// The move that ur.io shows in tab, nil for none, as a person finds it who opens the storage page now and waits until it
// has read. A page that can't show it yet, as while its store is replaced by the one it moved to, answers false, and why.
func home4PageMoveOf(ctx context.Context, t testing.TB, page *sitePage, tab string) (*home4PageMove, bool, string) {
	t.Helper()
	opened := struct {
		View struct {
			Id string `json:"id"`
		} `json:"view"`
	}{}
	reply := page.Request(ctx, t, tab, "view_open", map[string]any{"controller": "storageMove", "args": map[string]any{}})
	if !reply.Ok {
		return nil, false, string(reply.raw)
	}
	reply.into(t, &opened)
	view := map[string]any{"view": opened.View.Id}
	// a view that the Worker ended itself is closed already
	defer page.Request(ctx, t, tab, "view_close", view)
	shown := struct {
		View struct {
			Snapshot struct {
				Read struct {
					State string `json:"state"`
					Stale string `json:"stale"`
				} `json:"read"`
				Move *home4PageMove `json:"move"`
			} `json:"snapshot"`
		} `json:"view"`
	}{}
	if err := page.awaitWithin(ctx, home3Redial, func() bool {
		if reply = page.Request(ctx, t, tab, "view_read", view); !reply.Ok {
			return true
		}
		reply.into(t, &shown)
		return shown.View.Snapshot.Read.State != sdk.SidecarReadLoading
	}); err != nil {
		t.Fatalf("ur.io's storage page is still loading: %v: %s", err, reply.raw)
	}
	read := shown.View.Snapshot.Read
	known := reply.Ok && (read.State == sdk.SidecarReadContent || read.State == sdk.SidecarReadEmpty) && read.Stale == sdk.SidecarStaleNone
	return shown.View.Snapshot.Move, known, string(reply.raw)
}

// HOME-4 in the browser. Sam's browser is a device of her network, whose store her NAS holds. She starts a compute plan,
// which moves nothing by itself, and ur.io shows no move, as her laptop's app doesn't. Only the device that holds the
// storage can move it (DESIGN 11.13.1): she starts the move at the NAS's terminal, and the NAS goes off on the way. ur.io,
// still open, shows the move as the laptop does, made by the NAS, with nothing to press, and starts none for whoever asks
// it. She shuts the tab. The NAS, on again, goes on by itself, and ur.io, open again, has no move left to show and reads her chat from
// the plan's storage.
func TestE2eUserHome4Page(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantHosted)
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openPageIsland(t, closing, userVariantStore, true, func(settings *userVariantSettings) {
			settings.TerminalTimeout = featMoveWholeTimeout
			settings.Configure = append(settings.Configure, opensFeatMoveUp, configureFeatPlans)
		})
		page, world := self.page, self.world
		attachFeatPlans(t, world)
		nas, laptop := world.Nas, world.Laptop
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		self.enroll(ctx, t, "first", "admitted")
		self.joinStore(ctx, t, "first")
		chat := self.chat(ctx, t, "first", "sam-plans")

		if err := sidecart3.GrantComputePlan(ctx, server.Id(world.NetworkId()), world.Settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		// a device hears of a new plan as it starts, and the NAS goes on holding the store
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}

		// she opens ur.io again with the plan on and the store still on her NAS, and neither screen shows a move
		page.Close(ctx, t, "first", true)
		page.Open(ctx, t, "planned")
		page.AwaitAdmission(ctx, t, "planned", "admitted")
		app := openHomeDesktop(ctx, t, laptop)
		if migrations := home4Migrations(ctx, t, app); migrations.Len() != 0 {
			t.Errorf("before she moves the store the laptop lists %d moves, the first %+v", migrations.Len(), migrations.Get(0))
		}
		if move, known, listed := home4PageMoveOf(ctx, t, page, "planned"); !known || move != nil {
			t.Errorf("before she moves the store ur.io's storage page reads %s", listed)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d that nobody moved", tip)
		}

		// she starts it at the NAS, which goes off once the hosted service has its log
		moving := nas.Terminal(ctx, t, "storage", "migrate")
		moving.Await("[y/N] ")
		moving.Answer("yes")
		cutOff := cutsOffFeatMoveUp(ctx, t, world, moving)

		// one move on both screens
		defer func() {
			if t.Failed() {
				t.Log(laptop.recentLogs())
			}
		}()
		var waits *sdk.SidecarMigration
		var move *home4PageMove
		userRecoveryWait(ctx, t, "the NAS's move on the laptop and on ur.io", func() (bool, error) {
			migrations := home4Migrations(ctx, t, app)
			if migrations.Len() != 1 {
				return false, fmt.Errorf("the laptop lists %d moves, and the NAS's terminal ended with %s", migrations.Len(), cutOff)
			}
			waits = migrations.Get(0)
			shown, known, listed := home4PageMoveOf(ctx, t, page, "planned")
			move = shown
			return known && move != nil && 0 < move.ByteCount && move.ByteCount == waits.ByteCount && move.MovedByteCount == waits.MovedByteCount,
				fmt.Errorf("the laptop lists %+v and ur.io %s", waits, listed)
		})
		if waits.DriverName != "nas" || waits.Driver || waits.Source != sdk.SidecarStorageStoreNetwork || waits.Destination != sdk.SidecarStorageStoreHosted ||
			waits.State != string(sidecar.SidecarMigrationRunning) {
			t.Errorf("the laptop shows the NAS's move as %+v", waits)
		}
		// it went off with the log at our servers, and with the settings there or not
		step := sdk.SidecarStorageMoveStepMoving
		if waits.PartId == sdk.SidecarStorageMoveStepAccount {
			step = sdk.SidecarStorageMoveStepAccount
		}
		if move.DoneByName != waits.DriverName || move.StepId != step || move.RepoCount != waits.RepoCount ||
			move.MovedRepoCount != waits.MovedRepoCount || move.DirectionId != sdk.SidecarStorageMoveDirectionUp {
			t.Errorf("ur.io shows the NAS's move as %+v and the laptop as %+v", move, waits)
		}
		if move.CanStart || move.CanPause || move.CanResume {
			t.Errorf("ur.io offers to drive the NAS's move: %+v", move)
		}

		// nothing asked of ur.io starts it, with her word or without, and she shuts the tab
		start := map[string]any{"migration": waits.MigrationId.String(), "destination": sidecar.StorageDestinationHosted}
		if reply := page.Request(ctx, t, "planned", "app_storage_migrate", start); reply.Ok {
			t.Errorf("ur.io moves a store nobody confirmed: %s", reply.raw)
		}
		start["confirmed"] = true
		if reply := page.Request(ctx, t, "planned", "app_storage_migrate", start); reply.Ok {
			t.Errorf("ur.io moves the store that the NAS holds: %s", reply.raw)
		}
		page.Close(ctx, t, "planned", true)

		nas.Start(ctx, t)
		awaitHome4NasMove(ctx, t, nas, home4MoveTimeout, "the NAS's store to be moved", func(state *sidecar.DaemonStorageState) bool {
			// nothing here is hers to answer or to go on with, so a move that stops for either stands until this step's limit
			if state.Migration == string(sidecar.SidecarMigrationPaused) || state.Migration == string(sidecar.SidecarMigrationClashed) {
				t.Fatalf("the move stopped as %q with nobody pausing it and nothing to ask:\n%s", state.Migration, nas.recentLog())
			}
			return state.Migration == string(sidecar.SidecarMigrationDone)
		})
		if state, words := userHome5NasStatus(ctx, t, nas); 0 < state.MigrationBytes {
			t.Errorf("with nothing left on the NAS its storage status says %s", words)
		}
		if tip := world.HostedTip(ctx, t); tip == 0 {
			t.Error("api holds no log after the store's move")
		}
		if run.Chaos {
			nas.Stop()
			nas.Start(ctx, t)
			run.AddFaults(1)
		}

		page.Open(ctx, t, "again")
		page.AwaitAdmission(ctx, t, "again", "admitted")
		if err := page.await(ctx, func() bool {
			screen := self.storageNow(ctx, t, "again")
			if screen == nil || screen.Mode != string(sidecar.StorageModeHosted) {
				return false
			}
			after, known, _ := home4PageMoveOf(ctx, t, page, "again")
			return known && (after == nil || after.StepId == sdk.SidecarStorageMoveStepDone)
		}); err != nil {
			_, _, listed := home4PageMoveOf(ctx, t, page, "again")
			t.Fatalf("ur.io still shows the move %s, on %+v: %v\n%s", listed, self.storageNow(ctx, t, "again"), err, page.diagnosis())
		}
		self.awaitRun(ctx, t, "again", chat, "")
		self.privacy.Check(ctx, t)
		self.keep(page)
		page.RequireNoKey(ctx, t)

		onLaptop := func() (string, error) { return laptop.Terminal(ctx, t, "harness", "show", chat).End() }
		userRecoveryWait(ctx, t, "the browser's chat on the laptop", func() (bool, error) {
			shown, err := onLaptop()
			return err == nil && strings.Contains(shown, self.said), fmt.Errorf("ur harness show: %w: %s", err, shown)
		})
		// and then the browser says that none of her words are in it alone
		if err := page.await(ctx, func() bool {
			screen := self.storageNow(ctx, t, "again")
			return screen != nil && screen.Queued == 0
		}); err != nil {
			t.Errorf("with the chat on the laptop ur.io says that %+v waits in the browser: %v", self.storageNow(ctx, t, "again"), err)
		}
		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "question", self.asked)
		closing.Plant(capture, "answer", self.said)
		closing.Screens().Reads(laptop.Name, "the browser's chat", func(context.Context) (string, error) { return onLaptop() })
		closing.Screens().Says(laptop.Name, "the browser's chat", self.asked, self.said)
		closing.leaveOut("the case counts the move's repos and bytes on both screens, and TestE2eUserHome4 each file and commit", sidecartest.CaseCheckOnce)
		closing.leaveOut("the case grants the plan and buys nothing: what a stored byte draws of a plan is the QUOTA cases'", sidecartest.CaseCheckMoney)
		closing.leaveOut("the move carries the log the NAS verified, which TestE2eUserHome4 reads on each device after it", sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
		run.Complete()
	})
}
