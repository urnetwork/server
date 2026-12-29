//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// LIFE-6's new format (DESIGN-COMPUTE §16.6): Dana's network turns one on while her laptop still runs last week's `ur`
// and her tablet last week's app. The laptop's `ur` is a real build from before the format; the services and the tablet
// are this build's, started with that release's set of formats.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The absolute path of an `ur` built from a commit before the format, with this test's own host table.
	life6BeforeFormatEnv = "UR_LIFE6_BEFORE_FORMAT_BINARY"
	// The format's name in `ur` and in the apps.
	life6Format = "enclaves"
)

// The services that serve the network and read its log, in the order they are updated, as sidecar.yml's auth_features
// names them.
var life6LogReaders = []string{server.SidecarAuthFeatureServiceApi, WorldBlockEvs, WorldBlockGkm, "mxedge"}

// A log's reader that this world opens to nobody. It stays on the release before, and the turn-on does not wait for it.
const life6UnusedReader = "compute"

// sidecar.yml while the first count of the log's readers run this release and the others the one before.
func life6ServicesYaml(world *World, networkId server.Id, count int) string {
	implemented := sidecar.AuthFeaturesImplemented()
	entries := []string{}
	for index, service := range append(slices.Clone(life6LogReaders), life6UnusedReader) {
		features := implemented
		if count <= index || service == life6UnusedReader {
			features &^= sidecar.AuthFeatureEnclaves
		}
		entries = append(entries, fmt.Sprintf("%s: [%s]", service, strings.Join(features.Names(), ", ")))
	}
	lines := slices.DeleteFunc(slices.Clone(world.settings.SidecarYamlLines), func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "auth_features:")
	})
	lines = append(lines, "  auth_features: {"+strings.Join(entries, ", ")+"}")
	return worldSidecarYaml(world.urnetworkEdge, world.settings.Push, world.settings.AclContractGate, lines)([]string{strconv.Quote(networkId.String())})
}

