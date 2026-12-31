//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Moving a store (§11.13.1, §7.9's merge row): what each of a person's devices kept on its own before the network had
// a store moves into that store by the person's own acts, in the app and in `ur` alike.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The number of the wizard's answer that leaves a repo where it is.
var featMoveSkipChoice = regexp.MustCompile(`(?m)^\s+([0-9]+)\) skip: `)

// A repo the wizard says stayed in the store the move left.
var featMoveStayed = regexp.MustCompile(`(?m)^\s+stays on .*$`)

// The number of the wizard's answer that has this device join a repo's admins and move it.
var featMoveTakeChoice = regexp.MustCompile(`(?m)^\s+([0-9]+)\) take: `)

// What `ur record attest` says it filed, its entry first.
var featStatedLine = regexp.MustCompile(`(?m)^stated: reviewed, 1 commits; entry (\S+) of log `)

// How `ur indexer add --store` says that the store another device holds comes over.
const featStoreComes = "moves here by itself"

// What git says on the device that holds the store while the store goes elsewhere, where nothing holds the push.
const featStoreMoving = "storage is moving: push again once ur storage status shows it at its new place"

// What git says of a push that the store took, on a device that could not read it back in time.
const featPushTaken = "committed remotely, local update pending"

// Why a move pauses while the store it goes to still deletes what it gave away before, a while after that move.
const featMoveStillFreeing = "the store still deletes the copy of this repo it gave away earlier"

// How long a device's own store takes to delete what it gave away, 20 s after its move, a restart in between.
const featMoveFreesTimeout = 90 * time.Second

// How long one call of ur may follow a store on its way up to our servers or home.
const featMoveWholeTimeout = 3 * time.Minute

// Which device `ur storage status` says holds the store in use.
var featStoreHolderLine = regexp.MustCompile(`(?m)^holder:\s+(.*)$`)

// Walks an app's one migration as a person does in the wizard: Move, "leave it" at each clash, and its end.
func moveFeatApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string) *sdk.SidecarMigration {
	t.Helper()
	return moveFeatAppNamed(ctx, t, app, device, "")
}

// moveFeatApp, with named answered at a clash of two repos of one name, empty for none expected. Where it is merge, a
// vault, a mailbox and the addresses that meet the store's are merged too.
func moveFeatAppNamed(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string, named sidecar.SidecarMigrationResolution) *sdk.SidecarMigration {
	t.Helper()
	return walkFeatApp(ctx, t, app, device, named, false)
}

// moveFeatAppNamed, where holderAway says that the case took the store's holder away before it, so that the person may
// have to resume the move. In any other case a move that stops for its holder is a fault, and is not resumed.
func walkFeatApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string, named sidecar.SidecarMigrationResolution, holderAway bool) *sdk.SidecarMigration {
	t.Helper()
	own := func(ctx context.Context) *sdk.SidecarMigration {
		t.Helper()
		return ownFeatMove(ctx, t, app, device)
	}
	migration := own(ctx)
	acts := app.Storage().Migrations()
	start := func(what string) {
		if state := userVariantResult(ctx, t, what+" the "+device+"'s move", func(callback sdk.SidecarResultCallback) {
			acts.Start(migration.MigrationId, migration.DestinationId, callback)
		}); state == "pending" || state == "failed" {
			t.Fatalf("the %s's move is %s once started", device, state)
		}
	}
	start("start")
	defer func() {
		if t.Failed() {
			t.Logf("the %s's move reads %+v", device, migration)
			for i := range migration.Repos.Len() {
				t.Logf("  %+v", migration.Repos.Get(i))
			}
			for i := range migration.Clashes.Len() {
				t.Logf("  %+v", migration.Clashes.Get(i))
			}
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, "the "+device+"'s move to end", func(ctx context.Context) (bool, error) {
		migration = own(ctx)
		if migration.State == "failed" {
			t.Fatalf("the %s's move failed: %s", device, migration.Message)
		}
		if migration.State == "paused" && migration.NeedsReview && !migration.Reviewed && !migration.Running {
			// the wizard shows what the move found it will carry, and the person goes on
			start("go on with")
			return false, nil
		}
		if holderAway && migration.State == "paused" && !migration.Running && strings.Contains(migration.Message, sidecar.EvsHolderOfflineCode) {
			// the wizard says that the store's holder is away, and the person resumes the move (DESIGN-UI ST10)
			userVariantResult(ctx, t, "resume the "+device+"'s move", func(callback sdk.SidecarResultCallback) { acts.Resume(migration.MigrationId, callback) })
			return false, nil
		}
		if migration.State != "clash" || migration.Running {
			return migration.State == "done", nil
		}
		for i := range migration.Clashes.Len() {
			clash := migration.Clashes.Get(i)
			if !clash.Open {
				continue
			}
			choice := sidecar.SidecarMigrationSkip
			if clash.Reason == sidecar.SidecarMigrationClashName && named != "" {
				choice = named
			} else if named == sidecar.SidecarMigrationMerge && (clash.Kind == protocol.RepoKind_REPO_KIND_VAULT.String() ||
				clash.Kind == protocol.RepoKind_REPO_KIND_MAILCFG.String() || clash.Kind == protocol.RepoKind_REPO_KIND_MAILBOX.String()) {
				choice = named
			} else if !clash.Detected || clash.Reason != sidecar.SidecarMigrationClashSingleton {
				t.Fatalf("the %s's move met %+v", device, clash)
			}
			userVariantResult(ctx, t, "answer one clash on the "+device+" with "+string(choice), func(callback sdk.SidecarResultCallback) {
				acts.Resolve(clash.ClashId, string(choice), callback)
			})
			break
		}
		return false, nil
	})
	return migration
}

// The one move of its own that app lists. Beside it the app lists another device's, as our servers tell of it, and the
// storage's own move that it followed, which counts as driven from here too (§11.13.1's bar row). Its page shows the one that
// waits for the person first (sidecarMoveShownOf).
func ownFeatMove(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string) *sdk.SidecarMigration {
	t.Helper()
	listed, shown := home4Migrations(ctx, t, app), []*sdk.SidecarMigration{}
	for i := range listed.Len() {
		if listed.Get(i).Driver && !listed.Get(i).HeldElsewhere {
			shown = append(shown, listed.Get(i))
		}
	}
	if len(shown) != 1 {
		for i := range listed.Len() {
			t.Logf("  %+v", listed.Get(i))
		}
		t.Fatalf("of the %d migrations that the %s lists %d are its own", listed.Len(), device, len(shown))
	}
	return shown[0]
}

// Brings what the phone kept of its own into the storage with our servers, on the app's page as a person does. Once our
// servers have the network's store, such a phone is one that comes later: the page asks its person (owner decisions 1339 and
// 1357), and its turn comes once the device before it is through, for which turn stands. Answers the move once it is done.
func bringsFeatApp(ctx context.Context, t testing.TB, world *userVariantWorld, turn func()) *sdk.SidecarMigration {
	t.Helper()
	phone := world.Phone
	// she is on Wi-Fi, which her app reports: a phone that never did waits as on mobile data
	phone.app.Core().SetMetered(false)
	page := phone.app.OpenStorageMoveViewController(userSdkAccountApi(ctx, t, phone.space, phone.root))
	defer page.Close()
	page.Start()
	var snapshot *sdk.SidecarStorageMoveSnapshot
	defer func() {
		if t.Failed() && snapshot != nil {
			t.Logf("the phone's page shows %+v, read as %+v, with the notice %q %q", snapshot.Move, snapshot.Read, snapshot.NoticeId, snapshot.NoticeText)
		}
	}()
	// the page says "this phone" of the one source without a name that is a device's own storage
	ofPhone := func(from *sdk.SidecarStorageMovePlace) bool {
		return from != nil && from.StoreId == sdk.SidecarStorageStoreIsland && from.Name == ""
	}
	reaches := func(what string, stands func(move *sdk.SidecarStorageMove) bool) {
		t.Helper()
		awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, what, func(ctx context.Context) (bool, error) {
			snapshot = page.GetSnapshot()
			move := snapshot.Move
			if snapshot.ActId != sdk.SidecarStorageMoveActNone {
				return false, nil
			}
			if move == nil || !ofPhone(move.From) {
				// the page goes on showing the move that the phone followed until she presses her phone's own
				for i := range snapshot.Moves.Len() {
					if row := snapshot.Moves.Get(i); ofPhone(row.From) {
						page.Choose(row.Key)
						break
					}
				}
				return false, nil
			}
			switch move.StepId {
			case sdk.SidecarStorageMoveStepFailed, sdk.SidecarStorageMoveStepLost, sdk.SidecarStorageMoveStepClash:
				t.Fatalf("the phone's move is at %s: %s %q", move.StepId, move.ErrorId, move.ErrorText)
			case sdk.SidecarStorageMoveStepAsk:
				if move.CanStart {
					if move.To == nil || move.To.StoreId != sdk.SidecarStorageStoreHosted {
						t.Fatalf("the phone asks about a move from %+v to %+v", move.From, move.To)
					}
					page.Press(move.PlanVersion, move.Key, sdk.SidecarStorageActionStart)
				}
				return false, nil
			}
			return stands(move), nil
		})
	}
	reaches("the phone's page to take her yes", func(move *sdk.SidecarStorageMove) bool {
		return move.StepId == sdk.SidecarStorageMoveStepMoving || move.StepId == sdk.SidecarStorageMoveStepAccount
	})
	turn()
	reaches("the phone's storage to be with our servers", func(move *sdk.SidecarStorageMove) bool {
		return move.StepId == sdk.SidecarStorageMoveStepDone
	})
	return ownFeatMove(ctx, t, phone.app, "phone")
}

// Walks `ur storage migrate` on a device to its end, with yes at each question and, at each clash, the first of prefer
// it offers, else "leave it".
func moveFeatNative(ctx context.Context, t testing.TB, native *userVariantNative, prefer ...*regexp.Regexp) string {
	t.Helper()
	return walkFeatCommand(ctx, t, native, "migrate", prefer...)
}

