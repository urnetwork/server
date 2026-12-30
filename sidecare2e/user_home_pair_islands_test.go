//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-2 on Community: Sam pairs her laptop and her phone, each with an island of its own (FS-148).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	home2Question = "Does the other device show exactly this number?"
	// a pairing window short enough to pass while a case waits
	home2ShortWindow = 30 * time.Second
	// how long a hand-off to the other device, or a listing of it, may take
	home2Notice = 90 * time.Second
)

var home2Group = regexp.MustCompile(`\b[0-9]{5}\b`)

// Sam's laptop and phone, neither of which has the other's storage.
type home2Islands struct {
	world    *userVariantWorld
	laptop   *userVariantNative
	laptopId *sdk.Id
	phoneId  sidecar.Id
}

// The laptop and the phone, each on an island of its own.
func newHome2Islands(t testing.TB, world *userVariantWorld) *home2Islands {
	t.Helper()
	laptopId, err := sdk.ParseId(world.Laptop.Binding.SidecarId.String())
	if err != nil {
		t.Fatal(err)
	}
	return &home2Islands{world: world, laptop: world.Laptop, laptopId: laptopId, phoneId: world.Phone.app.Core().Identity().SidecarId}
}

func (self *home2Islands) pairings() *sdk.SidecarPairings {
	return self.world.Phone.app.Storage().Pairings()
}

// The phone's row for the laptop, nil while it lists none.
func (self *home2Islands) row(ctx context.Context, t testing.TB) *sdk.SidecarPairing {
	t.Helper()
	list := homeAnswer(ctx, t, "the phone's pairings", func(callback connect.ApiCallback[*sdk.SidecarPairingList]) { self.pairings().List(callback) })
	for i := range list.Len() {
		if row := list.Get(i); row.PeerId != nil && row.PeerId.String() == self.laptopId.String() {
			return row
		}
	}
	return nil
}

// Waits until the phone's row for the laptop is as want says.
func (self *home2Islands) awaitRow(ctx context.Context, t testing.TB, what string, want func(row *sdk.SidecarPairing) bool) {
	t.Helper()
	var last *sdk.SidecarPairing
	awaitPassiveVaultWithinT3(t, ctx, home2Notice, what, func(ctx context.Context) (bool, error) {
		last = self.row(ctx, t)
		return want(last), nil
	})
}

// The devices the phone may pair with.
func (self *home2Islands) candidates(ctx context.Context, t testing.TB) []string {
	t.Helper()
	list := homeAnswer(ctx, t, "the phone's candidates", func(callback connect.ApiCallback[*sdk.SidecarDeviceList]) { self.pairings().Candidates(callback) })
	ids := []string{}
	for i := range list.Len() {
		ids = append(ids, list.Get(i).SidecarId.String())
	}
	return ids
}

// Sam opens "Pair a device" on both, and each lists the other. Answers when the phone's window closes.
func (self *home2Islands) open(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, "pair", "add")
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	if words := terminal.Finish(); !strings.Contains(words, "pairing is open on this device until ") {
		t.Fatalf("ur pair add does not say pairing is open: %q", words)
	}
	closes := userVariantResult(ctx, t, "open pairing on the phone", func(callback sdk.SidecarResultCallback) { self.pairings().Open(callback) })
	var millis int64
	if _, err := fmt.Sscan(closes, &millis); err != nil {
		t.Fatalf("the phone says pairing closes at %q", closes)
	}
	awaitPassiveVaultWithinT3(t, ctx, home2Notice, "each device to list the other", func(ctx context.Context) (bool, error) {
		listed, err := self.laptop.run(ctx, "pair", "ls")
		if err != nil {
			return false, err
		}
		return strings.Contains(listed, self.phoneId.String()) && slices.Contains(self.candidates(ctx, t), self.laptopId.String()), nil
	})
	return time.UnixMilli(millis)
}

