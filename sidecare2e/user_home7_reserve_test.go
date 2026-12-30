//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-7's move of a NAS's store to the hosted one, whose storage reserve the network's credits cannot fund, and the one
// a new Team brings.

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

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
		pricesFeatPlans(t, tier.computeLedgerWorld)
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
		stopsHome7Nas(t, closing, nas)
		for store, texts := range files {
			for path, text := range texts {
				store.shows(ctx, t, closing, "phone", app, path, text)
			}
			store.awaitExport(ctx, t, laptop, texts)
		}
		privacy.Check(ctx, t)
		expected := photos.caseNetwork(append(notes.caseFiles("phone", notesFiles), photos.caseFiles("phone", photosFiles)...),
			"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone",
			"repo_create by phone", "repo_grant by phone",
			// his yes to the move made the NAS an admin of what his phone made (owner decision 1619)
			"repo_admin by nas", "repo_admin by nas",
			// the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is deleted
			"indexer_set by nas")
		expected.community, expected.reached = false, true
		requireVaultAdmins(t, expected.client, nas)
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-7's "or creates a Team". Sam's NAS holds the store of his Community network, with a file of his phone's. A Team's
// settings are kept at our servers, so while the NAS holds his no Team is made, and the app says why. He runs `ur storage
// migrate` at the NAS, which alone can move the store: his settings go over, and his files stay with everything as before
// until he has paid. He makes the Team in the app then, and the files follow. The Team's hosted storage goes on with the
// NAS's own log: his phone and laptop open the file there, the NAS off.
func TestE2eUserHome7TeamMovesUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop, phone := world.Nas, world.Laptop, world.Phone
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		notes, files := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the notes' name"), "notes on the phone", 2, 0)

		// while the NAS holds his settings no Team is made, and nothing of his waits to move
		networkId := server.Id(world.NetworkId())
		world.signInPhone(t)
		makesTeam := func() (made *userDecTeamAnswer, madeId server.Id) {
			t.Helper()
			answer, err := phone.app.Team().CreateTeam(`{"network_name":"sams-team"}`)
			made = userDecTeamAct(t, "make his network a Team", answer, err)
			created := struct {
				NetworkId server.Id `json:"network_id"`
			}{}
			if err := json.Unmarshal([]byte(answer), &created); err != nil {
				t.Fatalf("%s: %v", answer, err)
			}
			return made, created.NetworkId
		}
		if made, _ := makesTeam(); made.Ok || made.Code != model.NetworkPlanSaleRefusalOwnStorage || !strings.Contains(made.Message, "You were not charged.") {
			t.Fatalf("a Team of a network whose NAS holds its settings: %+v", made)
		}
		if model.GetNetworkTeam(ctx, networkId) != nil {
			t.Fatal("the refused Team was made")
		}
		if bar := home3Bar(ctx, t, phone.app); bar.Kind != "none" {
			t.Errorf("nobody moved the store and the phone's bar reads %+v", bar)
		}
		awaitFeatWords(ctx, t, laptop, "can move it. Open URnetwork there and choose Team", "storage", "migrate")

		// his settings go first, from the NAS's terminal
		awaitFeatWords(ctx, t, nas, "For a Team, your storage moves to URnetwork first.", "storage", "migrate")
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}
		if words := moveFeatNativeWhole(ctx, t, nas); !strings.Contains(words, "Your settings and your list of devices are with URnetwork now.") ||
			!strings.Contains(words, "until you've paid for the Team") {
			t.Fatalf("the NAS's move before the Team ended with %q\n%s", words, nas.recentLogs())
		}
		if tip := world.HostedTip(ctx, t); tip == 0 {
			t.Fatal("api holds no log once his settings went over")
		}
		// the settings are a repo as the files are, and the one repo that goes over before the payment
		if moved, held := featHostedRepoIds(ctx, t, world.World); len(moved) != 0 || !slices.Equal(held, []sidecar.Id{featConfigRepoId(ctx, t, networkId)}) {
			t.Fatalf("the hosted store of a Team that nobody paid holds the repos %v and %v as moved, not the settings alone", held, moved)
		}
		settingsByteCount := userHome7HostedByteCount(ctx, t, world)
		for path, text := range files {
			notes.awaitOpen(ctx, t, phone.app, path, text)
		}

		// the Team is made and paid, and the files follow
		if made, madeId := makesTeam(); !made.Ok || madeId != networkId {
			t.Fatalf("Sam makes his network a Team in the app: %+v of %s", made, madeId)
		}
		userVariantCleanup(t, worldInstallTeamData(1024*1024*1024))
		if err := worldGrantTeamTier(ctx, networkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		if run.Chaos {
			// the NAS goes off once a part of them has arrived, and goes on by itself as it is back
			cutOff := cutsOffFeatMove(ctx, t, nas, nas.Terminal(ctx, t, "storage", "migrate"), "a part of the files to arrive", func(ctx context.Context) bool {
				held := userHome7Hosted(ctx, t, world)
				return 1 < held.RepoCount && settingsByteCount < held.StoredByteCount()
			})
			nas.Start(ctx, t)
			run.AddFaults(1)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			if resumed := moveFeatNativeWhole(ctx, t, nas); !strings.Contains(resumed, "done: ") {
				if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != string(sidecar.SidecarMigrationDone) {
					t.Fatalf("the move the NAS was cut off in went on with %q\n%s\nafter %s", resumed, words, cutOff)
				}
			}
		} else if words := moveFeatNativeWhole(ctx, t, nas); !strings.Contains(words, "done: ") {
			t.Fatalf("the files' move once the Team is paid ended with %q\n%s", words, nas.recentLogs())
		}
		if state, words := userHome5NasStatus(ctx, t, nas); state.Migration != string(sidecar.SidecarMigrationDone) {
			t.Fatalf("after its move the NAS shows %+v\n%s", state, words)
		}
		if held := userHome7Hosted(ctx, t, world); held.RepoCount < 2 || held.StoredByteCount() <= settingsByteCount {
			t.Errorf("the Team's hosted storage holds nothing of the moved store: %+v, and the settings alone were %d bytes", held, settingsByteCount)
		}
		reopenHomePhone(ctx, t, world, sidecar.StorageModeHosted)
		awaitHome7Hosted(ctx, t, phone.app)
		stopsHome7Nas(t, closing, nas)
		for path, text := range files {
			notes.shows(ctx, t, closing, "phone", phone.app, path, text)
		}
		notes.awaitExport(ctx, t, laptop, files)
		privacy.Check(ctx, t)
		expected := notes.caseNetwork(notes.caseFiles("phone", files), "indexer_set by nas", "sidecar_admit by nas",
			"sidecar_admit by nas", "repo_create by phone", "repo_grant by phone",
			// his yes to the move made the NAS an admin of what his phone made (owner decision 1619)
			"repo_admin by nas",
			// the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is deleted
			"indexer_set by nas")
		expected.community, expected.reached = false, true
		requireVaultAdmins(t, expected.client, nas)
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Switches the NAS off for the rest of the case. The app that has just opened, or the laptop, may be opening a session with
// it right then, which nobody answers any more.
func stopsHome7Nas(t testing.TB, closing *caseClose, nas *userVariantNative) {
	t.Helper()
	if err := closing.Surprises().Expect("a device was still opening a session with the NAS as it was switched off", sidecartest.CaseSurpriseError,
		`\[tls\]`+caseRedisId+` client c=false `+nas.Binding.ClientId.String()+caseHandshakeUnanswered, 0, 2); err != nil {
		t.Fatal(err)
	}
	nas.Stop()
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