// moveFeatNative of `ur storage` with command, migrate or home.
func walkFeatCommand(ctx context.Context, t testing.TB, native *userVariantNative, command string, prefer ...*regexp.Regexp) string {
	t.Helper()
	terminal := native.Terminal(ctx, t, "storage", command)
	for {
		shown := terminal.screen()[terminal.seen:]
		if strings.Contains(shown, "Try it again from where it stopped?") || strings.Contains(shown, "Try again?") {
			// a person could go on from here, but no move of these tests may fail on its way
			t.Fatalf("the %s's move failed on its way: %q\n%s", native.Name, shown, native.recentLogs())
		}
		switch {
		case strings.HasSuffix(shown, "[y/N] "):
			terminal.seen += len(shown)
			terminal.Answer("yes")
			continue
		case strings.HasSuffix(shown, "or Enter to stop] "):
			terminal.seen += len(shown)
			var choice []string
			for _, offered := range append(slices.Clone(prefer), featMoveSkipChoice) {
				if choice = offered.FindStringSubmatch(shown); choice != nil {
					break
				}
			}
			if choice == nil {
				t.Fatalf("ur storage %s on the %s offers no way to leave a repo where it is: %q", command, native.Name, shown)
			}
			terminal.Answer(choice[1])
			continue
		}
		select {
		case <-terminal.changed:
		case <-terminal.done:
			if words, err := terminal.End(); err != nil && terminal.ctx.Err() != nil {
				logFeatMoveStacks(t, native)
			} else if err != nil && strings.Contains(words, featMoveStillFreeing) {
				return terminal.screen()
			}
			terminal.Finish()
			return terminal.screen()
		}
	}
}

// moveFeatNative of a store that moves whole, which leaves nothing behind: not a repo another device made, nor the
// person's own record.
func moveFeatNativeWhole(ctx context.Context, t testing.TB, native *userVariantNative) string {
	t.Helper()
	words := moveFeatNative(ctx, t, native, featMoveTakeChoice)
	if left := featMoveStayed.FindString(words); left != "" {
		t.Fatalf("the %s's move left a repo behind: %q in\n%s", native.Name, left, words)
	}
	return words
}

// Opens the way up to our servers, which api's setting keeps shut by default.
func opensFeatMoveUp(settings *WorldSettings) {
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  storage_move: {enabled: true}")
}

// Prepares api for attachFeatPlans.
func configureFeatPlans(settings *WorldSettings) {
	configureComputeLedgerWorld(settings, "")
}

// Has api answer which plan a network has. By it ur tells a network whose plan keeps the storage at our servers from one
// that has to buy a Team first, and without an answer it says the second.
func attachFeatPlans(t testing.TB, world *userVariantWorld) {
	t.Helper()
	pricesFeatPlans(t, attachComputeLedgerWorld(t, world.World))
}

// Gives api what it answers the plans' sheet from: the plans' prices, and a catalog version, without which it has no
// price list and answers no sheet at all. The case buys no model, so that the version lists none.
func pricesFeatPlans(t testing.TB, ledger *computeLedgerWorld) {
	t.Helper()
	userVariantCleanup(t, tierInstallPlanPrices())
	db, err := ledger.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	now := ledger.clock.Now()
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(t.Context(), &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli()},
	}); err != nil {
		t.Fatalf("publish the catalog version that the plans' sheet is answered from: %v", err)
	}
}

// Moves the store that native holds up to our servers, as its person does on a plan that keeps it there: nothing offers
// it, `ur storage migrate` says what goes and moves it all on a yes, and ends once all of it is with our servers. The copy
// here is deleted later, by the daemon.
func movesFeatStoreUp(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	awaitFeatWords(ctx, t, native, "Your storage can move to URnetwork.", "storage", "migrate")
	if words := moveFeatNativeWhole(ctx, t, native); !strings.Contains(words, "done: ") {
		t.Fatalf("the %s's store on its way up ended with %q\n%s", native.Name, words, native.recentLog())
	}
}

// Goes on with moving, the `ur storage migrate` on the NAS that moves its store up, until our servers have its log, and
// stops the NAS then. It answers what the terminal showed.
func cutsOffFeatMoveUp(ctx context.Context, t testing.TB, world *userVariantWorld, moving *userVariantTerminal) string {
	t.Helper()
	return cutsOffFeatMove(ctx, t, world.Nas, moving, "the hosted service to take the NAS's log", func(ctx context.Context) bool {
		return 0 < world.HostedTip(ctx, t)
	})
}

// Goes on with moving, a move that native's person began at its terminal, until reached, and stops native then. It
// answers what the terminal showed.
func cutsOffFeatMove(ctx context.Context, t testing.TB, native *userVariantNative, moving *userVariantTerminal, what string, reached func(ctx context.Context) bool) string {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, home4MoveTimeout, what, func(ctx context.Context) (bool, error) {
		// the wizard may ask once more about what it found
		if shown := moving.screen()[moving.seen:]; strings.HasSuffix(shown, "[y/N] ") {
			moving.seen += len(shown)
			moving.Answer("yes")
		}
		return reached(ctx), nil
	})
	native.Stop()
	words, _ := moving.End()
	return words
}

// Brings the storage that our servers keep home to native, as its person does once no plan keeps it there: `ur storage
// home` says what that means and moves it all on a yes. Every repo our servers have a place of has left them then.
func bringsFeatStoreHome(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	awaitFeatWords(ctx, t, native, "Nothing moves until you say yes.", "storage", "home")
	if words := walkFeatCommand(ctx, t, native, "home", featMoveTakeChoice); !strings.Contains(words, "done: your storage is on this computer now") {
		t.Fatalf("the storage's way home to the %s ended with %q\n%s", native.Name, words, native.recentLog())
	}
	if _, others := featHostedRepoIds(ctx, t, native.world.World); 0 < len(others) {
		t.Fatalf("our servers still hold %v of a storage that went home to the %s", others, native.Name)
	}
	usesHome4Store(ctx, t, native, native)
}

// Holds that a plan's end moves nothing by itself: native goes on with the storage at our servers and has no move to go
// on with.
func requireFeatStays(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	if words, err := native.run(ctx, "storage", "migrate"); err != nil || !strings.Contains(words, "no migration waits") {
		t.Fatalf("once the plan has ended the %s has a move of its own: %v, %q", native.Name, err, words)
	}
}

// What the terminal says of a statement the device took and has not sealed into the record yet.
const featStatedWaits = "stated: reviewed, 1 commits; waiting on this device to be sealed"

// The person's statements in their record as native reads it, in its order.
func featStatements(ctx context.Context, native *userVariantNative) ([]sidecar.Id, error) {
	exported, err := native.run(ctx, "record", "export", "--log="+sidecar.RecordLogNameVault)
	if err != nil {
		return nil, err
	}
	stated := []sidecar.Id{}
	for _, raw := range strings.Split(exported, "\n") {
		if !strings.HasPrefix(raw, "{") {
			continue
		}
		line := &userRecLine{}
		if err := json.Unmarshal([]byte(raw), line); err != nil {
			return nil, err
		}
		if line.Kind != sidecar.RecordKindAttestation.String() {
			continue
		}
		data, err := hex.DecodeString(line.Entry)
		if err != nil {
			return nil, err
		}
		entryId, err := sidecar.IdFromBytes(data)
		if err != nil {
			return nil, err
		}
		stated = append(stated, entryId)
	}
	return stated, nil
}

// States on native, as a person at its terminal does, that they reviewed commit, and answers the entry. earlier holds
// the entries of what they stated before. A device that could not seal it at once says that it waits, and the entry is
// the one its record then has beside those.
func stateFeatReview(ctx context.Context, t testing.TB, native *userVariantNative, commit string, earlier ...sidecar.Id) sidecar.Id {
	t.Helper()
	terminal := native.Terminal(ctx, t, "record", "attest", "--statement=reviewed", "--commit="+commit)
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	words := terminal.Finish()
	if stated := featStatedLine.FindStringSubmatch(words); stated != nil {
		return rec5Id(t, stated[1])
	}
	if !strings.Contains(words, featStatedWaits) {
		t.Fatalf("the %s's statement ended with %q", native.Name, words)
	}
	sealed := []sidecar.Id{}
	awaitPassiveVaultT3(t, ctx, "the "+native.Name+" to seal the statement that waits", func(ctx context.Context) (bool, error) {
		stated, err := featStatements(ctx, native)
		sealed = slices.DeleteFunc(stated, func(entryId sidecar.Id) bool { return slices.Contains(earlier, entryId) })
		return err == nil && 0 < len(sealed), nil
	})
	if len(sealed) != 1 {
		t.Fatalf("one statement on the %s is %d entries of the record", native.Name, len(sealed))
	}
	return sealed[0]
}

// Waits until the person's record on each device holds every statement.
func awaitFeatStated(ctx context.Context, t testing.TB, natives []*userVariantNative, stated []sidecar.Id) {
	t.Helper()
	for _, native := range natives {
		func() {
			reading, read := context.WithTimeout(ctx, 30*time.Second)
			defer read()
			// the last ask, and what the one before it was answered
			var asked time.Time
			var answered error
			askCount := 0
			if err := s5Wait(reading, func() error {
				asked = time.Now()
				askCount += 1
				held, err := featStatements(reading, native)
				if at := slices.IndexFunc(stated, func(entryId sidecar.Id) bool { return !slices.Contains(held, entryId) }); err == nil && 0 <= at {
					err = fmt.Errorf("statement %d of %d is not among the %d it reads", at+1, len(stated), len(held))
				}
				if reading.Err() == nil {
					answered = err
				}
				return err
			}); err != nil {
				waited := time.Since(asked).Round(time.Millisecond)
				for _, device := range natives {
					t.Logf("the %s's daemon:\n%s", device.Name, device.recentLog())
				}
				logFeatStacks(t, native, "recordWriter", "RecordExport", "RecordReader", "RecordEvsStreams", "evsQueue", "storageRemoteTransport")
				t.Fatalf("the %s doesn't read the person's statements in their record: %v; its ask %d took %s, and the one before was answered %v",
					native.Name, err, askCount, waited, answered)
			}
		}()
	}
}

// Ends a daemon whose move did not end in time, and logs what the move's own goroutines waited for.
func logFeatMoveStacks(t testing.TB, native *userVariantNative) {
	t.Helper()
	// the run, the job around it, which may wait once the run has ended, and the calls that ask after either
	logFeatStacks(t, native,
		"storageMigrationRun", "StorageMigrationJobs", "StorageMigrationEngine", "StorageChanged", "reconcile", "daemonStorage", "takeQueueLeft", "evsservice")
}