// Sam names the phone on the laptop and takes the offer on the phone. Both must show one number; the laptop's terminal
// then waits for her answer.
func (self *home2Islands) offer(ctx context.Context, t testing.TB) (*userVariantTerminal, *sdk.SidecarPairing, string) {
	t.Helper()
	terminal := self.laptop.Terminal(ctx, t, "pair", "add", self.phoneId.String())
	asked := terminal.Await("[y/N] ")
	if !strings.Contains(asked, "neither gets the other's keys, storage or settings") {
		t.Errorf("ur pair add does not say what a pairing gives: %q", asked)
	}
	terminal.Answer("yes")
	shown := strings.Join(home2Group.FindAllString(terminal.Await(home2Question), -1), "")
	terminal.Await("[y/N] ")
	self.awaitRow(ctx, t, "the laptop's offer on the phone", func(row *sdk.SidecarPairing) bool {
		return row != nil && row.State == sidecar.IslandPairingIncoming
	})
	pairing := homeAnswer(ctx, t, "take the offer on the phone", func(callback connect.ApiCallback[*sdk.SidecarPairing]) {
		self.pairings().Start(self.laptopId, callback)
	})
	number := strings.Join(home2Group.FindAllString(pairing.Number, -1), "")
	if pairing.State != sidecar.IslandPairingConfirming || len(number) != 60 || number != shown {
		t.Fatalf("the phone shows %q for a pairing that is %s, and the laptop %q", number, pairing.State, shown)
	}
	return terminal, pairing, number
}

// Sam's answer on the phone.
func (self *home2Islands) confirm(ctx context.Context, t testing.TB, pairing *sdk.SidecarPairing, matches bool) *sdk.SidecarResult {
	t.Helper()
	return userDecAnswer(ctx, t, "answer the comparison on the phone", func(callback sdk.SidecarResultCallback) {
		self.pairings().Confirm(pairing.PairingId, matches, callback)
	})
}

// Neither island admits the other: the phone's log holds no row of the laptop, the laptop lists no pairing with the
// phone, and the phone reads none of its mail.
func (self *home2Islands) apart(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	core := self.world.Phone.app.Core()
	if ids := core.ConfigFollower().Client().VerifiedState().SidecarIds(); len(ids) != 1 || ids[0] != self.phoneId {
		t.Errorf("%s the phone's island holds %v", when, ids)
	}
	if peers := core.PairedPeers(); len(peers) != 0 {
		t.Errorf("%s the phone is paired with %+v", when, peers)
	}
	listed, err := self.laptop.run(ctx, "pair", "ls")
	if err != nil || strings.Contains(listed, "\n    paired") {
		t.Errorf("%s the laptop lists %q, %v", when, listed, err)
	}
	if status := homeStorageStatus(ctx, t, self.world.Phone.app); status.PairedCount != 0 || !status.HolderThis {
		t.Errorf("%s the phone's storage screen reads %+v", when, status)
	}
	if place := self.mailPlace(ctx, t); place.Mode == sdk.SidecarMailPlacePaired {
		t.Errorf("%s the phone reads mail through the laptop: %+v", when, place)
	}
}

// Where the phone says the network's mail is.
func (self *home2Islands) mailPlace(ctx context.Context, t testing.TB) *sdk.SidecarMailPlace {
	t.Helper()
	return homeAnswer(ctx, t, "the phone's mail place", func(callback connect.ApiCallback[*sdk.SidecarMailPlace]) {
		self.world.Phone.app.GetMail().GetMailPlace(callback)
	})
}

