//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// HOME-5, mail while the store is full: Dana's phone takes mail for her address and keeps it in the store her NAS holds,
// on island in its own. The store fills while one message is on its way and stays full for the next try. The sender is
// told each time to come back later, and once there is room its own retry brings the message, once.
func TestE2eUserHome5MailWaitsWhileFull(t *testing.T) {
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
			app, err := sdk.NewSidecarLocalWithMailForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, receives)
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
		world.OpenDevices(ctx, t)
		world.AllowMail(ctx, t)
		if err := world.World.VerifyNetwork(ctx, &WorldNetwork{T3Network: world.Network}, false, nil); err != nil {
			t.Fatal(err)
		}
		app, holder := world.Phone.app, "phone"
		world.NameDevice(ctx, t, app.Core().Identity().SidecarId, "phone")
		if world.Nas != nil {
			holder = "nas"
			world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas")
		}

		// 1. Dana's address takes mail from the internet on her phone.
		address := makeUserStart1Address(ctx, t, app, "dana")
		client, err := app.Core().Mail()
		if err != nil {
			t.Fatal(err)
		}
		// the world's mail helpers take a device for its name
		reader := &sidecart3.T3Device{T3Sidecar: &sidecart3.T3Sidecar{Name: "phone"}}
		if _, err := world.World.AwaitMailReceiver(ctx, reader, client, mailSettings); err != nil {
			t.Fatal(err)
		}
		key, err := app.Core().TlsDeviceKey()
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
		before := journey.awaitFull(ctx, t, false, holder)
		setCap := func(byteCount int64) {
			t.Helper()
			if world.Nas == nil {
				userVariantResult(ctx, t, "cap the phone's store", func(callback sdk.SidecarResultCallback) { app.Storage().SetCap(byteCount, callback) })
				return
			}
			if byteCount == 0 {
				capUserHome5Nas(ctx, t, world.Nas, "none", "cap lifted")
				return
			}
			capUserHome5Nas(ctx, t, world.Nas, fmt.Sprintf("%dB", byteCount), "capped at ")
		}
		stored := before.StoreByteCount
		if world.Nas != nil {
			state, _ := userHome5NasStatus(ctx, t, world.Nas)
			stored = state.StoreBytes
		}
		setCap(stored + userHome5RoomByteCount)
		waits := message("while-full", "The hall is free on Friday", privacy.Canary("mail while full"))
		during := *waits.delivery
		during.AfterRcpt = func() error {
			journey.saved(ctx, t, journey.repoId, "photo-2.bin")
			journey.awaitFull(ctx, t, true, holder)
			return nil
		}
		err = world.World.DeliverMail(ctx, &during, &mta)
		if reply := mailSmtpReplyOf(err); reply == nil || reply.Code/100 != 4 || !strings.HasPrefix(err.Error(), "the DATA's end:") {
			t.Fatalf("a store that filled as the message came answered %v", err)
		}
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