// Ends native's daemon and logs what each goroutine waited for whose stack holds one of names.
func logFeatStacks(t testing.TB, native *userVariantNative, names ...string) {
	t.Helper()
	if err := native.s5NativeUr.process.Signal(syscall.SIGQUIT); err != nil {
		t.Logf("the %s's daemon has ended: %v", native.Name, err)
	}
	select {
	case <-native.s5NativeUr.done:
	case <-time.After(10 * time.Second):
	}
	kept, _ := os.ReadFile(native.profile.log)
	for _, stack := range strings.Split(string(kept), "\n\n") {
		if strings.HasPrefix(stack, "goroutine ") && slices.ContainsFunc(names, func(name string) bool { return strings.Contains(stack, name) }) {
			t.Logf("%s", stack)
		}
	}
}

// Whether a move freed repoId at its source with every byte of it moved.
func featMoved(migration *sdk.SidecarMigration, repoId *sdk.Id) bool {
	for i := range migration.Repos.Len() {
		if repo := migration.Repos.Get(i); repo.RepoId != nil && repo.RepoId.String() == repoId.String() {
			return repo.Finished && repo.Step == string(sidecar.SidecarMigrationStepFreed) && 0 < migration.MovedByteCount
		}
	}
	return false
}

// Admits a phone to a network whose store moved up and opens path in its app, whose reading the shared close goes by.
func closeFeatPhone(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, closing *caseClose, repoId *sdk.Id, path string, text string) *sidecar.Sidecar {
	t.Helper()
	phone := world.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, phone)
	approving, _ := world.previewAdmission(ctx, t, phone.app.Core().Identity().SidecarId.String())
	approving.Answer("yes")
	approving.Finish()
	awaitHome7Hosted(ctx, t, phone.app)
	defer func() {
		if t.Failed() {
			// the phone reads nothing before a device that has the network's key gives it on
			t.Logf("the key's flows on her other devices:\n%s\n%s\n%s", world.Laptop.recentLogs(), deviceStacks(t, world.Nas, "/gkm_"), deviceStacks(t, world.Laptop, "/gkm_"))
		}
	}()
	(&home3Store{world: world, run: run, laptop: world.Laptop, repoId: repoId}).shows(ctx, t, closing, "phone", phone.app, path, text)
	return phone.app.Core()
}

// Waits until the phone, which has just been let in, reads each of files by its own hand: it asks for a repo's key as
// it first opens it, and a device that has the key answers.
func awaitFeatPhoneReads(ctx context.Context, t testing.TB, files []*caseRepoFile) {
	t.Helper()
	for _, file := range files {
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to read "+file.path, func(ctx context.Context) (bool, error) {
			_, err := file.repo.History(ctx, &sidecar.EvsReadArgs{Path: file.path, Fresh: true})
			if errors.Is(err, sidecar.ErrGkmKeyMissing) {
				return false, nil
			}
			return err == nil, err
		})
	}
}

// The network of a case whose store ended hosted, by the phone's own reading of it. Its devices reached the NAS's store over
// their sockets before it moved.
func featHostedNetwork(world *userVariantWorld, core *sidecar.Sidecar, files []*caseRepoFile, statements ...string) *caseNetwork {
	return &caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), reached: true, files: files, statements: statements,
		deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", world.Laptop.Binding.SidecarId: "laptop", core.Identity().SidecarId: "phone"},
	}
}

// Joins native, which keeps one repo of its own, to the NAS's store. `ur storage join` says beside the number that the repo
// comes along, and the one yes brings it: nothing of the device's own waits after it (DESIGN 11.13.1, owner decision 1593).
// It answers what the join showed.
func bringsFeatNative(ctx context.Context, t testing.TB, world *userVariantWorld, native *userVariantNative) string {
	t.Helper()
	shown := world.JoinNative(ctx, t, native)
	if !strings.Contains(shown, "Comes along: 1 repository, ") || !strings.Contains(shown, "Everything is in your network's storage.") {
		t.Fatalf("the %s's join does not bring its repo along: %q\n%s", native.Name, shown, native.recentLog())
	}
	if words, err := native.run(ctx, "storage", "status"); err != nil || strings.Contains(words, "the newest pending") || strings.Contains(words, "waits to move") {
		t.Errorf("the %s's storage status after its join reads %q, %v", native.Name, words, err)
	}
	return shown
}

// HOME-3's "each show the bar and move over". Sam's laptop and phone each kept a repo before her NAS held the network's
// store. The laptop's comes along as she joins it in a terminal, and she moves the phone's in the app. Each ends in the
// NAS's store under its own id with its history, the grant she had made comes with the phone's repo, both devices go on
// working in both repos there, and neither device's own storage serves its repo any more. The laptop's repo keeps a
// recording in Git LFS, which comes over whole though the NAS's store takes no large file of its own yet: the phone and a
// new clone both read it from there.
func TestE2eUserHome3IslandsMoveIn(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	closing := newCaseClose(t, "HOME-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, app := world.Laptop, world.Phone.app
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: laptop}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone := journey.clone(ctx, t, laptop)
		laptopText := privacy.Capture.CanaryText("the laptop's file") + "\n"
		clone.commit(ctx, t, "notes.txt", laptopText, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		take := strings.Repeat(privacy.Capture.CanaryText("the laptop's recording")+"\n", 8*1024)
		clone.run(ctx, t, "lfs", "install", "--local")
		clone.run(ctx, t, "lfs", "track", "*.raw")
		if err := os.WriteFile(filepath.Join(clone.dir, "take.raw"), []byte(take), 0o600); err != nil {
			t.Fatal(err)
		}
		clone.run(ctx, t, "add", "--", ".gitattributes", "take.raw")
		clone.run(ctx, t, "commit", "--quiet", "-m", "Add a recording")
		// a store takes large files once this device has heard that format 2 is on
		userRecoveryWait(ctx, t, "the laptop's first push of a large file", func() (bool, error) {
			output, err := clone.try(ctx, "push", "origin", "HEAD:refs/heads/main")
			if err != nil {
				err = fmt.Errorf("%w\n%s", err, output)
			}
			return err == nil, err
		})
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, phoneRepoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: phoneRepoId}
		first := privacy.Capture.CanaryText("the phone's first note") + "\n"
		store.save(ctx, t, "note.txt", first)
		second := privacy.Capture.CanaryText("the phone's second note") + "\n"
		store.save(ctx, t, "note.txt", second)
		if bar := home3Bar(ctx, t, app); bar.Kind != "none" {
			t.Errorf("a phone with no store indexer shows the bar %+v", bar)
		}

		designateHome3Nas(ctx, t, world)
		bringsFeatNative(ctx, t, world, laptop)
		joinHome3Phone(ctx, t, world)
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
		bar := awaitHome3Waiting(ctx, t, app, "phone")
		if migrations := home4Migrations(ctx, t, app); migrations.Len() != 1 || migrations.Get(0).State != "pending" || !home3Waits(migrations.Get(0), phoneRepoId) ||
			bar.RepoCount != int64(migrations.Get(0).Repos.Len()) || bar.ByteCount != migrations.Get(0).ByteCount {
			t.Errorf("the phone lists %d migrations under the bar %+v", migrations.Len(), bar)
		}

		// the phone's, in the app
		if migration := moveFeatApp(ctx, t, app, "phone"); !featMoved(migration, phoneRepoId) {
			t.Errorf("the phone's move ended as %+v", migration)
		}
		store.awaitOpen(ctx, t, app, "note.txt", second)
		if file := store.awaitRead(ctx, t, laptop, "note.txt", second); file.Version != 2 {
			t.Errorf("the phone's note moved at version %d", file.Version)
		}

		// the laptop goes on in what came along, its daemon started again first where the seed says so
		if run.Chaos {
			laptop.Stop()
			laptop.Start(ctx, t)
			run.AddFaults(1)
		}
		clone.commit(ctx, t, "notes.txt", laptopText+"and more\n", "Go on in the NAS's store")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		fresh := journey.clone(ctx, t, laptop)
		if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("a new clone from the NAS's store is at %s, not %s", have, want)
		}
		fresh.run(ctx, t, "lfs", "install", "--local")
		fresh.run(ctx, t, "lfs", "pull")
		if body, err := os.ReadFile(filepath.Join(fresh.dir, "take.raw")); err != nil || string(body) != take {
			t.Errorf("a new clone's recording is %d bytes, not the %d of the laptop's: %v", len(body), len(take), err)
		}

		// both go on where the NAS holds them
		third := privacy.Capture.CanaryText("the phone's third note") + "\n"
		store.save(ctx, t, "note.txt", third)
		store.awaitRead(ctx, t, laptop, "note.txt", third)
		store.shows(ctx, t, closing, "phone", app, "note.txt", third)
		state := app.Core().ConfigFollower().Client().VerifiedState()
		for device, repoId := range map[string]*sdk.Id{"phone": phoneRepoId, "laptop": journey.repoId} {
			if state.Repo(sidecar.Id(repoId.Bytes())) == nil {
				t.Errorf("the network's store does not name the %s's repo", device)
			}
		}
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		core := store.core()
		// the phone never had the recording, so it reads the NAS's copy
		var held bytes.Buffer
		if _, err := core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{
			RefName: sidecar.EvsLfsRefName, Path: sidecar.EvsLfsPath(sidecar.EvsLfsOid(sha256.Sum256([]byte(take)))),
		}, &held); err != nil || held.String() != take {
			t.Errorf("the phone reads %d bytes of the laptop's recording, not %d: %v", held.Len(), len(take), err)
		}
		closing.expect(store.caseNetwork([]*caseRepoFile{
			{repo: core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes())), path: "notes.txt", versions: featVersions("laptop", laptopText, laptopText+"and more\n")},
			{repo: core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes())), path: "take.raw", versions: featVersions("laptop", take)},
			{repo: core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())), path: "note.txt", versions: featVersions("phone", first, second, third)},
		}, "indexer_set by nas", "sidecar_admit by nas", "repo_create by laptop", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone"))
		closing.finish(ctx, t)
		store.removePhone(ctx, t, closing, "note.txt", third)
		run.Complete()
	})
}