// HOME-2, "Pair two devices and reach across". Sam opens "Pair a device" on her laptop and phone, compares the number
// both show, and confirms on each. Neither gains the other's storage, api learns nothing of the pairing, and one unpairing
// on the phone ends both directions. With chaos the laptop goes away while they are paired. What the pairing opens is in
// TestE2eUserHome2PairedService, TestE2eUserHome2PairedAgent and TestE2eUserHome2ReadsLaptopMail.
func TestE2eUserHome2(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Phone, settings.Laptop = false, true
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		laptop := world.Laptop
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: laptop}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone, body := journey.clone(ctx, t, laptop), privacy.Capture.CanaryText("the laptop's file")+"\n"
		clone.commit(ctx, t, "notes.txt", body, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		laptopRepoId := sidecar.Id(journey.repoId.Bytes())

		world.OpenPhone(ctx, t)
		phone, core := world.Phone, world.Phone.app.Core()
		note := privacy.Capture.CanaryText("the phone's note")
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(phoneRepoId, "note.txt", []byte(note), "", callback)
		})
		islands := newHome2Islands(t, world)
		islands.apart(ctx, t, "before they pair")
		// one number on both, a yes on each, and what each screen says then
		opened := time.Now()
		closes := islands.open(ctx, t)
		if window := closes.Sub(opened); window < 4*time.Minute || 6*time.Minute < window {
			t.Errorf("pairing stays open for %v, not five minutes", window)
		}
		terminal, pairing, number := islands.offer(ctx, t)
		privacy.Capture.AddSecret("pairing number", []byte(number))
		islands.apart(ctx, t, "before Sam confirms")
		if result := islands.confirm(ctx, t, pairing, true); !result.Ok {
			t.Fatalf("the phone's confirmation: %+v", result)
		}
		if ids := core.ConfigFollower().Client().VerifiedState().SidecarIds(); len(ids) != 1 {
			t.Errorf("the phone admitted the laptop before Sam confirmed there: %v", ids)
		}
		terminal.Answer("yes")
		words := terminal.Finish()
		if !strings.Contains(words, "paired with ") {
			t.Fatalf("the laptop does not say it is paired: %q", words)
		}
		closing.Screens().Showed(laptop.Name, "pairing", words)
		closing.Screens().Says(laptop.Name, "pairing", "paired with ")
		islands.awaitRow(ctx, t, "the pairing on the phone", func(row *sdk.SidecarPairing) bool {
			return row != nil && row.State == sidecar.IslandPairingPaired
		})
		if status := homeStorageStatus(ctx, t, phone.app); status.PairedCount != 1 || !status.HolderThis || status.Mode != string(sidecar.StorageModeIsland) || status.MigrationPending {
			t.Errorf("the paired phone's storage screen reads %+v", status)
		}

		// each admits the other for reach alone: no role, no key, no repo
		row := core.ConfigFollower().Client().VerifiedState().SidecarRow(laptop.Binding.SidecarId)
		if row == nil || row.GetRevokedAt() != 0 || row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED) {
			t.Errorf("the phone's island admits the laptop as %+v", row)
		}
		islands.storageStaysApart(ctx, t, laptopRepoId, phoneRepoId)

		if run.Chaos {
			// the laptop goes away and comes back, still paired
			laptop.Stop()
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
			if listed, err := laptop.run(ctx, "pair", "ls"); err != nil || !strings.Contains(listed, "\n    paired") {
				t.Errorf("the laptop's pairings after it started again: %q, %v", listed, err)
			}
			if row := islands.row(ctx, t); row == nil || row.State != sidecar.IslandPairingPaired {
				t.Errorf("the phone's pairing after the laptop started again: %+v", row)
			}
			run.AddFaults(1)
		}

		// one unpairing, on the phone, ends both directions at once
		userVariantResult(ctx, t, "unpair on the phone", func(callback sdk.SidecarResultCallback) { islands.pairings().Unpair(islands.laptopId, callback) })
		islands.awaitRow(ctx, t, "the laptop to take the unpairing", func(row *sdk.SidecarPairing) bool {
			return row != nil && row.State == sidecar.IslandPairingEnded && !row.HandOffPending
		})
		listed, err := laptop.run(ctx, "pair", "ls")
		if err != nil || !strings.Contains(listed, "unpaired by the other device, which is refused here") {
			t.Errorf("the laptop's pairings after the phone unpaired: %q, %v", listed, err)
		}
		if reach, err := core.IslandPairReach(ctx, laptop.Binding.SidecarId); err == nil {
			t.Errorf("the unpaired phone still reaches the laptop: %+v", reach)
		}
		unpairing := laptop.Terminal(ctx, t, "pair", "rm", islands.phoneId.String())
		unpairing.Await("[y/N] ")
		unpairing.Answer("yes")
		if words := unpairing.Finish(); !strings.Contains(words, "unpaired from ") {
			t.Errorf("the laptop's own unpairing says %q", words)
		}
		// no server learned of it
		islands.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)

		capture := world.World.T3().Net().Capture()
		closing.Plant(capture, "phone's note", note)
		closing.Plant(capture, "laptop's file", body)
		closing.Screens().Reads("phone", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "note", note)
		closing.Screens().Reads(laptop.Name, "notes", func(ctx context.Context) (string, error) { return clone.try(ctx, "show", "HEAD:notes.txt") })
		closing.Screens().Says(laptop.Name, "notes", body)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptop.Binding.SidecarId}, laptopRepoId)
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{islands.phoneId: "phone", laptop.Binding.SidecarId: laptop.Name},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(phoneRepoId.Bytes())), path: "note.txt",
				versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(note)}}}},
			statements: []string{"repo_create by phone", "sidecar_admit by phone", "sidecar_revoke by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A paired device reads no repo of the other's, and lists none.
func (self *home2Islands) storageStaysApart(ctx context.Context, t testing.TB, laptopRepoId sidecar.Id, phoneRepoId *sdk.Id) {
	t.Helper()
	core := self.world.Phone.app.Core()
	if core.ConfigFollower().Client().VerifiedState().Repo(laptopRepoId) != nil {
		t.Error("the paired phone lists the laptop's repo")
	}
	var content strings.Builder
	if _, err := core.EvsClient().Repo(laptopRepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "notes.txt", Fresh: true, NoWait: true}, &content); err == nil || content.Len() != 0 {
		t.Errorf("the paired phone opened the laptop's file: %q, %v", content.String(), err)
	}
	var read struct {
		Content string `json:"content"`
	}
	refusal, err := callUserStartSelectionMcp(ctx, self.laptop.s5NativeUr, self.laptop.dir, "evs_read",
		map[string]any{"repo": phoneRepoId.String(), "path": "note.txt"}, &read)
	if err != nil || refusal == nil || read.Content != "" {
		t.Errorf("the paired laptop opened the phone's note: %v %+v", err, refusal)
	}
	var repos json.RawMessage
	callHomeMcp(ctx, t, self.laptop, "evs_repos", map[string]any{}, &repos)
	if homeNames(string(repos), sidecar.Id(phoneRepoId.Bytes())) || !homeNames(string(repos), laptopRepoId) {
		t.Errorf("the paired laptop's repos are %s", repos)
	}
}

