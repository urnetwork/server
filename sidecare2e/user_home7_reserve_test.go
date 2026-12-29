//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-7's move of a NAS's store to the hosted one, whose storage reserve the network's credits cannot fund, and the one
// a new Team brings.

package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	// the credit Sam bought: what 30 days of some 40 KB cost, of the megabytes he has
	home7ReserveCreditNanoUsd = 2_000
	home7CreditWaitWords      = "Your credit doesn't cover the storage yet."
)

// HOME-7's "a failed reserve check leaves the remaining data in place and the bar visible". Sam's NAS holds his notes
// and photos, and his credit pays for far less than they need. He moves the store up at the NAS's terminal, and the NAS
// goes off once a part of it has arrived. The hour's reserve then fails: back on, the NAS moves no more and says that it
// waits for credit, as his laptop does. Nothing that had not moved leaves the NAS, his devices open it there, and the
// bar of the NAS's app stays. With credit enough the move goes on by itself, and all of it is in the hosted store.
func TestE2eUserHome7ReserveFails(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		usage := sidecart3.NewEvsUsageRecorder(nil)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatTierLedger(usage))
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		tier := attachFeatTierLedger(t, world, usage)
		// a plan includes far more than the case stores, and with nothing included his credit pays for every byte
		userVariantCleanup(t, model.Testing_SetNetworkStorageIncluded(0, 0))
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		notes, notesFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the notes' name"), "notes on the phone", 6, home4FileByteCount)
		photos, photosFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the photos' name"), "photos on the phone", 6, home4FileByteCount)
		files := map[*home3Store]map[string]string{notes: notesFiles, photos: photosFiles}

		networkId := server.Id(world.NetworkId())
		if err := sidecart3.GrantComputePlan(ctx, networkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		tier.credit(ctx, networkId, computemodel.ComputeLotKindPurchase, home7ReserveCreditNanoUsd)
		// a device hears of a new plan as it starts, and the NAS goes on serving the store until the move
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}

		// he starts the move at the NAS, which goes off once more has arrived than his credit holds
		awaitFeatWords(ctx, t, nas, "Your storage can move to URnetwork.", "storage", "migrate")
		cutsOffFeatMove(ctx, t, nas, nas.Terminal(ctx, t, "storage", "migrate"), "a part of the store to be moved", func(ctx context.Context) bool {
			held, err := tier.nightly.storedByteCount(ctx, networkId)
			if err != nil {
				t.Fatal(err)
			}
			return 2*home7ReserveCreditNanoUsd < tier.reservePrice(held)
		})

		// the hour's reserve: his credit does not hold 30 days of what is there now
		listed := func(want bool) {
			t.Helper()
			if refusal, err := worldStorageOverLimit(ctx, networkId); err != nil || (refusal != nil) != want {
				t.Fatalf("the hosted store's list holds %+v for the network, want a row %t (%v)", refusal, want, err)
			}
			// evs serves on from the list as it stands now
			if err := world.World.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
		}
		stored := tier.count(ctx, networkId)
		tier.hour(ctx, networkId)
		if need, reserve := tier.reservePrice(stored), tier.reserve(ctx, networkId); reserve == nil || need <= reserve.AmountNanoUsd {
			t.Fatalf("%d bytes set %+v aside, all of the %d nano-USD they need", stored, reserve, need)
		}
		listed(true)

		// back on, it moves no more, and both his computers and the bar say so
		var nasApp *sdk.Sidecar
		var walk *home4Walk
		waitsForCredit := func(when string) {
			t.Helper()
			nas.Start(ctx, t)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			nasApp = openHomeDesktop(ctx, t, nas)
			for _, native := range []*userVariantNative{nas, laptop} {
				awaitFeatWords(ctx, t, native, home7CreditWaitWords, "storage", "status")
			}
			walk = newHome4Walk(ctx, t, "nas", func() *sdk.Sidecar { return nasApp })
			walk.await(ctx, t, when+" the NAS's app to say that the move waits for credit", func(migration *sdk.SidecarMigration) bool {
				return migration.WaitsFor == string(sidecar.StorageMoveWaitCredit)
			})
			walk.unfinished(ctx, t, when)
		}
		waitsForCredit("without the reserve")
		words, err := nas.run(ctx, "storage", "status")
		if err != nil || !strings.Contains(words, "credits set aside for retention") ||
			!strings.Contains(words, "New uploads are paused until you add compute. Everything stored stays readable.") {
			t.Errorf("without the reserve ur storage status on the NAS says %q, %v", words, err)
		}
		closing.Screens().Showed("nas", "the move without the reserve", words)
		closing.Screens().Says("nas", "the move without the reserve", home7CreditWaitWords)
		if run.Chaos {
			// it waits over a restart of the NAS
			if err := nasApp.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the NAS's app: %v", err)
			}
			nas.Stop()
			waitsForCredit("after a restart without the reserve")
			run.AddFaults(1)
		}
		reopenHomePhone(ctx, t, world, sidecar.StorageModeHosted)
		app := world.Phone.app
		left := 0
		for store, texts := range files {
			if !walk.repo(t, store.repoId).Finished {
				left++
			}
			for path, text := range texts {
				store.awaitOpen(ctx, t, app, path, text)
			}
			store.awaitExport(ctx, t, laptop, texts)
		}
		if left == 0 {
			walk.log(t)
			t.Fatal("neither his notes nor his photos were left at the NAS")
		}
		walk.unfinished(ctx, t, "with everything read")

		// credit enough, and the next hour sets the reserve aside
		tier.credit(ctx, networkId, computemodel.ComputeLotKindSubscription, 20*computemodel.ComputeCreditNanoUsd)
		tier.hour(ctx, networkId)
		if reserve := tier.reserve(ctx, networkId); reserve == nil || reserve.AmountNanoUsd < tier.reservePrice(stored) {
			t.Fatalf("with credit enough %d bytes set %+v aside", stored, reserve)
		}
		listed(false)
		walk.await(ctx, t, "the move to go on by itself to its end", func(migration *sdk.SidecarMigration) bool {
			return migration.State == string(sidecar.SidecarMigrationDone)
		})
		if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != string(sidecar.SidecarMigrationDone) {
			t.Errorf("the move is done in the NAS's app and the NAS says\n%s", words)
		}
		for device, open := range map[string]*sdk.Sidecar{"nas": nasApp, "phone": app} {
			if bar := home3Bar(ctx, t, open); bar.Kind != "none" {
				t.Errorf("the move is done and the %s's bar reads %+v", device, bar)
			}
		}

		// it is all in the hosted store, with the NAS off
		awaitHome7Hosted(ctx, t, app)
		nas.Stop()
		for store, texts := range files {
			for path, text := range texts {
				store.shows(ctx, t, closing, "phone", app, path, text)
			}
			store.awaitExport(ctx, t, laptop, texts)
		}
		privacy.Check(ctx, t)
		// the NAS may move his notes and photos as they are, and joins the admins of the vault his phone made him
		expected := photos.caseNetwork(append(notes.caseFiles("phone", notesFiles), photos.caseFiles("phone", photosFiles)...),
			"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone",
			"repo_create by phone", "repo_grant by phone", "repo_admin by nas",
			// the log says that the storage comes from the NAS, and once all of it has arrived that nothing does any more
			"indexer_set by nas", "indexer_set by nas")
		expected.community, expected.reached = false, true
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-7's "or creates a Team". Sam's NAS holds the store of his Community network, with a file of his phone's. He makes
// the network a Team in the app, which moves nothing by itself: his phone goes on with the NAS, whose terminal alone can
// move the store. He moves it there, and the Team's hosted storage goes on with the NAS's own log: his phone and laptop
// open the file there, the NAS off.
func TestE2eUserHome7TeamMovesUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop, phone := world.Nas, world.Laptop, world.Phone
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		notes, files := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the notes' name"), "notes on the phone", 2, 0)

		// he makes his network a Team in the app, and its plan starts
		networkId := server.Id(world.NetworkId())
		world.signInPhone(t)
		answer, err := phone.app.Team().CreateTeam(`{"network_name":"sams-team"}`)
		created := struct {
			userDecTeamAnswer
			NetworkId server.Id `json:"network_id"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), &created) != nil || !created.Ok || created.NetworkId != networkId {
			t.Fatalf("Sam makes his network a Team in the app: %s, %v", answer, err)
		}
		userVariantCleanup(t, worldInstallTeamData(1024*1024*1024))
		if err := worldGrantTeamTier(ctx, networkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		// a device hears of a new plan as it starts, and the NAS goes on serving the store until the move
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		for path, text := range files {
			notes.awaitOpen(ctx, t, phone.app, path, text)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}

		// the plan recorded no move, the storage's page offers one on his phone and on the NAS (DESIGN 20.5, owner decision
		// 1593), and the laptop says where he can move it
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone's page to offer the move", func(ctx context.Context) (bool, error) {
			// he takes the phone out to look: an app reads its plan again as it comes to the front
			phone.app.SetForeground(false)
			phone.app.SetForeground(true)
			return homeStorageStatus(ctx, t, phone.app).CanMoveToHosted, nil
		})
		if moves := home4Migrations(ctx, t, phone.app); moves == nil || moves.Len() != 0 {
			t.Errorf("nobody moved the store and the phone lists the moves %+v", moves)
		}
		if state, words := userHome5NasStatus(ctx, t, nas); !state.CanMoveToHosted || state.Migrations != 0 {
			t.Errorf("the NAS offers no move, or has one that nobody asked for: %+v\n%s", state, words)
		}
		awaitFeatWords(ctx, t, laptop, "can move it. Open URnetwork there", "storage", "migrate")
		if run.Chaos {
			// the NAS goes off once our servers have its log, goes on by itself as it is back, and he follows it to its end
			moving := nas.Terminal(ctx, t, "storage", "migrate")
			cutOff := cutsOffFeatMoveUp(ctx, t, world, moving)
			nas.Start(ctx, t)
			run.AddFaults(1)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			if resumed := moveFeatNativeWhole(ctx, t, nas); !strings.Contains(resumed, "done: ") {
				if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != string(sidecar.SidecarMigrationDone) {
					t.Fatalf("the move the NAS was cut off in went on with %q\n%s\nafter %s", resumed, words, cutOff)
				}
			}
		} else {
			movesFeatStoreUp(ctx, t, nas)
		}
		if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != string(sidecar.SidecarMigrationDone) {
			t.Fatalf("after its move the NAS shows %+v\n%s", state, words)
		}
		if held := userHome7HostedByteCount(ctx, t, world); held == 0 {
			t.Error("the Team's hosted storage holds nothing of the moved store")
		}
		reopenHomePhone(ctx, t, world, sidecar.StorageModeHosted)
		awaitHome7Hosted(ctx, t, phone.app)
		nas.Stop()
		for path, text := range files {
			notes.shows(ctx, t, closing, "phone", phone.app, path, text)
		}
		notes.awaitExport(ctx, t, laptop, files)
		privacy.Check(ctx, t)
		expected := notes.caseNetwork(notes.caseFiles("phone", files), "indexer_set by nas", "sidecar_admit by nas",
			"sidecar_admit by nas", "repo_create by phone", "repo_grant by phone", "repo_admin by nas",
			// the log says that the storage comes from the NAS, and once all of it has arrived that nothing does any more
			"indexer_set by nas", "indexer_set by nas")
		expected.community, expected.reached = false, true
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Waits until the phone's app uses the hosted store, with nothing left to move.
func awaitHome7Hosted(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	status := &sdk.SidecarStorageStatus{}
	defer func() {
		if t.Failed() {
			t.Logf("the phone's storage reads %+v", status)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to use the hosted store", func(context.Context) (bool, error) {
		status = homeStorageStatus(ctx, t, app)
		// the plan alone makes the mode hosted, with the content still at home
		_, inUse := app.Core().StorageStoreRefs()
		return inUse.Mode == sidecar.StorageModeHosted && status.Mode == string(sidecar.StorageModeHosted) && !status.MigrationPending, nil
	})
}
