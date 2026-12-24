//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The mail of HOME-1 and HOME-2: a message from the internet comes to Sam's laptop, whose island holds her mailbox. The
// laptop here is its desktop app with a core of its own, as in HOME-9. A stock `ur` serves a new mail key ten minutes
// after it posted it (DESIGN.md 15.5), and a P0 case ends within five, so these do not show one receiving.
package sidecare2e

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/sidecar"
)

// The mail homes of HOME-1 and HOME-2: an island, with the mail host of a shop outside that writes to Sam.
func home1MailSettings() *userHome9Settings {
	settings := defaultUserHome9Settings(userVariantIsland)
	settings.Senders = true
	return settings
}

// HOME-1's "receives mail", and "everything Sam made still opens" of it with the cable out. No server holds her mailbox.
func TestE2eUserHome1ReceivesMail(t *testing.T) {
	run := newUserVariantRun(t, "HOME-1", userVariantIsland)
	closing := newCaseClose(t, "HOME-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		home := newUserHome9(t, run, closing, home1MailSettings())
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		home.route(t, home.Address)
		// with chaos the edge her laptop listens on starts again before the letter comes
		restartBwEdge(t, run, home.World)
		letter := home.shopWrites(t, "the letter", home.Address)
		home.shopDelivers(t, letter)
		home.reads(t, laptop, letter)

		home.sleep(t, laptop)
		home.reads(t, laptop, letter)
		home.wake(t, laptop)
		home.requireInbox(t, laptop)
		closing.keepsItsOwnStore(home.Network, []sidecar.Id{laptop.sidecarId}, home.row(t, laptop, userHome9Inbox, letter.Subject).RepoId)
		if status := homeStorageStatus(ctx, t, laptop.app); status.Mode != string(sidecar.StorageModeIsland) || !status.HolderThis || status.CapByteCount != 0 || status.StoreByteCount <= 0 {
			t.Errorf("the laptop's storage screen reads %+v", status)
		}
		home.closes(t, laptop)
		home.finish(t, []*bwApp{laptop}, home.mailOn(laptop))
	})
}

// HOME-2's "reads the laptop's mail": Sam's phone shows none of it until she pairs the two, then what came before and
// what comes after, and none again once she has unpaired them on the phone.
func TestE2eUserHome2ReadsLaptopMail(t *testing.T) {
	run := newUserVariantRun(t, "HOME-2", userVariantIsland)
	closing := newCaseClose(t, "HOME-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		home := newUserHome9(t, run, closing, home1MailSettings())
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		home.route(t, home.Address)
		first := home.shopWrites(t, "the first letter", home.Address)
		home.shopDelivers(t, first)
		home.reads(t, laptop, first)

		phone := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, false)
		home.standIsland(t, phone)
		home.awaitPlace(t, phone, sdk.SidecarMailPlaceElsewhere, true, "Mail is on "+userHome9Laptop)
		home.requireElsewhere(t, phone)

		home.pair(t, phone, laptop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		home.reads(t, phone, first)
		// with chaos the edge the laptop listens on starts again while they are paired
		restartBwEdge(t, run, home.World)
		second := home.shopWrites(t, "the second letter", home.Address)
		home.shopDelivers(t, second)
		home.reads(t, phone, second)
		home.requireInbox(t, phone)

		laptopId, err := sdk.ParseId(laptop.sidecarId.String())
		if err != nil {
			t.Fatal(err)
		}
		if result := homeAnswer(ctx, t, "unpair on the phone", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
			phone.app.Storage().Pairings().Unpair(laptopId, callback)
		}); !result.Ok {
			t.Fatalf("unpair on the phone: %+v", result)
		}
		awaitUserHomePairing(ctx, t, phone.userSdkPhone, laptop.sidecarId, sidecar.IslandPairingEnded)
		home.awaitPlace(t, phone, sdk.SidecarMailPlaceElsewhere, true, "Mail is on "+userHome9Laptop)
		home.requireElsewhere(t, phone)
		home.requireInbox(t, laptop)
		home.closes(t, laptop)
		// the unpairing is in the phone's own log; the laptop, told of it, refuses the phone
		home.finish(t, []*bwApp{laptop, phone}, append(home.mailOn(laptop), "sidecar_admit by "+laptop.Name))
	})
}