// api keeps no log, config or content of either island, so no row of a pairing.
func (self *home2Islands) serversHoldNothing(ctx context.Context, t testing.TB) {
	t.Helper()
	world := self.world
	if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
		t.Errorf("an island's content went to the hosted services: %+v", calls)
	}
	for _, path := range []string{"/network/config", "/network/statements"} {
		if calls := homeLogCallsPastQuestions(world.Ingress.Calls("", "api", path)); len(calls) != 0 {
			t.Errorf("a pairing went to api's %s: %+v", path, calls)
		}
	}
	if tip := world.HostedTip(ctx, t); tip != 0 {
		t.Errorf("api holds a log to %d", tip)
	}
}

// HOME-2's "the numbers differ, the window passes, or one side says no: nothing is admitted". Sam says the numbers
// differ on the phone, then on the laptop, then confirms on the laptop alone and lets the phone's window pass.
func TestE2eUserHome2NothingAdmitted(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	closing := newCaseClose(t, "HOME-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Laptop = true
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, closing.join)
		short := false
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
				if short {
					settings.Storage.Pairing.PairingOpenTimeout = home2ShortWindow
				}
			})
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		phone, laptop := world.Phone, world.Laptop
		islands := newHome2Islands(t, world)
		note := privacy.Capture.CanaryText("the phone's note")
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(repoId, "note.txt", []byte(note), "", callback)
		})

		// a device whose person did not open pairing is offered to nobody, and takes no offer
		if ids := islands.candidates(ctx, t); len(ids) != 0 {
			t.Errorf("the phone may pair with %q before Sam opened pairing on them", ids)
		}
		if _, err := tryHomeAnswer(ctx, func(callback connect.ApiCallback[*sdk.SidecarPairing]) {
			islands.pairings().Start(islands.laptopId, callback)
		}); err == nil ||
			!strings.Contains(err.Error(), "STORAGE_PAIR_") {
			t.Errorf("a pairing the laptop is not open for was answered %v", err)
		}

		// on the phone the numbers differ
		islands.open(ctx, t)
		terminal, pairing, _ := islands.offer(ctx, t)
		islands.confirm(ctx, t, pairing, false)
		islands.awaitRow(ctx, t, "the cancelled pairing on the phone", func(row *sdk.SidecarPairing) bool {
			return row == nil || row.State == sidecar.IslandPairingEnded
		})
		terminal.Answer("yes")
		if words, err := terminal.End(); err == nil || strings.Contains(words, "paired with ") {
			t.Errorf("the laptop confirmed a pairing the phone cancelled: %q, %v", words, err)
		} else {
			closing.Screens().Showed(laptop.Name, "cancelled pairing", words)
			closing.Screens().Says(laptop.Name, "cancelled pairing", "pairing")
		}
		islands.apart(ctx, t, "after the phone's no")

		// on the laptop they differ, after the phone's yes
		islands.open(ctx, t)
		terminal, pairing, _ = islands.offer(ctx, t)
		islands.confirm(ctx, t, pairing, true)
		terminal.Answer("no")
		// a no is answered as the refusal it is (§5.4's Confirm), and `ur` ends with an error
		if words, err := terminal.End(); err == nil || !strings.Contains(words, "STORAGE_PAIR_MISMATCH") || !strings.Contains(words, "cancelled on both devices") {
			t.Errorf("the laptop's no says %q, %v", words, err)
		}
		islands.awaitRow(ctx, t, "the laptop's no on the phone", func(row *sdk.SidecarPairing) bool {
			return row == nil || row.State == sidecar.IslandPairingEnded
		})
		islands.apart(ctx, t, "after the laptop's no")

		// one yes and no other, and the window passes. With chaos the app is killed inside it, which leaves nothing too.
		short = true
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app: %v", err)
		}
		phone.app = openUserHome2App(ctx, t, world)
		islands.open(ctx, t)
		terminal, pairing, _ = islands.offer(ctx, t)
		terminal.Answer("yes")
		if words := terminal.Finish(); !strings.Contains(words, "confirmed here; the pairing completes once the other device confirms") {
			t.Errorf("the laptop's lone yes says %q", words)
		}
		if run.Chaos {
			if err := phone.app.CloseAndWait(ctx); err != nil {
				t.Fatalf("close the app: %v", err)
			}
			phone.app = openUserHome2App(ctx, t, world)
			run.AddFaults(1)
		}
		islands.awaitRow(ctx, t, "the phone's window to pass", func(row *sdk.SidecarPairing) bool {
			return row == nil || row.State == sidecar.IslandPairingEnded
		})
		islands.apart(ctx, t, "after the window passed")
		// an app that was killed inside the window keeps nothing of the pairing, and says that it knows none
		refused := "STORAGE_PAIR_"
		if run.Chaos {
			refused = "STORAGE_REFUSED"
		}
		if late := islands.confirm(ctx, t, pairing, true); late.Ok || !strings.HasPrefix(late.Code, refused) {
			t.Errorf("a yes on the phone after its window is answered %+v", late)
		}
		islands.apart(ctx, t, "after the late yes")

		islands.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		core := phone.app.Core()
		closing.Plant(world.World.T3().Net().Capture(), "phone's note", note)
		closing.Screens().Reads("phone", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := core.EvsClient().Repo(sidecar.Id(repoId.Bytes())).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "note", note)
		closing.expect(&caseNetwork{
			// the two islands spoke through a relay to show Sam a number
			network: world.Network, client: core.ConfigFollower().Client(), community: true, reached: true,
			deviceNames: map[sidecar.Id]string{islands.phoneId: "phone"},
			files:       []*caseRepoFile{{repo: core.EvsClient().Repo(sidecar.Id(repoId.Bytes())), path: "note.txt", versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(note)}}}},
			statements:  []string{"repo_create by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The phone's app opened again on its own disk, unlocked and with its island standing.
func openUserHome2App(ctx context.Context, t testing.TB, world *userVariantWorld) *sdk.Sidecar {
	t.Helper()
	phone := world.Phone
	phone.app = world.Settings.OpenApp(t, phone)
	s12SdkResult(ctx, t, "unlock the app", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	world.StandPhone(ctx, t)
	return phone.app
}