// Sam takes out the phone that moved the notes in, which she still has. The laptop says yes to its removal, which names
// nothing that would be lost, signs for what the phone moved in and turns the key that the phone turned last; a name the
// laptop gives the NAS then lands a base past all of it. The desktop she buys next starts there, takes no removed
// device's word, and reads the notes whole.
func (self *home3Store) removePhone(ctx context.Context, t testing.TB, closing *caseClose, path string, text string) {
	t.Helper()
	phoneId := self.core().Identity().SidecarId.String()
	revoking := self.laptop.Terminal(ctx, t, "devices", "revoke", phoneId)
	revoking.AnswerOrdinaryRemoval()
	if plan := revoking.Await("Revoke it? [y/N] "); strings.Contains(plan, "loses ") {
		t.Errorf("the laptop can sign for what the phone moved in, and its plan says %q", plan)
	}
	revoking.Answer("yes")
	if words := revoking.Finish(); !strings.Contains(words, "device "+phoneId+" revoked at entry ") {
		t.Fatalf("the laptop answers Sam's yes with %q", words)
	}
	expectUserHome10Unanswered(t, closing, self.core().Identity().ClientId, map[string]sidecar.Id{
		"the NAS": self.world.Nas.Binding.ClientId, "the laptop": self.laptop.Binding.ClientId,
	})
	naming := self.laptop.Terminal(ctx, t, "devices", "name", self.world.Nas.Binding.SidecarId.String(), "attic")
	naming.Await("[y/N] ")
	naming.Answer("yes")
	if words := naming.Finish(); !strings.Contains(words, " is attic now") {
		t.Fatalf("the laptop names the NAS with %q", words)
	}
	desktop := self.world.AddNative(ctx, t, "desktop")
	self.awaitRead(ctx, t, desktop, path, text)
	self.laptop.Stop()
	self.laptop.Start(ctx, t)
	self.awaitRead(ctx, t, self.laptop, path, text)
}

