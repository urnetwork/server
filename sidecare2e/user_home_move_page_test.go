//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4's wizard on ur.io: the move of a store another device holds, as the page Worker lists and drives it (FS-132,
// FS-133, D-SDK-33; the browser is SITE-3's, user_page_island_test.go).
package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One move as ur.io shows it.
type home4PageMove struct {
	Migration string `json:"migration"`
	State     string `json:"state"`
	Running   bool   `json:"running"`
	Source    struct {
		Mode string `json:"mode"`
		Name string `json:"name"`
	} `json:"source"`
	Destination *struct {
		Store string `json:"store"`
	} `json:"destination"`
	Choices []struct {
		Store string `json:"store"`
	} `json:"choices"`
	Repos  int   `json:"repos"`
	Moved  int   `json:"moved"`
	Bytes  int64 `json:"bytes"`
	Room   int64 `json:"room"`
	Review bool  `json:"review"`
	Failed bool  `json:"failed"`
	// the repos that wait for her
	Clashes []*home4PageClash `json:"clashes"`
}

// Two stores that both have something under one name, and what the person may choose.
type home4PageClash struct {
	Clash   string   `json:"clash"`
	Reason  string   `json:"reason"`
	Choices []string `json:"choices"`
}

// The move ur.io lists by an id, nil for none.
func home4PageMoveOf(ctx context.Context, t testing.TB, page *sitePage, tab string, migrationId string) (*home4PageMove, string) {
	t.Helper()
	reply := page.Request(ctx, t, tab, "app_storage_migrations", nil)
	if !reply.Ok {
		return nil, string(reply.raw)
	}
	listed := struct {
		View struct {
			Migrations []*home4PageMove `json:"migrations"`
		} `json:"view"`
	}{}
	reply.into(t, &listed)
	for _, move := range listed.View.Migrations {
		if move.Migration == migrationId {
			return move, string(reply.raw)
		}
	}
	return nil, string(reply.raw)
}

// HOME-4's wizard in the browser. Sam's browser is a device of her network, whose store her NAS holds. She starts a
// compute plan, and ur.io, still open, lists the NAS's waiting move as her laptop's app does: the same move, repos,
// bytes, room and destination. She starts it there, answers there what the wizard asks about the repos the browser
// made, and shuts the tab. The NAS goes on, and ur.io, open again, shows it done and reads her chat from the plan's storage.
func TestE2eUserHome4Page(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantHosted)
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openPageIsland(t, closing, userVariantStore, true)
		page, world := self.page, self.world
		nas, laptop := world.Nas, world.Laptop
		self.enroll(ctx, t, "first", "admitted")
		self.joinStore(ctx, t, "first")
		chat := self.chat(ctx, t, "first", "sam-plans")

		if err := sidecart3.GrantComputePlan(ctx, server.Id(world.NetworkId()), world.Settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		}

		// she opens ur.io again with the plan on and the store still on her NAS
		page.Close(ctx, t, "first", true)
		page.Open(ctx, t, "planned")
		page.AwaitAdmission(ctx, t, "planned", "admitted")

		// one move on both screens
		app := openHomeDesktop(ctx, t, laptop)
		var waits *sdk.SidecarMigration
		var move *home4PageMove
		userRecoveryWait(ctx, t, "the NAS's move on the laptop and on ur.io", func() (bool, error) {
			migrations := home4Migrations(ctx, t, app)
			if migrations.Len() != 1 {
				return false, fmt.Errorf("the laptop lists %d moves", migrations.Len())
			}
			waits = migrations.Get(0)
			listed := ""
			move, listed = home4PageMoveOf(ctx, t, page, "planned", waits.MigrationId.String())
			return move != nil && 0 < move.Repos && move.Bytes == waits.ByteCount, fmt.Errorf("the laptop lists %+v and ur.io %s", waits, listed)
		})
		if move.State != waits.State || move.Repos != waits.Repos.Len() || move.Room != waits.RoomByteCount || move.Moved != 0 ||
			move.Running || move.Failed || move.Source.Mode != string(sidecar.StorageModeNetwork) {
			t.Errorf("ur.io shows the NAS's move as %+v and the laptop as %+v", move, waits)
		}
		if len(home4HolderJoins(waits)) == 0 {
			t.Errorf("the laptop does not say that the NAS joins the admins of what the browser made: %+v", waits)
		}
		if len(move.Choices) != 1 || move.Choices[0].Store != sidecar.StorageDestinationHosted {
			t.Fatalf("ur.io offers the move %+v", move.Choices)
		}

		// she starts it there and shuts the tab
		start := map[string]any{"migration": move.Migration, "destination": move.Choices[0].Store}
		if reply := page.Request(ctx, t, "planned", "app_storage_migrate", start); reply.Ok {
			t.Errorf("ur.io moves a store nobody confirmed: %s", reply.raw)
		}
		start["confirmed"] = true
		page.Do(ctx, t, "planned", "app_storage_migrate", start, nil)

		// ur.io shows what moves, what the browser made with it, and she starts it again with that read
		wizard := newHome4Walk(ctx, t, "laptop", func() *sdk.Sidecar { return app })
		review := wizard.settles(ctx, t, "the review of what moves", sidecar.SidecarMigrationPaused)
		move, listed := home4PageMoveOf(ctx, t, page, "planned", move.Migration)
		if move == nil || !move.Review || 0 < len(move.Clashes) || !review.NeedsReview || move.State != review.State || move.Repos != review.Repos.Len() || move.Bytes != review.ByteCount {
			t.Fatalf("ur.io shows the review as %s and the laptop as %+v", listed, review)
		}
		wizard.requireNoQuestion(t, review)
		page.Do(ctx, t, "planned", "app_storage_migrate", start, nil)
		page.Close(ctx, t, "planned", true)
		awaitHome4NasMove(ctx, t, nas, 2*time.Minute, "the NAS's store to be moved", func(state *sidecar.DaemonStorageState) bool {
			// nothing here is hers to answer or to go on with, so a move that stops for either stands until this step's limit
			if state.Migration == string(sidecar.SidecarMigrationPaused) || state.Migration == string(sidecar.SidecarMigrationClashed) {
				wizard.read(ctx, t)
				wizard.log(t)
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
			after, _ := home4PageMoveOf(ctx, t, page, "again", move.Migration)
			return screen != nil && screen.Mode == string(sidecar.StorageModeHosted) && (after == nil || after.State == string(sidecar.SidecarMigrationDone))
		}); err != nil {
			after, listed := home4PageMoveOf(ctx, t, page, "again", move.Migration)
			t.Fatalf("ur.io still shows the move %+v in %s, on %+v: %v\n%s", after, listed, self.storageNow(ctx, t, "again"), err, page.diagnosis())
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
