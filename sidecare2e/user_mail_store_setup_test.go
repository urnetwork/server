//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-2's setup of the network's store on Community, between the phone's app and a stock ur on the laptop.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAIL-2's store setup on Community (QD-2037, QD-2039). Sam's laptop runs the stock `ur` and receives the network's
// mail, and the phone's app offers it as the network's store only while the two are paired and the laptop's daemon
// answers a fresh question itself. Pairing makes no store, a refused confirmation makes none, and Sam's own does. That
// a phone or a desktop app that receives is never offered is TestE2eUserMail2Paired's; a wrong peer and a wrong nonce
// are TestMailStoreCandidatePairedService's, since no person can send one.
func TestE2eUserMail2StoreSetup(t *testing.T) {
	run := newUserVariantRun(t, "MAIL-2", userVariantStore)
	closing := newCaseClose(t, "MAIL-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Phone, settings.Laptop = false, true
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantMailWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		laptop := world.Laptop
		enableUserMail2Laptop(ctx, t, laptop)
		world.OpenPhone(ctx, t)
		phone, core := world.Phone.app, world.Phone.app.Core()
		islands := newHome2Islands(t, world)
		laptopId := laptop.Binding.SidecarId

		stores := func() (sidecar.Id, bool) {
			t.Helper()
			indexer, standing := core.ConfigFollower().Client().VerifiedState().StoreIndexer()
			return indexer.SidecarId, standing
		}
		offered := func() (*sidecar.MailStoreCandidate, *sdk.SidecarResult) {
			t.Helper()
			result := sidecarMailResult(ctx, t, phone.Storage().GetMailStoreReceiver)
			if !result.Ok {
				return nil, result
			}
			candidate := &sidecar.MailStoreCandidate{}
			if err := json.Unmarshal([]byte(result.Value), candidate); err != nil {
				t.Fatalf("the phone's offered store %q: %v", result.Value, err)
			}
			return candidate, result
		}
		choose := func(id *sdk.Id) *sdk.SidecarResult {
			t.Helper()
			return sidecarMailResult(ctx, t, func(callback sdk.SidecarResultCallback) { phone.Storage().SetMailStoreReceiver(id, callback) })
		}
		// The phone offers nothing, refuses the laptop even where Sam confirms what an earlier screen showed, and is
		// where it was.
		refuses := func(when string) {
			t.Helper()
			if candidate, result := offered(); candidate != nil || result.Value != "" {
				t.Errorf("%s the phone offers %+v", when, result)
			}
			if result := choose(islands.laptopId); result.Ok {
				t.Errorf("%s the phone made the laptop the network's store", when)
			}
			if id, standing := stores(); standing {
				t.Errorf("%s the network's store is %s", when, id)
			}
			if status := homeStorageStatus(ctx, t, phone); status.Mode != string(sidecar.StorageModeIsland) || !status.HolderThis || status.MigrationPending {
				t.Errorf("%s the phone's storage screen reads %+v", when, status)
			}
		}
		awaitOffer := func(when string) *sidecar.MailStoreCandidate {
			t.Helper()
			var candidate *sidecar.MailStoreCandidate
			var last *sdk.SidecarResult
			defer func() {
				if candidate == nil {
					t.Logf("%s the phone's last answer was %+v", when, last)
				}
			}()
			awaitPassiveVaultWithinT3(t, ctx, home2Notice, when+" the phone's offer of the laptop as the store", func(context.Context) (bool, error) {
				candidate, last = offered()
				return candidate != nil, nil
			})
			if candidate.SidecarId != laptopId || candidate.FreeBytes <= 0 {
				t.Fatalf("%s the phone offers %+v", when, last)
			}
			return candidate
		}

		if result := sidecarMailResult(ctx, t, phone.Storage().CanSetUpMailStore); !result.Ok {
			t.Fatalf("Sam's own phone has no store setup: %+v", result)
		}
		refuses("before the pairing")

		islands.open(ctx, t)
		terminal, pairing, number := islands.offer(ctx, t)
		closing.Plant(world.World.T3().Net().Capture(), "the pairing's number", number)
		closing.Screens().Showed("Sam's phone", "the pairing's number", number)
		refuses("before Sam confirms the pairing")
		if result := islands.confirm(ctx, t, pairing, true); !result.Ok {
			t.Fatalf("the phone's confirmation: %+v", result)
		}
		terminal.Answer("yes")
		if words := terminal.Finish(); !strings.Contains(words, "paired with ") {
			t.Fatalf("the laptop does not say it is paired: %q", words)
		}
		islands.awaitRow(ctx, t, "the pairing on the phone", func(row *sdk.SidecarPairing) bool {
			return row != nil && row.State == sidecar.IslandPairingPaired
		})

		// Paired, the laptop is offered with its free space, and is the store of nothing yet.
		candidate := awaitOffer("once paired")
		shown, err := json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed("Sam's phone", "the offered store", string(shown))
		closing.Screens().Says("Sam's phone", "the offered store", laptopId.String())
		if id, standing := stores(); standing {
			t.Errorf("the pairing or the offer made %s the network's store", id)
		}
		if row := core.ConfigFollower().Client().VerifiedState().SidecarRow(laptopId); row == nil || row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED) {
			t.Errorf("the phone's island admits the laptop as %+v", row)
		}
		// another device's id is no answer to what the screen showed
		if result := choose(phone.GetSidecarId()); result.Ok {
			t.Error("the phone made itself the store Sam was offered the laptop for")
		}
		if other, err := sdk.ParseId(sidecar.NewId().String()); err != nil {
			t.Fatal(err)
		} else if result := choose(other); result.Ok {
			t.Error("the phone made a device it does not know the network's store")
		}

		// The daemon stops after the offer: Sam's yes to it is asked of the laptop again, and refused.
		laptop.Stop()
		refuses("with the laptop's daemon stopped")
		laptop.Start(ctx, t)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
		awaitOffer("with the daemon back")
		if run.Chaos {
			// one of the two loses its network, where the phone offers nothing, and gets it back
			away := []string{userVariantPhone, laptop.Name}[run.Seed%2]
			world.Ingress.SetOffline(away, true)
			refuses("with the " + away + " off the network")
			world.Ingress.SetOffline(away, false)
			awaitOffer("with the " + away + " back on the network")
			run.AddFaults(1)
		}

		// Sam confirms, and the log names the laptop as the network's store. The phone's island is that store in place, held
		// there until the laptop takes it over, and its pairing is retired (DESIGN.md 7.9, network and retire).
		if result := choose(islands.laptopId); !result.Ok {
			t.Fatalf("make the offered laptop the network's store: %+v", result)
		}
		awaitPassiveVaultWithinT3(t, ctx, home2Notice, "the phone's log to name the laptop as the store", func(context.Context) (bool, error) {
			id, standing := stores()
			return standing && id == laptopId, nil
		})
		islands.awaitRow(ctx, t, "the store's naming to retire the phone's pairing", func(row *sdk.SidecarPairing) bool {
			return row != nil && row.State == sidecar.IslandPairingRetired
		})
		if status := homeStorageStatus(ctx, t, phone); status.Mode != string(sidecar.StorageModeNetwork) || !status.HolderThis || status.PairedCount != 0 {
			t.Errorf("after the setup the phone's storage screen reads %+v", status)
		}
		if result := sidecarMailResult(ctx, t, phone.Storage().CanSetUpMailStore); result.Ok {
			t.Error("the phone offers a store setup to a network that has its store")
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d of two islands", tip)
		}

		closing.leaveOut("the case moves no message, no file and no money", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
		closing.leaveOut("each step reads the phone's verified log for the store it names and the laptop it admits", sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptopId, islands.phoneId})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Turns mail on at the laptop's terminal and waits until its receiver listens. A shipped laptop serves its first key only
// once the key's record is two of its 300 s TTLs old, so it says "starting" for ten minutes, and when mail comes in: what a
// store setup asks of the laptop is its listing and its answer over the pairing, and neither waits for a message from the internet.
func enableUserMail2Laptop(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	terminal := native.Terminal(ctx, t, "mail", "enable")
	terminal.Await("Turn mail on for your network?")
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	if words := terminal.Finish(); !strings.Contains(words, "mail is on for the network") {
		t.Fatalf("ur mail enable does not say mail is on: %q", words)
	}
	userRecoveryWait(ctx, t, "the "+native.Name+"'s receiver to listen", func() (bool, error) {
		shown, err := native.run(ctx, "mail", "status")
		if err != nil {
			return false, err
		}
		listens := slices.ContainsFunc([]string{"starting\n", "starting: mail comes in from ", "receiving until "}, func(words string) bool {
			return strings.Contains(shown, "receiver:   "+words)
		})
		return listens && strings.Contains(shown, "mail:       on"), fmt.Errorf("ur mail status shows %q", shown)
	})
}
