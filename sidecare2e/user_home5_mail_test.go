//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-5's mail (INTEGRATION.md): what a sender hears while the store is full, and that its own retry then brings the
// message once.

package sidecare2e

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// HOME-5, mail while the store is full: the device that holds the store takes Dana's mail, on store her NAS and on island
// her phone. Photos fill the store while one message is on its way, and it stays full for the next try. The sender is
// told each time to come back later, and once there is room its own retry brings the message, once.
func TestE2eUserHome5MailWaitsWhileFull(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "HOME-5", userVariantStore, userVariantIsland)
	closing := newCaseClose(t, "HOME-5", nil)
	closing.leaveOut("the case lists the mailbox after each delivery and counts every message in it", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("TestE2eUserHome5 holds the signed log of the same devices, and mail that arrives signs nothing", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Blocks, settings.Laptop = userMailWorldBlocks(), false
		settings.PhoneComponents = append(settings.PhoneComponents, sdk.SidecarComponentMail)
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		}, closing.join)
		mailSettings := DefaultWorldMailSettings()
		var world *userVariantWorld
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			receives, err := world.World.deviceMailSettings(userVariantPhone, true, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			app, err := sdk.NewSidecarLocalWithMailForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func() *sidecar.MailSettings { return receives })
			if err != nil {
				t.Fatalf("open the phone's app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world = newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)

		// 1. Dana's address takes mail from the internet on the device that holds her store, and she reads it on her phone.
		holder, address := "phone", ""
		var holds *sdk.Sidecar
		if run.Variant == userVariantStore {
			store := &userMailStore{userVariantWorld: world, setting: &userMailStoreCase{
				name: "HOME-5", variant: userVariantStore, home: &userMailHomeSettings{Receives: true},
			}}
			store.openHome(ctx, t)
			phone, closePhone := store.home.openPhone(ctx, t, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
			defer closePhone()
			world.Phone, mailSettings = phone, store.home.settings
			holder, holds, address = "nas", store.keeper.app, store.home.address
			world.NameDevice(ctx, t, holds.Core().Identity().SidecarId, holder)
			closing.keepsItsOwnStore(world.Network, store.sidecarIds)
		} else {
			world.OpenDevices(ctx, t)
			openUserMailVault(ctx, t, "Dana's phone", world.Network.MemberId(), world.Phone.app.Core())
			world.AllowMail(ctx, t)
			if err := world.World.VerifyNetwork(ctx, &WorldNetwork{T3Network: world.Network}, false, nil); err != nil {
				t.Fatal(err)
			}
			holds = world.Phone.app
			address = makeUserStart1Address(ctx, t, holds, "dana")
			// making the address brings a gate of its own, and the receiver opens only behind the phone's
			_, ungate := gateUserDecPhone(ctx, t, holds.Core())
			defer ungate()
			closing.keepsItsOwnStore(world.Network, []sidecar.Id{holds.Core().Identity().SidecarId})
		}
		app := world.Phone.app
		world.NameDevice(ctx, t, app.Core().Identity().SidecarId, "phone")
		client, err := app.Core().Mail()
		if err != nil {
			t.Fatal(err)
		}
		reader := sidecart3.NewT3AppDevice(world.Network, "phone", nil, app.Core())
		if run.Variant == userVariantIsland {
			if _, err := world.World.AwaitMailReceiver(ctx, reader, client, mailSettings); err != nil {
				t.Fatal(err)
			}
		}
		key, err := holds.Core().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spkiSha256 := key.SpkiSha256()
		_, domain, _ := strings.Cut(address, "@")
		dns, err := world.World.AwaitMailDns(ctx, domain, [][]byte{spkiSha256[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sender := world.World.dnssec.sender
		mta := *mailSettings
		mta.SenderAddress, mta.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
		message := func(label string, subject string, body string) home9MailMessage {
			return newHome9MailMessage(t, ctx, sender, dns, sender.Address("neighbor"), address, label, subject, body)
		}
		read := func(sent home9MailMessage) {
			t.Helper()
			got := readHome9MailMessage(t, ctx, world.World, reader, client, sent, &mta)
			closing.Screens().Showed("phone", "message", got.Read.Entry.GetSubject()+"\n"+got.Read.Text)
		}
		first := message("before", "Rehearsal at seven", privacy.Canary("mail before"))
		if err := world.World.AwaitMailDelivery(ctx, first.delivery, &mta); err != nil {
			t.Fatal(err)
		}
		read(first)
		requireHome9Inbox(t, ctx, client, first.subject)

		// 2. The store has room when the next message's recipient is accepted, and none when its body arrives.
		journey := newUserHome5Journey(world, run, closing)
		journey.repoId = journey.makeRepo(ctx, t, privacy.Capture.CanaryText("photos repo name"))
		journey.saved(ctx, t, journey.repoId, "photo-1.bin")
		journey.awaitFull(ctx, t, false, holder)
		setCap := func(byteCount int64) {
			t.Helper()
			userVariantResult(ctx, t, "cap Dana's store", func(callback sdk.SidecarResultCallback) { holds.Storage().SetCap(byteCount, callback) })
		}
		setCap(userHome5Status(ctx, t, holds).StoreByteCount + userHome5RoomByteCount)
		waits := message("while-full", "The hall is free on Friday", privacy.Canary("mail while full"))
		during := *waits.delivery
		during.AfterRcpt = func() error {
			journey.saved(ctx, t, journey.repoId, "photo-2.bin")
			if result := journey.save(ctx, t, journey.repoId, "photo-3.bin", userHome5Content(run.Seed, "one too many")); result.Ok || result.Code != "EVS_QUOTA_LIMIT" {
				t.Fatalf("the photo past the cap was answered %+v", result)
			}
			if status := userHome5Status(ctx, t, holds); !status.Full || !status.HolderThis {
				t.Fatalf("past its cap the device that holds the store shows %+v", status)
			}
			return nil
		}
		err = world.World.DeliverMail(ctx, &during, &mta)
		if reply := mailSmtpReplyOf(err); reply == nil || reply.Code/100 != 4 || !strings.HasPrefix(err.Error(), "the DATA's end:") {
			t.Fatalf("a store that filled as the message came answered %v", err)
		}
		journey.awaitFull(ctx, t, true, holder)
		requireHome9Inbox(t, ctx, client, first.subject)

		// 3. The sender's next try is told so before it sends anything.
		if run.Chaos {
			if err := world.World.Restart(WorldBlockMxedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		var refused error
		if err := controlPlaneAwait(ctx, userHome5FullLimit, mta.RetryInterval, func() (bool, error) {
			refused = world.World.DeliverMail(ctx, waits.delivery, &mta)
			if refused == nil {
				return false, fmt.Errorf("a full store took the message")
			}
			reply := mailSmtpReplyOf(refused)
			return reply != nil && reply.Code == 452 && strings.HasPrefix(reply.Msg, "4.2.2 ") && strings.HasPrefix(refused.Error(), "RCPT:"), nil
		}); err != nil {
			t.Fatalf("the sender was not told the mailbox is full: %v (%v)", err, refused)
		}
		requireHome9Inbox(t, ctx, client, first.subject)
		closing.Screens().Showed("phone", "storage", "Storage full on "+journey.status(ctx, t).Holder)
		closing.Screens().Says("phone", "storage", "Storage full on "+holder)

		// 4. Dana makes room, and the sender's own retry brings the message.
		setCap(0)
		journey.awaitFull(ctx, t, false, holder)
		if err := world.World.AwaitMailDelivery(ctx, waits.delivery, &mta); err != nil {
			t.Fatal(err)
		}
		read(waits)
		read(first)
		requireHome9Inbox(t, ctx, client, first.subject, waits.subject)
		for index, name := range []string{"photo-1.bin", "photo-2.bin"} {
			file := userFindRead(ctx, t, app.GetEvs(), journey.repoId, name, 0)
			if !bytes.Equal(file.Data, journey.landed[journey.repoId.String()+"/"+name][0]) {
				t.Fatalf("photo %d is not what the phone saved", index+1)
			}
		}
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}