// An app that asks the services for their word on the network every second, as it does each hour and at each start.
func openLife6App(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
		func(settings *sidecar.SidecarSettings) { settings.ProtocolSettings.SyncRefetchInterval = time.Second })
	if err != nil {
		t.Fatalf("open the app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// Dana turns strict mail on from her laptop's terminal, and gives what it said and how the command ended.
func saveLife6Setting(ctx context.Context, t testing.TB, laptop *userVariantNative) (string, error) {
	t.Helper()
	saving := laptop.Terminal(ctx, t, "admin", "settings", "--mail-strict=on")
	saving.Await("[y/N] ")
	saving.Answer("yes")
	words, err := saving.End()
	return strings.Join(strings.Fields(words), " "), err
}

// One note the laptop wrote: its service's receipt, or why it was refused.
type life6Note struct {
	path    string
	content string
	reply   struct {
		Status  string `json:"status"`
		Version uint64 `json:"version"`
		PushId  string `json:"push_id"`
	}
	refusal string
}

// Whether evs took the note.
func (self *life6Note) acknowledged() bool {
	return self.refusal == ""
}

// Writes a new note on the laptop, as Dana's harness does through `ur`.
func writeLife6Note(ctx context.Context, laptop *userVariantNative, repo *sdk.Id, path string) *life6Note {
	note := &life6Note{path: path, content: "Dana's notes, " + path + "\n"}
	refusal, err := callUserStartSelectionMcp(ctx, laptop.s5NativeUr, laptop.dir, "evs_write", map[string]any{
		"repo": repo.String(), "path": path, "content": note.content, "base_version": 0,
	}, &note.reply)
	switch {
	case err != nil:
		note.refusal = err.Error()
	case refusal != nil:
		note.refusal = refusal.Message
	case note.reply.Status != "written" || note.reply.Version == 0 || note.reply.PushId == "":
		note.refusal = fmt.Sprintf("the laptop's write answered %+v", note.reply)
	}
	return note
}

// Holds the phone to every note: an acknowledged one is there as the laptop signed it, a refused one is not there.
func checkLife6Notes(ctx context.Context, t testing.TB, phone *userSdkPhone, repo *sdk.Id, laptopId sidecar.Id, notes []*life6Note) {
	t.Helper()
	for _, note := range notes {
		if !note.acknowledged() {
			if file := userFindRead(ctx, t, phone.app.GetEvs(), repo, note.path, 0); file.Ok || file.Code != "EVS_NOT_FOUND" {
				t.Errorf("%s was refused on the laptop (%s) and the phone reads %q (%s)", note.path, note.refusal, file.Data, file.Code)
			}
			continue
		}
		file := userStoreAwaitPathVersion(ctx, t, phone.app.GetEvs(), repo, note.path, int64(note.reply.Version))
		if string(file.Data) != note.content || file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptopId.String() {
			t.Errorf("the phone reads %s as %q, not as the laptop's acknowledged note", note.path, file.Data)
		}
	}
}

// Dana turns the format on from her phone once every service can read it, while her laptop writes. Until then her
// network says which side isn't ready. The laptop and the tablet hold where they are, say so, and lose nothing, and go on
// once they're updated. With chaos evs takes the push that turns it on and its answer is
// lost.
func TestE2eUserLife6FormatTurnOn(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-6", "two-versions")
	older := os.Getenv(life6BeforeFormatEnv)
	if older == "" {
		t.Skip("requires an ur from before the format via " + life6BeforeFormatEnv)
	}
	closing := newCaseClose(t, "LIFE-6", nil)
	closing.leaveOut("the case follows the network's log across the format's own statement, and reads each note back with the laptop that "+
		"signed it", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		useLife6OlderAuthFeatures(t)
		// everything until update runs is of the release before the format
		update := sidecar.RemoveAuthFeaturesImplementedForTest(sidecar.AuthFeatureEnclaves)
		defer update()
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.OpenApp = openLife6App
		// months of a network's changes in two minutes, each device's base of the log with them
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		}, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		// Dana's first computer founds the network and lets the laptop in. It isn't updated in this story.
		world.Owner = bootstrapUserStart1(ctx, t, world.Network)
		current := world.binary
		world.binary, world.pass = older, "dana-fixture-device-pass"
		laptop := world.AddNative(ctx, t, userVariantLaptop)
		world.Laptop = laptop
		laptopId := laptop.Binding.SidecarId

		tablet := world.newApp(ctx, t)
		held := make(chan string, 16)
		world.settleApp(ctx, t, tablet)
		subscription := tablet.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventUpgradeRequired) {
				held <- event.AuthFeatures
			}
		}))
		update()

		// Dana's phone has the new app
		phone := world.NewPhone(ctx, t)
		world.settleApp(ctx, t, phone)
		config := phone.app.Core().ConfigFollower().Client()
		made, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, made, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		laptop.AwaitConfig(ctx, t, config.Pin().GetVersion())
		format := func() *sdk.SidecarAuthFeature {
			t.Helper()
			features, err := phone.app.GetAuthFeatures()
			if err != nil {
				t.Fatalf("read the network's formats on the phone: %v", err)
			}
			feature := features.Feature(life6Format)
			if feature == nil {
				t.Fatal("the phone's app lists no such format")
			}
			return feature
		}

		// 1. The services are updated one at a time while the laptop writes. Until the last, the network isn't ready.
		notes := []*life6Note{}
		for count := range len(life6LogReaders) + 1 {
			restore := server.Testing_PushSidecarConfig(life6ServicesYaml(world.World, world.Network.NetworkId, count))
			defer restore()
			// a process reads the formats of its release from its start on
			if 0 < count {
				switch name := life6LogReaders[count-1]; {
				case name == server.SidecarAuthFeatureServiceApi:
					if err := world.World.T3().RestartApi(); err != nil {
						t.Fatalf("api's start on the new release: %v", err)
					}
				case world.World.Block(name) != nil:
					if err := world.World.Restart(name); err != nil {
						world.World.FailProgress(t, name+"'s start on the new release", err, nil)
					}
				}
			}
			note := writeLife6Note(ctx, laptop, made, "service-"+strconv.Itoa(count)+".txt")
			if !note.acknowledged() {
				t.Fatalf("the laptop could not write with %d services updated: %s", count, note.refusal)
			}
			notes = append(notes, note)
			if count == len(life6LogReaders) {
				break
			}
			_, err := phone.app.TurnOnAuthFeature(life6Format)
			if err == nil || !strings.Contains(err.Error(), sidecar.ErrAuthFeatureServicesLack.Error()) {
				t.Fatalf("with %d of the %d services updated, turning the format on answered: %v", count, len(life6LogReaders), err)
			}
			if feature := format(); feature.On || feature.MayTurnOn || !feature.Implemented {
				t.Fatalf("with %d services updated, the phone shows %+v", count, feature)
			}
		}
		checkLife6Notes(ctx, t, phone, made, laptopId, notes)

		// 2. Now it is, and the phone names what would pause: the laptop, whose `ur` never heard of the format.
		userRecoveryWait(ctx, t, "the phone to hear that every service is ready", func() (bool, error) {
			feature := format()
			return feature.Supported && feature.MayTurnOn && feature.PausingKnown, nil
		})
		pausing := format().PausingSidecarIds
		if !slices.ContainsFunc(life6Ids(pausing), func(id string) bool { return id == laptopId.String() }) {
			t.Fatalf("the phone names %v as what would pause, without the laptop %s", life6Ids(pausing), laptopId)
		}

		// 3. Dana turns it on while the laptop writes.
		stop, wrote := make(chan struct{}), make(chan []*life6Note, 1)
		go func() {
			written := []*life6Note{}
			defer func() { wrote <- written }()
			for index := 0; ctx.Err() == nil; index++ {
				written = append(written, writeLife6Note(ctx, laptop, made, fmt.Sprintf("race-%03d.txt", index)))
				select {
				case <-stop:
					// one more, after the laptop met the format
					written = append(written, writeLife6Note(ctx, laptop, made, "race-last.txt"))
					return
				default:
				}
			}
		}()
		configRepoId, err := sidecar.IdFromBytes(config.State().Genesis().GetConfigRepoId())
		if err != nil {
			t.Fatal(err)
		}
		over := run.Disturb(t, world.World, 0, 1, userLostPush(1, configRepoId))
		feature, turnOnErr := phone.app.TurnOnAuthFeature(life6Format)
		onAt := config.Pin().GetVersion()
		heldCtx, heldCancel := context.WithTimeout(ctx, 90*time.Second)
		defer heldCancel()
		heldErr := s5Wait(heldCtx, func() error {
			if turnOnErr != nil {
				return nil
			}
			if log := laptop.recentLog(); !strings.Contains(log, "this release lacks "+life6Format) {
				return errors.New("the laptop's daemon has not met the format")
			}
			return nil
		})
		close(stop)
		raced := <-wrote
		over()
		if turnOnErr != nil || feature == nil || !feature.On {
			t.Fatalf("turn the format on once every service is ready: %+v, %v", feature, turnOnErr)
		}
		if heldErr != nil {
			t.Fatalf("the laptop never said what it lacks: %v\n%s", heldErr, laptop.recentLog())
		}
		acknowledged := len(slices.DeleteFunc(slices.Clone(raced), func(note *life6Note) bool { return !note.acknowledged() }))
		if acknowledged == 0 {
			t.Fatalf("the laptop wrote nothing while the format was turned on: %s", raced[0].refusal)
		}
		t.Logf("the format was turned on at position %d while the laptop wrote %d notes, %d of them acknowledged", onAt, len(raced), acknowledged)
		checkLife6Notes(ctx, t, phone, made, laptopId, slices.Concat(notes, raced))

		// the tablet's app is told once, by the format's name
		select {
		case names := <-held:
			if names != life6Format {
				t.Errorf("the tablet's app was told it lacks %q", names)
			}
		case <-ctx.Done():
			t.Fatal("the tablet's app was never told that it needs an update")
		}
		tabletLog := tablet.app.Core().ConfigFollower().Client()
		if hold := tabletLog.Fork(); !hold.Held() || hold.UpgradeRequired != sidecar.AuthFeatureEnclaves || onAt <= tabletLog.Pin().GetVersion() {
			t.Errorf("the tablet's app stands at %d of %d, held by %v", tabletLog.Pin().GetVersion(), onAt, hold)
		}

		// 4. The laptop changes nothing on a network it can't read, and says why.
		networks, err := readUserStartSelectionNetworks(ctx, laptop.s5NativeUr)
		if err != nil || len(networks) != 1 || onAt <= networks[0].ConfigPin {
			t.Fatalf("the laptop stands at %+v after the format came on at %d: %v", networks, onAt, err)
		}
		words, saveErr := saveLife6Setting(ctx, t, laptop)
		if saveErr == nil || !strings.Contains(words, life6Format) || !strings.Contains(words, "this release lacks") {
			t.Errorf("the laptop's change of a setting ended with %v and said: %s", saveErr, words)
		}
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if settings, known := config.State().HeadSettings(); !known || sidecar.MailStrictSetting(settings) {
			t.Fatalf("a laptop that can't read the network's log changed its settings (known %t)", known)
		}

		// 5. Both are updated, on what they kept, and go on.
		laptop.Stop()
		// the ur of today opens the keychain by its key file, though a pass is set (DESIGN.md 5.9)
		laptop.profile.binary, laptop.pass = current, ""
		laptop.Start(ctx, t)
		laptop.AwaitConfig(ctx, t, onAt)
		if status, err := laptop.run(ctx, "status"); err != nil || strings.Contains(status, "which this ur does not know") {
			t.Errorf("the updated laptop's status: %v\n%s", err, status)
		}
		after := writeLife6Note(ctx, laptop, made, "updated.txt")
		if !after.acknowledged() {
			// what a call that no agent makes says of the same repo, and whether the refusal lasts
			rekeyed, rekeyErr := laptop.run(ctx, "evs", "rekey", made.String(), notes[0].path)
			again := writeLife6Note(ctx, laptop, made, "updated-again.txt")
			t.Fatalf("the updated laptop could not write: %s\na second time: %q\nur evs rekey: %v\n%s\n%s", after.refusal, again.refusal, rekeyErr, rekeyed, laptop.recentLogs())
		}
		checkLife6Notes(ctx, t, phone, made, laptopId, []*life6Note{after})
		if words, err := saveLife6Setting(ctx, t, laptop); err != nil || !strings.Contains(words, "mail_strict: on") {
			t.Fatalf("the updated laptop could not change the setting: %v\n%s", err, words)
		}
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if settings, known := config.State().HeadSettings(); !known || !sidecar.MailStrictSetting(settings) {
			t.Errorf("the phone does not read the updated laptop's setting (known %t)", known)
		}

		subscription.Close()
		if err := tablet.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the tablet's app for its update: %v", err)
		}
		tablet.app = openLife6App(t, tablet)
		s12SdkResult(ctx, t, "open the updated tablet", func(callback sdk.SidecarResultCallback) { tablet.app.Unlock("", callback) })
		world.standApp(ctx, t, tablet)
		if _, err := tablet.app.Core().ConfigFollower().Client().WaitFor(ctx, onAt); err != nil {
			t.Fatalf("the updated tablet did not go on past the format: %v", err)
		}
		notes = slices.Concat(notes, raced, []*life6Note{after})
		checkLife6Notes(ctx, t, tablet, made, laptopId, notes)

		capture, repo := closing.currentCapture(), phone.app.Core().EvsClient().Repo(sidecar.Id(made.Bytes()))
		files := []*caseRepoFile{}
		for _, note := range notes {
			closing.Plant(capture, "a note", strings.TrimSpace(note.content))
			if note.acknowledged() {
				closing.Screens().Showed("tablet", note.path, note.content)
				closing.Screens().Says("tablet", note.path, strings.TrimSpace(note.content))
				files = append(files, &caseRepoFile{repo: repo, path: note.path, versions: []*caseFileWrite{{"laptop", len(note.content)}}})
			}
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: config, files: files,
			deviceNames: map[sidecar.Id]string{
				world.Owner.Sidecar().Identity().SidecarId: "first computer", laptopId: "laptop",
				phone.app.Core().Identity().SidecarId: "phone", tablet.app.Core().Identity().SidecarId: "tablet",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The ids as text.
func life6Ids(ids *sdk.IdList) []string {
	texts := []string{}
	for index := range ids.Len() {
		texts = append(texts, ids.Get(index).String())
	}
	return texts
}