// HOME-7's "the NAS's store moves up". Sam's NAS holds the network's store and a repo with its history, and her laptop
// uses that store. She starts a compute plan: nothing moves until she runs `ur storage migrate` on the NAS, which hands
// the store's own log to the hosted service whole. The repo is there with its history, the NAS and a new clone go on in
// it, and the laptop follows without a word from her and makes a repo of its own in the same network.
func TestE2eUserHome7HeldStoreMovesUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = false
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, privacy.Capture.CanaryText("the NAS's repo name"))
		clone := journey.clone(ctx, t, nas)
		text := privacy.Capture.CanaryText("the NAS's file") + "\n"
		clone.commit(ctx, t, "notes.txt", text, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")

		// the plan starts, each device hears of it as it starts, and the store stays where it is
		if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		clone.commit(ctx, t, "notes.txt", text+"and more\n", "Go on at home")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}

		// she moves it
		movesFeatStoreUp(ctx, t, nas)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		moved := world.HostedTip(ctx, t)
		if moved == 0 {
			t.Fatal("api holds no log after the store's move")
		}
		if held := userHome7HostedByteCount(ctx, t, world); held == 0 {
			t.Error("the hosted store holds nothing of the moved store")
		}
		if run.Chaos {
			nas.Stop()
			nas.Start(ctx, t)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			run.AddFaults(1)
		}
		clone.commit(ctx, t, "notes.txt", text+"and more\nand more\n", "Go on in the hosted store")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		fresh := journey.clone(ctx, t, nas)
		if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("a new clone from the hosted store is at %s, not %s", have, want)
		}
		if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
			t.Errorf("a new clone from the hosted store holds %s commits, not %s", have, want)
		}

		// the laptop follows by itself
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
		own := &userStore1Journey{world: world, run: run, git: git, tools: journey.tools, author: "Sam", holder: nas}
		own.repoId = own.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		first := own.clone(ctx, t, laptop)
		list := privacy.Capture.CanaryText("the laptop's file") + "\n"
		first.commit(ctx, t, "list.txt", list, "Start a list")
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		if tip := world.HostedTip(ctx, t); tip <= moved {
			t.Errorf("the laptop's repo left api's log at %d", tip)
		}

		// each goes on after a restart, and the laptop also with nothing kept of the log it had read at home
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			if native == laptop {
				forgetFeatLog(t, native)
			}
			native.Start(ctx, t)
			startCtx, cancel := context.WithTimeout(ctx, home3Redial)
			awaitFeatStanding(startCtx, t, native, sidecar.StorageModeHosted)
			cancel()
			awaitFeatFollowed(ctx, t, journey, native, clone.head(ctx, t))
		}
		// her phone joins the hosted store last, and its app opens what the NAS wrote at home and since
		core := closeFeatPhone(ctx, t, world, run, closing, journey.repoId, "notes.txt", text+"and more\nand more\n")
		privacy.Check(ctx, t)
		files := []*caseRepoFile{
			{repo: core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes())), path: "notes.txt", versions: featVersions("nas", text, text+"and more\n", text+"and more\nand more\n")},
			{repo: core.EvsClient().Repo(sidecar.Id(own.repoId.Bytes())), path: "list.txt", versions: featVersions("laptop", list)},
		}
		awaitFeatPhoneReads(ctx, t, files)
		closing.expect(featHostedNetwork(world, core, files, "indexer_set by nas", "sidecar_admit by nas", "repo_create by nas",
			// the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is deleted
			"indexer_set by nas", "repo_create by laptop", "sidecar_admit by nas"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-7's "Move the NAS store, then the phone's island". Sam's NAS holds the network's store, and her laptop and phone
// each keep a repo of their own. On her compute plan the NAS's store moves up first and its log is the hosted one. That
// needs every device that the network has in the log (DESIGN 20.5), and `ur storage migrate` on the NAS says so: the laptop
// and the phone join the NAS's store, each once she compared the number the NAS shows for it. The laptop's repo comes along
// with its join and goes up with the store. The phone follows the store up, and only then does what it kept move: our servers
// take another storage's repo from a device that the network's log names, by that device's own yes (owner decisions 1339,
// 1347 and 1357). It comes under its own id with its history and the grant she had made. Until she moves it, it opens where it
// was, and afterwards all three go on in the hosted store.
func TestE2eUserHome7IslandsFollowTheNasUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
				// an app asks for its plan every 15 minutes, and the case for it as the plan starts
				settings.Storage.Device.LimitsRefreshInterval = time.Second
			})
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, app := world.Laptop, world.Phone.app
		tools := userStore1Tools(t, world.binary)
		gitFiles := map[string]*caseRepoFile{}
		journeyOn := func(native *userVariantNative) (*userStore1Journey, *userStore1Clone, func(line string)) {
			t.Helper()
			journey := &userStore1Journey{world: world, run: run, git: git, tools: tools, author: "Sam", holder: native}
			journey.repoId = journey.makeRepo(ctx, t, native, privacy.Capture.CanaryText("the "+native.Name+"'s repo name"))
			clone, text, file := journey.clone(ctx, t, native), "", &caseRepoFile{path: "notes.txt"}
			gitFiles[native.Name] = file
			write := func(line string) {
				t.Helper()
				text += privacy.Capture.CanaryText(line+" on the "+native.Name) + "\n"
				file.versions = append(file.versions, featVersions(native.Name, text)...)
				clone.commit(ctx, t, "notes.txt", text, line)
				clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			}
			write("Start the notes")
			return journey, clone, write
		}
		kept, keptClone, writeKept := journeyOn(laptop)
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, phoneRepoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		notes := &home3Store{world: world, run: run, laptop: laptop, repoId: phoneRepoId}
		first := privacy.Capture.CanaryText("the phone's first note") + "\n"
		notes.save(ctx, t, "note.txt", first)
		second := privacy.Capture.CanaryText("the phone's second note") + "\n"
		notes.save(ctx, t, "note.txt", second)
		world.OpenNas(ctx, t)
		nas := world.Nas
		own, _, writeNas := journeyOn(nas)

		// the plan starts, and each device keeps its storage where it is until a person moves it
		if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		restart := func(native *userVariantNative, mode sidecar.StorageMode) {
			t.Helper()
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, mode)
		}
		restart(nas, sidecar.StorageModeNetwork)
		restart(laptop, sidecar.StorageModeIsland)
		if mode := app.Core().StorageMode(); mode != sidecar.StorageModeIsland {
			t.Fatalf("the plan alone keeps the phone's files on %s", mode)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}

		// a device that the log doesn't know keeps the store from moving up: she lets both in first, and what the phone kept waits
		awaitFeatWords(ctx, t, nas, "Let the device that holds it into your network first, or remove it.", "storage", "migrate")
		bringsFeatNative(ctx, t, world, laptop)
		writeKept("Go on at home")
		joinHome3Phone(ctx, t, world)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d as the devices joined the NAS", tip)
		}

		// the NAS's store moves up, and the others follow it
		movesFeatStoreUp(ctx, t, nas)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		moved := world.HostedTip(ctx, t)
		if moved == 0 {
			t.Fatal("api holds no log after the NAS's move")
		}
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if err := s5Wait(ctx, func() error {
			if mode := app.Core().StorageMode(); mode != sidecar.StorageModeHosted {
				return fmt.Errorf("the phone keeps new content on %s once the NAS's store moved up", mode)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// what the phone kept opens where it was until she moves it (DESIGN 11.13.1). The case tells a phone that can't open it
		// and goes on, so that its move is looked at too
		openCtx, cancelOpen := context.WithTimeout(ctx, home3Redial)
		if err := s5Wait(openCtx, func() error {
			if file := notes.open(openCtx, t, app, "note.txt"); !file.Ok || string(file.Data) != second {
				return fmt.Errorf("the app shows it as ok %t, %q, %s %s", file.Ok, file.Data, file.Code, file.Message)
			}
			return nil
		}); err != nil {
			t.Errorf("what the phone kept doesn't open before its move: %v", err)
		}
		cancelOpen()

		// the laptop goes on in the hosted store, its daemon started again before that where the seed says so
		if run.Chaos {
			laptop.Stop()
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			run.AddFaults(1)
		}
		writeKept("Go on in the hosted store")
		fresh := kept.clone(ctx, t, laptop)
		if have, want := fresh.head(ctx, t), keptClone.head(ctx, t); have != want {
			t.Errorf("a new clone of the laptop's repo from the hosted store is at %s, not %s", have, want)
		}
		if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), keptClone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
			t.Errorf("a new clone of the laptop's repo holds %s commits, not %s", have, want)
		}

		// the phone does in its app. Its turn comes as the NAS has deleted the last of what it gave away
		if migration := bringsFeatApp(ctx, t, world, func() {
			t.Helper()
			freesFeatStoreLeft(ctx, t, nas)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		}); !featMoved(migration, phoneRepoId) {
			t.Errorf("the phone's move ended as %+v", migration)
		}
		notes.awaitOpen(ctx, t, app, "note.txt", second)
		if file := notes.awaitRead(ctx, t, laptop, "note.txt", second); file.Version != 2 {
			t.Errorf("the phone's note moved at version %d", file.Version)
		}
		third := privacy.Capture.CanaryText("the phone's third note") + "\n"
		notes.save(ctx, t, "note.txt", third)
		notes.awaitRead(ctx, t, laptop, "note.txt", third)
		notes.shows(ctx, t, closing, "phone", app, "note.txt", third)

		// one log names all three repos, and the NAS goes on in its own
		writeNas("Go on in the hosted store")
		state := app.Core().ConfigFollower().Client().VerifiedState()
		for device, repoId := range map[string]*sdk.Id{"phone": phoneRepoId, "laptop": kept.repoId} {
			if state.Repo(sidecar.Id(repoId.Bytes())) == nil {
				t.Errorf("the hosted log does not name the %s's repo", device)
			}
		}
		if tip := world.HostedTip(ctx, t); tip <= moved {
			t.Errorf("the islands' moves left api's log at %d", tip)
		}
		privacy.Check(ctx, t)
		core := app.Core()
		gitFiles["laptop"].repo, gitFiles["nas"].repo = core.EvsClient().Repo(sidecar.Id(kept.repoId.Bytes())), core.EvsClient().Repo(sidecar.Id(own.repoId.Bytes()))
		closing.expect(featHostedNetwork(world, core, []*caseRepoFile{
			gitFiles["laptop"], gitFiles["nas"],
			{repo: core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())), path: "note.txt", versions: featVersions("phone", first, second, third)},
		}, "indexer_set by nas", "repo_create by nas", "sidecar_admit by nas", "repo_create by laptop", "sidecar_admit by nas",
			// her yes makes the NAS an admin of the repo that the laptop brought (owner decision 1619). Then the log says that the
			// storage comes from the NAS, by her yes from the phone too, and that nothing comes from the NAS any more once the
			// copy there is deleted. What the phone brought opens under its own word, and then it is through
			"repo_admin by nas", "indexer_set by nas", "indexer_set by phone", "indexer_set by nas", "repo_create by phone", "repo_grant by phone",
			"indexer_set by phone", "indexer_set by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Removes what a stopped native keeps of the network's log for whichever store, so its next start reads the whole log
// again from the store it uses, held to its anchor alone.
func forgetFeatLog(t testing.TB, native *userVariantNative) {
	t.Helper()
	kept := []string{}
	if err := filepath.WalkDir(native.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		if name := entry.Name(); name == "authlog" || strings.HasPrefix(name, "authlog-") {
			kept = append(kept, path)
			return fs.SkipDir
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(kept) == 0 {
		t.Fatalf("the %s keeps no log of its network under its own folder", native.Name)
	}
	for _, path := range kept {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

// Waits until `ur command` on native, which has no terminal to ask on and so changes nothing, says words. A failure tells
// what it said last and the daemon's own lines.
func awaitFeatWords(ctx context.Context, t testing.TB, native *userVariantNative, words string, command ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, home3Redial)
	defer cancel()
	said := ""
	if err := s5Wait(ctx, func() error {
		// it ends with an error, since nobody answers
		if shown, _ := native.run(ctx, command...); shown != "" {
			said = shown
		}
		if !strings.Contains(said, words) {
			return errors.New("it says something else")
		}
		return nil
	}); err != nil {
		t.Fatalf("ur %s on the %s does not say %q: %v; it last said %q\n%s", strings.Join(command, " "), native.Name, words, err, said, native.recentLogs())
	}
}

// Waits until the device's storage status reads offer, the move it proposes by itself. A failure tells the status it last
// printed and its daemon's own lines, which say what the proposal waits for.
func awaitFeatOffer(ctx context.Context, t testing.TB, native *userVariantNative, what string, offer string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, home3Redial)
	defer cancel()
	said := ""
	if err := s5Wait(ctx, func() error {
		words, err := native.run(ctx, "storage", "status")
		if words != "" {
			said = words
		}
		if err != nil {
			return err
		}
		if !strings.Contains(words, offer) {
			return errors.New("no move is offered")
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s does not offer %s: %v; its status last read %q\n%s", native.Name, what, err, said, native.recentLogs())
	}
}

// Waits until the network's store has moved to native, which its person named the store indexer and which takes the store
// once in a case. Their word in the network's log is all the permission the move needs, so native takes the storage by
// itself and nobody starts it (DESIGN 7.9's home row). Nothing stays behind, and native has no move left to go on with.
func awaitFeatStoreTaken(ctx context.Context, t testing.TB, native *userVariantNative, what string) {
	t.Helper()
	awaitFeatMoveEnds(ctx, t, native, what, sidecar.SidecarMigrationStoreMoved)
}

// Waits until the one move that native makes for reason has ended by itself, with nothing left behind and no other left to
// go on with.
func awaitFeatMoveEnds(ctx context.Context, t testing.TB, native *userVariantNative, what string, reason sidecar.SidecarMigrationReason) {
	t.Helper()
	awaitFeatMoveOfEnds(ctx, t, native, what, func(migration *sidecar.DaemonStorageMigration) bool {
		return migration.Reason == string(reason)
	})
}

// awaitFeatMoveEnds for the move that isIt names.
func awaitFeatMoveOfEnds(ctx context.Context, t testing.TB, native *userVariantNative, what string, isIt func(migration *sidecar.DaemonStorageMigration) bool) {
	t.Helper()
	stands := "not begun"
	defer func() {
		if t.Failed() {
			t.Logf("%s was %s\n%s", what, stands, native.recentLogs())
		}
	}()
	var taken *sidecar.DaemonStorageMigration
	awaitPassiveVaultEveryT3(t, ctx, home3Redial+featMoveFreesTimeout, 250*time.Millisecond, what, func(ctx context.Context) (bool, error) {
		migrations, err := readHome4Migrations(ctx, native)
		if err != nil {
			// its daemon builds its clients again as the store changes places
			stands = err.Error()
			return false, nil
		}
		for _, migration := range migrations {
			if isIt(migration) {
				taken = migration
				stands = fmt.Sprintf("%s, %q, %q", migration.State, migration.Error, migration.JobError)
			}
		}
		return taken != nil && taken.State == string(sidecar.SidecarMigrationDone), nil
	})
	for _, repo := range taken.Repos {
		if repo.Step == string(sidecar.SidecarMigrationStepSkipped) {
			t.Fatalf("%s left a repo behind: %+v", what, repo)
		}
	}
	if open, err := readHome4Moves(ctx, native); err != nil || len(open) != 0 {
		t.Fatalf("after %s the %s still has a move %q, %v", what, native.Name, open, err)
	}
}

// How many objects native's stores hold of the repo that repoKey names (sidecar.EvsKeyId), or of any repo for "*", as its
// disk has them. One deleted while it is listed is gone.
func featHeldObjectCount(t testing.TB, native *userVariantNative, repoKey string) int {
	t.Helper()
	held := 0
	for _, family := range []string{"slot", "head", "log", "seg"} {
		repos, err := filepath.Glob(filepath.Join(native.dir, "ur", "s5", "store", "*", family, repoKey))
		if err != nil {
			t.Fatal(err)
		}
		for _, repo := range repos {
			if err := filepath.WalkDir(repo, func(_ string, entry fs.DirEntry, err error) error {
				if err == nil && entry.Type().IsRegular() {
					held += 1
				}
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return held
}

// Waits until native's daemon has deleted what its store held of the repos it gave away, all of them by now, which it does
// by itself soon after each one's move (DESIGN 11.12's shred, steps 2 to 5).
func awaitFeatStoreEmptied(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, home3Redial+featMoveFreesTimeout)
	defer cancel()
	if err := s5WaitEvery(ctx, time.Second, func() error {
		if held := featHeldObjectCount(t, native, "*"); held != 0 {
			return fmt.Errorf("the %s still holds %d objects of the storage it gave away", native.Name, held)
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, native.recentLogs())
	}
}

// Waits for the daemon's own deletes of the copies that native gave away, then has its store make the last pass over them,
// which its daemon does ten minutes after the first at the earliest, over the files of the stopped daemon and by a clock of
// its own: a case of ten minutes can't wait for it. By then that pass finds a mark of each repo and nothing else. No repo
// comes back into a store before it, and the move that brings it waits (DESIGN 11.13.1's again row), which sidecartest's
// TestStorageWholeMoveComesBackIntoItsTombstone holds. That a device makes the last pass too, and then leaves the emptied
// store, is held by cli's TestAPhonesStorageMovesWholeWithAKillAtEveryBarrier, over the same engine on a clock it steps.
func freesFeatStoreLeft(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	awaitFeatStoreEmptied(ctx, t, native)
	native.Stop()
	directory := filepath.Join(native.dir, "ur", "s5", "store")
	disk, err := sidecar.NewStorageOsFs(directory)
	if err != nil {
		t.Fatal(err)
	}
	stores, err := filepath.Glob(filepath.Join(directory, "*", strings.TrimSuffix(sidecar.EvsRepoObjectKeyPrefix, "/")))
	if err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(time.Now())
	freed := 0
	for _, store := range stores {
		func() {
			backend, err := sidecar.OpenStorageBackend(disk, filepath.Base(filepath.Dir(store)), clock, nil)
			if err != nil {
				t.Fatalf("open the store of the %s: %v", native.Name, err)
			}
			defer func() {
				if err := backend.Close(); err != nil {
					t.Error(err)
				}
			}()
			host := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil).ServiceHost()
			host.Blobs = backend.BlobStore()
			cluster, err := host.Blobs.FirstCluster()
			if err != nil {
				t.Fatal(err)
			}
			deps := &evsservice.EvsShredDeps{
				ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
					return gkmservice.ShredGroup(ctx, host, cluster, repoId, final, nil)
				},
			}
			for after := ""; ; {
				repos, truncated, err := cluster.List(ctx, sidecar.EvsRepoObjectKeyPrefix, after, 1000)
				if err != nil {
					t.Fatal(err)
				}
				for _, repo := range repos {
					after = repo.Key
					idBytes, err := hex.DecodeString(strings.TrimPrefix(repo.Key, sidecar.EvsRepoObjectKeyPrefix))
					if err != nil {
						t.Fatal(err)
					}
					repoId, err := sidecar.IdFromBytes(idBytes)
					if err != nil {
						t.Fatal(err)
					}
					object, _, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
					if err != nil {
						t.Fatal(err)
					}
					if object.GetState() != protocol.EvsRepoState_EVS_REPO_MOVED {
						continue
					}
					switch object.GetMovedFrees() {
					case protocol.EvsMovedFrees_EVS_MOVED_FREES_DONE:
						freed += 1
						continue
					case protocol.EvsMovedFrees_EVS_MOVED_FREES_UNSPECIFIED:
						t.Fatalf("the %s's daemon began no deletes of repo %s, which it gave away", native.Name, repoId)
					}
					migrationId, err := sidecar.IdFromBytes(object.GetMigrationId())
					if err != nil {
						t.Fatal(err)
					}
					// No further than step 1 of the deletes asks for (DESIGN 11.12's shred): a store takes a repo back at once
					// where its deletes ended a while ago, as they have after those ten minutes, and one dated ahead has not
					clock.AdvanceTo(time.UnixMilli(object.GetStateMs()).Add(20 * time.Second))
					if outcome, err := evsservice.RunShred(ctx, host, deps, evsservice.EvsShredArgs(repoId, migrationId, true)); err != nil || outcome != evsservice.EvsShredFreed {
						t.Fatalf("the %s's deletes of a copy that it gave away: outcome %d: %v", native.Name, outcome, err)
					}
					freed += 1
				}
				if !truncated {
					return
				}
			}
		}()
	}
	if freed == 0 {
		t.Fatalf("the %s gave no repo away", native.Name)
	}
	native.Start(ctx, t)
}

// Holds that each of natives is an admin of the vault of the person whose device it is, as client's log has it. A device
// makes itself one once it has the vault's key, whichever device made the vault (DESIGN 11.12), so the row's place in the log
// is nobody's to say.
func requireVaultAdmins(t testing.TB, client *sidecar.ConfigClient, natives ...*userVariantNative) {
	t.Helper()
	for _, native := range natives {
		requireVaultAdmin(t, client, native.Name, native.Binding.SidecarId)
	}
}

// requireVaultAdmins of the one device sidecarId, which the case calls name.
func requireVaultAdmin(t testing.TB, client *sidecar.ConfigClient, name string, sidecarId sidecar.Id) {
	t.Helper()
	state := client.State()
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(acl.RepoIds(), func(repoId sidecar.Id) bool {
		repo := state.Repo(repoId)
		return repo.GetKind() == protocol.RepoKind_REPO_KIND_VAULT && slices.ContainsFunc(repo.GetAdmins(), func(admin *protocol.AclRepoAdminRow) bool {
			return bytes.Equal(admin.GetSidecarId(), sidecarId.Bytes()) && sidecar.AclRepoAdminStands(admin)
		})
	}) {
		t.Errorf("the %s is no admin of its person's vault", name)
	}
}

// Waits until the device stands after its restart, then until its storage shows mode. A failure tells each thing the
// daemon said of its configuration on the way, which the wait's own end would otherwise hide behind a call it cut off.
func awaitFeatStanding(ctx context.Context, t testing.TB, native *userVariantNative, mode sidecar.StorageMode) {
	t.Helper()
	said := []string{}
	if err := s5Wait(ctx, func() error {
		networks, err := readUserStartSelectionNetworks(ctx, native.s5NativeUr)
		if err != nil {
			return err
		}
		words := fmt.Sprintf("%+v", networks)
		if len(said) == 0 || said[len(said)-1] != words {
			said = append(said, words)
		}
		if len(networks) != 1 || networks[0].Config != string(sidecar.SidecarConfigFollowerStanding) {
			return errors.New("the configuration does not stand")
		}
		return nil
	}); err != nil {
		t.Fatalf("the %s does not stand after its restart: %v; its daemon said\n%s\n%s", native.Name, err, strings.Join(said, "\n"), native.recentLog())
	}
	native.AwaitStorage(ctx, t, mode)
}

// Waits until native reads journey's repo from the store it moved to: a clone there has head, pushed since the move.
func awaitFeatFollowed(ctx context.Context, t testing.TB, journey *userStore1Journey, native *userVariantNative, head string) {
	t.Helper()
	url, last := "ur://"+journey.world.NetworkId().String()+"/id:"+journey.repoId.String(), ""
	defer func() {
		if !t.Failed() {
			return
		}
		status, _ := native.run(context.WithoutCancel(ctx), "storage", "status")
		kept, _ := os.ReadFile(native.profile.log)
		lines := slices.DeleteFunc(strings.Split(string(kept), "\n"), func(line string) bool {
			// one a clone, which would leave room for nothing else
			return strings.Contains(line, "git is served nothing") || strings.Contains(line, "[family]") || strings.Contains(line, "contract set")
		})
		t.Logf("the %s's last clone: %s\n%s\n%s\n%s", native.Name, last, status,
			strings.Join(lines[max(0, len(lines)-80):], "\n"), native.world.recentCalls(native.Name))
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the "+native.Name+" to use the store the network's went to", func(ctx context.Context) (bool, error) {
		parent := t.TempDir()
		if output, err := (&userStore1Clone{userStartReturnGit: journey.gitIn(native, parent)}).try(ctx, "clone", "--quiet", url, "notes"); err != nil {
			last = output
			return false, nil
		}
		tip, err := (&userStore1Clone{userStartReturnGit: journey.gitIn(native, filepath.Join(parent, "notes"))}).try(ctx, "rev-parse", "HEAD")
		last = tip
		return strings.TrimSpace(tip) == head, err
	})
}

// Ends the network's compute plan and its Pro at once, as a plan that ran out. What our servers keep stays there until the
// person brings it home.
func endFeatPlan(ctx context.Context, t testing.TB, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE compute_tier SET state = $2, update_time = $3 WHERE network_id = $1`,
			networkId, int16(computemodel.ComputeTierStateEnded), server.NowUtc()))
	})
	if err := worldAgeProRows(ctx, networkId, userProEnd(ctx, networkId).Sub(server.NowUtc().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted {
		t.Fatalf("after its plan the network's storage plan is %+v", plan)
	}
}

// The config repo that the network's log at api names.
func featConfigRepoId(ctx context.Context, t testing.TB, networkId server.Id) sidecar.Id {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	state, err := sequencer.Core().State(ctx, sidecar.Id(networkId))
	if err != nil || state == nil {
		t.Fatalf("api's log of the network: %v", err)
	}
	repoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	return repoId
}

// Starts the plan endFeatPlan ended again, as a new purchase of the same plan.
func resumeFeatPlan(ctx context.Context, t testing.TB, networkId server.Id, period time.Duration) {
	t.Helper()
	now := server.NowUtc()
	reference := "resumed-plan-" + networkId.String()
	if granted, err := controller.ComputeTierGrantPro(ctx, nil, &controller.ComputeTierProPeriod{
		NetworkId: networkId, Tier: sidecar.ComputeTierPro, StartTime: now.Add(-time.Minute), PaidEndTime: now.Add(period),
		TransactionId: reference, PurchaseToken: reference,
	}); err != nil || !granted {
		t.Fatalf("the plan's new period granted Pro %t: %v", granted, err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE compute_tier SET state = $2, period_start = $3, period_end = $4, update_time = $5 WHERE network_id = $1`,
			networkId, int16(computemodel.ComputeTierStateActive), now.Add(-time.Minute), now.Add(period), now))
	})
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierPro || !plan.Hosted {
		t.Fatalf("on the plan again the network's storage plan is %+v", plan)
	}
}

// HOME-8's fourth step and HOME-7's "Restore a hosted plan after a move down and verify the continued log". Sam's
// store is with our servers and her plan ends, Pro with it. Nothing moves until she runs `ur storage home` on the NAS,
// which takes the storage and its log home whole: the repo opens there with its history, both devices go on in it, and
// api's log stays where it stopped. She takes the plan again, moves the store up from the NAS once more with `ur storage
// migrate`, and api goes on past the entries the NAS had added meanwhile. Each way up the NAS joins the admins of what
// her laptop made.
func TestE2eUserHome7MovesDownAndUpAgain(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = false
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		networkId := world.Network.NetworkId
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, privacy.Capture.CanaryText("the NAS's repo name"))
		clone := journey.clone(ctx, t, nas)
		text := privacy.Capture.CanaryText("the NAS's file") + "\n"
		notes, lists := &caseRepoFile{path: "notes.txt"}, map[sidecar.Id]*caseRepoFile{}
		write := func(line string) {
			t.Helper()
			text += line + "\n"
			notes.versions = append(notes.versions, featVersions("nas", text)...)
			clone.commit(ctx, t, "notes.txt", text, line)
			clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		}
		// each device starts again and hears where the storage is, mode, which a plan's start or end alone doesn't change
		restart := func(mode sidecar.StorageMode) {
			t.Helper()
			for _, native := range []*userVariantNative{nas, laptop} {
				native.Stop()
				native.Start(ctx, t)
				startCtx, cancel := context.WithTimeout(ctx, home3Redial)
				awaitFeatStanding(startCtx, t, native, mode)
				cancel()
			}
		}
		// the store is where it went, for the laptop too, and with chaos for a NAS that starts again
		arrives := func(mode sidecar.StorageMode) {
			t.Helper()
			nas.AwaitStorage(ctx, t, mode)
			if run.Chaos {
				nas.Stop()
				nas.Start(ctx, t)
				nas.AwaitStorage(ctx, t, mode)
				run.AddFaults(1)
			}
			laptop.AwaitStorage(ctx, t, mode)
		}
		// the repo opens from the store in use with every commit, and the laptop follows and makes a repo there, answered
		holds := func(where string, mode sidecar.StorageMode) *sdk.Id {
			t.Helper()
			write("Go on " + where)
			fresh := journey.clone(ctx, t, nas)
			if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
				t.Errorf("a new clone %s is at %s, not %s", where, have, want)
			}
			if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
				t.Errorf("a new clone %s holds %s commits, not %s", where, have, want)
			}
			laptop.AwaitStorage(ctx, t, mode)
			awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
			own := &userStore1Journey{world: world, run: run, git: git, tools: journey.tools, author: "Sam", holder: nas}
			own.repoId = own.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo "+where))
			first := own.clone(ctx, t, laptop)
			list := privacy.Capture.CanaryText("the laptop's file "+where) + "\n"
			lists[sidecar.Id(own.repoId.Bytes())] = &caseRepoFile{path: "list.txt", versions: featVersions("laptop", list)}
			first.commit(ctx, t, "list.txt", list, "Start a list")
			first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			return own.repoId
		}
		write("Start the notes")
		// her record, which her laptop makes, goes up and home with the rest though the NAS moves it
		stated := []sidecar.Id{stateFeatReview(ctx, t, laptop, clone.head(ctx, t))}
		if err := sidecart3.GrantComputePlan(ctx, networkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		// a plan moves nothing: the store stays at the NAS until she says yes there
		restart(sidecar.StorageModeNetwork)
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api holds a log to %d of a store that nobody moved up", tip)
		}
		movesFeatStoreUp(ctx, t, nas)
		arrives(sidecar.StorageModeHosted)
		hosted := []sidecar.Id{sidecar.Id(journey.repoId.Bytes()), sidecar.Id(holds("in the hosted store", sidecar.StorageModeHosted).Bytes())}
		awaitFeatStated(ctx, t, []*userVariantNative{nas, laptop}, stated)

		// the plan ends, and nothing moves: the storage stays readable at our servers until she brings it home
		endFeatPlan(ctx, t, networkId)
		restart(sidecar.StorageModeHosted)
		for _, native := range []*userVariantNative{nas, laptop} {
			requireFeatStays(ctx, t, native)
		}
		if have, want := journey.clone(ctx, t, laptop).head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("the storage the plan left with our servers reads at %s, not %s", have, want)
		}
		freesFeatStoreLeft(ctx, t, nas)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		bringsFeatStoreHome(ctx, t, nas)
		arrives(sidecar.StorageModeNetwork)
		// api's log took its last entry before the NAS stopped it
		stopped := world.HostedTip(ctx, t)
		holds("at home", sidecar.StorageModeNetwork)
		awaitFeatStated(ctx, t, []*userVariantNative{nas, laptop}, stated)
		if tip := world.HostedTip(ctx, t); tip != stopped {
			t.Fatalf("api's log went on from %d to %d after the store went home", stopped, tip)
		}

		// evs frees all that went home, which taskworker's job does: her repos, the config repo and the vault her
		// statement made
		moved := featMovedRepoIds(ctx, t, world.World)
		for _, repoId := range append([]sidecar.Id{featConfigRepoId(ctx, t, networkId)}, hosted...) {
			if !slices.Contains(moved, repoId) {
				t.Fatalf("the hosted store does not hold repo %s as moved home", repoId)
			}
		}
		for _, repoId := range moved {
			freeFeatMovedRepo(ctx, t, world.World, repoId)
		}

		// the plan comes back: api appends nothing until the NAS hands the log over, and goes on telling both devices until
		// then that the storage is their own (owner decision 1647)
		resumeFeatPlan(ctx, t, networkId, settings.PlanDuration)
		restart(sidecar.StorageModeNetwork)
		write("Go on before the store moves up again")
		if tip := world.HostedTip(ctx, t); tip != stopped {
			t.Fatalf("api's log went on from %d to %d before the store came back", stopped, tip)
		}
		movesFeatStoreUp(ctx, t, nas)
		arrives(sidecar.StorageModeHosted)
		again := world.HostedTip(ctx, t)
		if again <= stopped {
			t.Fatalf("api's log is at %d after the store came back, and was at %d", again, stopped)
		}
		holds("in the hosted store again", sidecar.StorageModeHosted)
		stated = append(stated, stateFeatReview(ctx, t, nas, clone.head(ctx, t), stated...))
		awaitFeatStated(ctx, t, []*userVariantNative{nas, laptop}, stated)
		if tip := world.HostedTip(ctx, t); tip <= again {
			t.Errorf("the laptop's repo left api's log at %d", tip)
		}
		// her phone joins the hosted store last, and its app opens what the NAS wrote in either store
		core := closeFeatPhone(ctx, t, world, run, closing, journey.repoId, notes.path, text)
		privacy.Check(ctx, t)
		notes.repo = core.EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		files := []*caseRepoFile{notes}
		for repoId, list := range lists {
			list.repo = core.EvsClient().Repo(repoId)
			files = append(files, list)
		}
		awaitFeatPhoneReads(ctx, t, files)
		requireVaultAdmins(t, core.ConfigFollower().Client(), nas)
		closing.expect(featHostedNetwork(world, core, files, "indexer_set by nas", "sidecar_admit by nas", "repo_create by nas",
			// up: the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is
			// deleted, or as the next move up begins
			"indexer_set by nas",
			// home: it is the network's store by name already, and administers the repo the laptop made meanwhile by the rule
			// that every network without a document has (DESIGN 8.5), so it takes no right for it (owner decision 1619)
			"repo_create by laptop",
			// up again: her yes makes the NAS an admin of both repos that the laptop made since, before the log says where the
			// storage comes from
			"repo_create by laptop", "repo_admin by nas", "repo_admin by nas", "indexer_set by nas",
			"repo_create by laptop", "sidecar_admit by nas"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-4's "Sam later moves the store to another computer". Her NAS holds the network's store and a repo with its
// history, which her laptop uses. She names the laptop with `ur indexer add --store` on it: nothing moves yet, and both
// go on at the NAS. `ur storage migrate` on the laptop takes the store and its log over whole. The repo opens there
// with every commit, the NAS follows by itself and goes on in the laptop's store, and she moves it back the same way.
func TestE2eUserHome4StoreMovesToAnotherComputer(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, closing.join)
		// a repo's keys leave its source 15 s after its cut, one repo after the other, and her store holds five
		settings.TerminalTimeout = 4 * time.Minute
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		journeys := map[*userVariantNative]*userStore1Journey{}
		clones := map[*userVariantNative]*userStore1Clone{}
		texts, files := map[*userVariantNative]string{}, map[*userVariantNative]*caseRepoFile{}
		commits := func(native *userVariantNative, line string) {
			t.Helper()
			texts[native] += privacy.Capture.CanaryText(line+" on the "+native.Name) + "\n"
			files[native].versions = append(files[native].versions, featVersions(native.Name, texts[native])...)
			clones[native].commit(ctx, t, "notes.txt", texts[native], line)
		}
		push := []string{"push", "origin", "HEAD:refs/heads/main"}
		write := func(native *userVariantNative, line string) {
			t.Helper()
			commits(native, line)
			clones[native].run(ctx, t, push...)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
			journey.repoId = journey.makeRepo(ctx, t, native, privacy.Capture.CanaryText("the "+native.Name+"'s repo name"))
			journeys[native], clones[native], files[native] = journey, journey.clone(ctx, t, native), &caseRepoFile{path: "notes.txt"}
			write(native, "Start the notes")
			write(native, "Add to the notes")
		}
		awaitHolder := func(native *userVariantNative, holder *userVariantNative) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, "the "+native.Name+" to use the "+holder.Name+"'s store", func(ctx context.Context) (bool, error) {
				words, err := native.run(ctx, "storage", "status")
				named := featStoreHolderLine.FindStringSubmatch(words)
				return named != nil && strings.Contains(named[1], holder.Binding.SidecarId.String()) && (native == holder || strings.HasSuffix(named[1], ", online")), err
			})
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		move := func(from *userVariantNative, to *userVariantNative) {
			t.Helper()
			naming := to.Terminal(ctx, t, "indexer", "add", "--store")
			naming.Await("[y/N] ")
			naming.Answer("yes")
			if words := naming.Finish(); !strings.Contains(words, featStoreComes) {
				t.Errorf("naming the %s does not say how the store gets there: %q", to.Name, words)
			}
			// the move begins by itself, and both devices go on writing while it runs. The one that gives the store away
			// holds no push for the next holder: where the push meets the move, git says so, or that the store took it and
			// this device's own copy follows (section 11.11's two answers), and she pushes again after it
			commits(from, "Go on as the store moves to the "+to.Name)
			words, refused := clones[from].try(ctx, push...)
			if refused != nil && !strings.Contains(words, "("+featStoreMoving+")") && !strings.Contains(words, "("+featPushTaken+")") {
				t.Fatalf("git push on the %s as its store moves: %v\n%s\n%s", from.Name, refused, words, from.recentLogs())
			}
			write(to, "Go on as the store moves to the "+to.Name)
			awaitFeatStoreTaken(ctx, t, to, "the store's move to the "+to.Name)
			awaitHolder(to, to)
			awaitHolder(from, to)
			if refused != nil {
				clones[from].run(ctx, t, push...)
			}
			if run.Chaos {
				for _, native := range []*userVariantNative{to, from} {
					native.Stop()
					native.Start(ctx, t)
					awaitHolder(native, to)
				}
				run.AddFaults(2)
			}
			for _, native := range []*userVariantNative{from, to} {
				// what she pushed while the store moved waited for it, and the queue sends all that waits for one branch as one
				// push (section 11.11): with nothing waiting, this push is a version of its own
				awaitUserQueueTaken(ctx, t, native, home3Redial)
				write(native, "Go on at the "+to.Name)
				fresh := journeys[native].clone(ctx, t, native)
				if have, want := fresh.head(ctx, t), clones[native].head(ctx, t); have != want {
					t.Errorf("a new clone from the %s's store is at %s, not %s", to.Name, have, want)
				}
				if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clones[native].run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
					t.Errorf("a new clone from the %s's store holds %s commits, not %s", to.Name, have, want)
				}
			}
		}
		// her record, which the NAS makes, moves with the rest though the laptop moves it, and comes back
		stated := []sidecar.Id{stateFeatReview(ctx, t, nas, clones[nas].head(ctx, t))}
		move(nas, laptop)
		awaitFeatStated(ctx, t, []*userVariantNative{nas, laptop}, stated)
		stated = append(stated, stateFeatReview(ctx, t, laptop, clones[laptop].head(ctx, t), stated...))
		freesFeatStoreLeft(ctx, t, nas)
		awaitHolder(nas, laptop)
		move(laptop, nas)
		awaitFeatStated(ctx, t, []*userVariantNative{nas, laptop}, stated)

		// her phone, which nobody touched, went with the store both times
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: journeys[nas].repoId}
		store.shows(ctx, t, closing, "phone", world.Phone.app, "notes.txt", texts[nas])
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		for native, file := range files {
			file.repo = store.core().EvsClient().Repo(sidecar.Id(journeys[native].repoId.Bytes()))
		}
		requireVaultAdmins(t, store.core().ConfigFollower().Client(), nas, laptop)
		closing.expect(store.caseNetwork([]*caseRepoFile{files[nas], files[laptop]}, "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by nas", "repo_create by laptop",
			// each way: the device is named for the store, and holds it
			"indexer_set by laptop", "indexer_set by laptop", "indexer_set by nas", "indexer_set by nas"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-4's "resolves each clash". Sam's laptop and NAS each keep a git repo she named alike, and her phone keeps photos
// under a name the network's store has too. The laptop's repo comes along as she joins it, which asks nothing: it arrives
// beside the NAS's under the laptop's name with its history. On the phone she merges, and the store's one repo holds both sides' files. What
// she stated on her phone before it had the store's record is in that record afterwards, in the order she said it and
// as the phone signed it, for the laptop to read too. No server is told a name. With chaos the NAS restarts once what the
// laptop kept is there, before the phone's move or after it.
func TestE2eUserHome4ReposOfOneName(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		world.OpenNasIsland(ctx, t)
		laptop, nas, app := world.Laptop, world.Nas, world.Phone.app

		notes, photos := privacy.Capture.CanaryText("the notes' name"), privacy.Capture.CanaryText("the photos' name")
		journeys := map[*userVariantNative]*userStore1Journey{}
		clones, files := map[*userVariantNative]*userStore1Clone{}, map[*userVariantNative]*caseRepoFile{}
		for _, native := range []*userVariantNative{laptop, nas} {
			journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
			journey.repoId = journey.makeRepo(ctx, t, native, notes)
			journeys[native], clones[native] = journey, journey.clone(ctx, t, native)
			text := privacy.Capture.CanaryText("the "+native.Name+"'s notes") + "\n"
			files[native] = &caseRepoFile{path: "notes.txt", versions: featVersions(native.Name, text)}
			clones[native].commit(ctx, t, "notes.txt", text, "Start the notes")
			clones[native].run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			naming := native.Terminal(ctx, t, "evs", "name", journey.repoId.String(), notes)
			naming.Await("[y/N] ")
			naming.Answer("yes")
			naming.Finish()
		}
		photosRepo := func(where string) *home3Store {
			repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo "+where, func(callback sdk.SidecarResultCallback) {
				app.GetEvs().CreateRepo("general", photos, false, callback)
			}))
			if err != nil {
				t.Fatal(err)
			}
			userVariantResult(ctx, t, "name the repo "+where, func(callback sdk.SidecarResultCallback) {
				app.GetEvs().SetRepoName(repoId, photos, callback)
			})
			if name := app.GetEvs().RepoName(repoId); name != photos {
				t.Errorf("the repo %s reads as %q", where, name)
			}
			return &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
		}
		phoneText, storeText := privacy.Capture.CanaryText("a photo's words on the phone")+"\n", privacy.Capture.CanaryText("a photo's words in the store")+"\n"
		island := photosRepo("on the phone")
		island.save(ctx, t, "phone.txt", phoneText)
		islandVaultId := featVault(ctx, t, app.Core(), sidecar.Id{})
		stated, notesStated := []sidecar.Id{}, []string{privacy.Capture.CanaryText("the first statement"), privacy.Capture.CanaryText("the second statement")}
		for _, note := range notesStated {
			stated = append(stated, featState(ctx, t, app.Core(), islandVaultId, clones[laptop].head(ctx, t), note))
		}

		world.DesignateNas(ctx, t)
		naming := laptop.Terminal(ctx, t, "devices", "name", laptop.Binding.SidecarId.String(), "laptop")
		naming.Await("[y/N] ")
		naming.Answer("yes")
		naming.Finish()
		if shown := bringsFeatNative(ctx, t, world, laptop); !strings.Contains(shown, notes+" is now called "+notes+" (laptop).") {
			t.Errorf("the laptop's join does not say what its notes are called now: %q", shown)
		}
		joinHome3Phone(ctx, t, world)
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		awaitHome3Waiting(ctx, t, app, "phone")
		store := photosRepo("in the NAS's store")
		store.save(ctx, t, "store.txt", storeText)
		store.cut(ctx, t, 0)
		// the vault the phone made in the store
		storeVaultId := featVault(ctx, t, app.Core(), islandVaultId)

		names := func(native *userVariantNative) string {
			words, err := native.run(ctx, "evs", "name")
			if err != nil {
				t.Fatalf("ur evs name on the %s: %v", native.Name, err)
			}
			return words
		}
		for _, native := range []*userVariantNative{laptop, nas} {
			awaitPassiveVaultT3(t, ctx, "the "+native.Name+" to read both names", func(ctx context.Context) (bool, error) {
				words := names(native)
				return strings.Contains(words, journeys[laptop].repoId.String()+"  "+notes+" (laptop)\n") &&
					strings.Contains(words, journeys[nas].repoId.String()+"  "+notes+"\n"), nil
			})
			for holder, journey := range journeys {
				fresh := journey.clone(ctx, t, native)
				if have, want := fresh.head(ctx, t), clones[holder].head(ctx, t); have != want {
					t.Errorf("the %s's notes read on the %s at %s, not %s", holder.Name, native.Name, have, want)
				}
			}
		}

		store.cut(ctx, t, 1)
		if migration := walkFeatApp(ctx, t, app, "phone", sidecar.SidecarMigrationMerge, run.Chaos); !featMerged(migration, island.repoId) {
			t.Errorf("the phone's move ended as %+v", migration)
		}
		store.cut(ctx, t, 2)
		for path, text := range map[string]string{"phone.txt": phoneText, "store.txt": storeText} {
			store.shows(ctx, t, closing, "phone", app, path, text)
		}
		state := app.Core().ConfigFollower().Client().VerifiedState()
		for what, repoId := range map[string]sidecar.Id{"repo": sidecar.Id(island.repoId.Bytes()), "vault": islandVaultId} {
			if state.Repo(repoId) != nil {
				t.Errorf("the merged %s stands in the store beside the one it went into", what)
			}
		}
		merged := []*sidecar.RecordReadEntry{}
		awaitPassiveVaultT3(t, ctx, "the phone to read its island's statements in the store's vault", func(ctx context.Context) (bool, error) {
			record, err := app.Core().Record()
			if err != nil {
				return false, err
			}
			if err := record.Reader().Sync(ctx, storeVaultId); err != nil {
				return false, err
			}
			if _, err := record.Reader().FetchBodies(ctx, storeVaultId, nil); err != nil {
				return false, err
			}
			merged = slices.DeleteFunc(record.Reader().Entries(storeVaultId), func(entry *sidecar.RecordReadEntry) bool {
				sourceId, ok := entry.SourceLogId()
				return !ok || sourceId != islandVaultId || entry.Kind() != sidecar.RecordKindAttestation
			})
			return len(merged) == len(stated), nil
		})
		for i, entry := range merged {
			if note := rec5Body(t, entry, &protocol.AttestationBody{}).GetNote(); entry.EntryId != stated[i] || note != notesStated[i] {
				t.Errorf("statement %d reads as %q, entry %s, not %s", i+1, note, entry.EntryId, stated[i])
			}
		}
		awaitPassiveVaultT3(t, ctx, "the laptop to read them in its record", func(ctx context.Context) (bool, error) {
			lines, err := laptop.run(ctx, "record", "export", "--log="+sidecar.RecordLogNameVault)
			return err == nil && !slices.ContainsFunc(stated, func(entryId sidecar.Id) bool {
				return !strings.Contains(lines, hex.EncodeToString(entryId[:]))
			}), nil
		})
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		for native, file := range files {
			file.repo = store.core().EvsClient().Repo(sidecar.Id(journeys[native].repoId.Bytes()))
		}
		closing.expect(store.caseNetwork(append(store.caseFiles("phone", map[string]string{"phone.txt": phoneText, "store.txt": storeText}), files[nas], files[laptop]),
			"repo_create by nas", "indexer_set by nas", "sidecar_admit by nas", "repo_create by laptop", "sidecar_admit by nas", "repo_create by phone"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Whether a move ended with repoId merged into the destination's repo and freed at its source.
func featMerged(migration *sdk.SidecarMigration, repoId *sdk.Id) bool {
	for i := range migration.Repos.Len() {
		if repo := migration.Repos.Get(i); repo.RepoId != nil && repo.RepoId.String() == repoId.String() {
			return repo.Finished && repo.Step == string(sidecar.SidecarMigrationStepFreed)
		}
	}
	return false
}

// The vault of the member whose device core is, in the store it uses now, once it has one other than not.
func featVault(ctx context.Context, t testing.TB, core *sidecar.Sidecar, not sidecar.Id) sidecar.Id {
	t.Helper()
	vaultId := sidecar.Id{}
	awaitPassiveVaultT3(t, ctx, "the member's vault", func(ctx context.Context) (bool, error) {
		view := sidecar.NewRecordAuthView(core.ConfigFollower().Client().VerifiedState())
		memberId, ok := view.Member(core.Identity().SidecarId)
		if !ok {
			return false, nil
		}
		vaultId, ok = view.Vault(memberId)
		return ok && vaultId != not, nil
	})
	return vaultId
}

// States in the person's name that they reviewed commit, and answers the entry their vault holds of it, pushed.
func featState(ctx context.Context, t testing.TB, core *sidecar.Sidecar, vaultId sidecar.Id, commit string, note string) sidecar.Id {
	t.Helper()
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := record.Attest(ctx, &sidecar.RecordAttestArgs{
		Statement: sidecar.RecordStatementReviewed, Commits: []string{commit}, Note: note, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("the statement: %v", err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("the statement's push: %v", err)
	}
	for _, entry := range entries {
		if entry.LogId == vaultId {
			return entry.EntryId
		}
	}
	t.Fatalf("the statement is in %d logs and not in the vault", len(entries))
	return sidecar.Id{}
}
