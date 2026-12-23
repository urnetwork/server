//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4's addresses and mailbox: two devices of Sam's each received his mail for a while, and his move merges what
// the two both have (FS-132, FS-133; the world is HOME-9's, user_home_mail_variant_test.go).
package sidecare2e

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The two mailboxes of HOME-4: Sam's phone received his mail first. While it was away he made his computer the receiver,
// and once it was back, with the computer's app closed, it received again. So each holds letters the other has not, one of
// them older and one newer than the computer's, and each made his address by itself. The computer becomes the store, he
// joins the phone and moves its island in, and merges what the two both have: there is one mailbox, which shows every
// letter once and in the order they came, on both devices, and both addresses take mail.
func TestE2eUserHome4MailMerges(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders = true
		// a device that waits for the one that receives looks for it again within seconds
		settings.AdjustMail = func(_ string, mail *sidecar.MailSettings) {
			mail.Community = sidecar.DefaultMailCommunitySettings()
			mail.Community.SettleInterval, mail.Community.RelistInterval = time.Second, 5*time.Second
		}
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		order := []*userHome9Letter{}
		arrives := func(what string, to string, receiver *bwApp) {
			t.Helper()
			home.Receiver = receiver
			home.route(t, to)
			letter := home.shopWrites(t, what, to)
			home.shopDelivers(t, letter)
			home.reads(t, receiver, letter)
			order = append(order, letter)
		}

		phone := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, true)
		home.receiveOn(t, phone)
		const orders = "orders"
		ordersAddress := phone.MakeAddress(ctx, t, orders)
		arrives("the first letter", home.Address, phone)

		// the phone is away, and he has his computer receive in its place, with his address made there again
		home.sleep(t, phone)
		desktop := home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, true)
		home.standIsland(t, desktop)
		home.await(ctx, t, "the computer to receive in the phone's place", func() error {
			if result := sidecarMailResult(ctx, t, desktop.app.GetMail().ReceiveNetworkMailHere); !result.Ok {
				return fmt.Errorf("it says %+v", result)
			}
			return nil
		})
		if again := desktop.MakeAddress(ctx, t, home.settings.LocalPart); again != home.Address {
			t.Fatalf("the computer made %s, not %s again", again, home.Address)
		}
		desktop.awaitServing(ctx, t)
		arrives("the second letter", home.Address, desktop)

		// the computer's app is closed, and the phone, back again, receives. Open again, the computer leaves it to the phone
		if err := closing.Surprises().Expect("the computer's receiver stays listed after its app has closed, and lists itself again as the app opens, until it leaves the mail to the phone: each device that lists two says so at every look, 5 seconds apart here",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventMailReceiverAlarm)+`\b`, 1, 24); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("the computer's app, open again, may hear the phone a moment before it provides its modes; it refuses that contract, says so, and takes it once it does",
			sidecartest.CaseSurpriseError, `Contract verification failed|exit contract verification failed \(Service\)`, 0, 12); err != nil {
			t.Fatal(err)
		}
		desktop.Stop(ctx, t)
		home.wake(t, phone)
		arrives("the third letter", home.Address, phone)
		desktop.openAgain(ctx, t)
		home.awaitListener(t, phone, phone, desktop)
		for device, count := range map[*bwApp]int{phone: 2, desktop: 1} {
			if held := device.Messages(ctx, t, "inbox"); len(held) != count {
				t.Errorf("before the move the %s holds %d letters, not %d", device.Name, len(held), count)
			}
		}

		// the computer is the store, and he moves the phone's island there
		desktop.becomeStore(ctx, t)
		desktop.admit(ctx, t, phone)
		home.await(ctx, t, "the phone's word that its storage waits to move", func() error {
			if bar := home3Bar(ctx, t, phone.app); bar.Kind != "waiting" {
				return fmt.Errorf("its bar reads %+v", bar)
			}
			return nil
		})
		migration := moveFeatAppNamed(ctx, t, phone.app, phone.Name, sidecar.SidecarMigrationMerge)
		closing.Screens().Showed(phone.Name, "its move", migration.State)
		closing.Screens().Says(phone.Name, "its move", "done")
		merged := map[string]int{}
		statements := append(home.mailOn(desktop), "indexer_set by "+desktop.Name, "sidecar_admit by "+desktop.Name)
		for index := range migration.Repos.Len() {
			repo := migration.Repos.Get(index)
			if repo.ClashId != nil && repo.Kind != protocol.RepoKind_REPO_KIND_CONFIG.String() {
				merged[repo.Kind] += 1
				if repo.Vault {
					// his vault goes into the one the computer has of him, for which the phone makes itself an admin of it
					statements = append(statements, "repo_admin by "+phone.Name)
				}
			}
			t.Logf("the move's repo %d is a %s, clashing %t", index, repo.Kind, repo.ClashId != nil)
		}
		for _, kind := range []protocol.RepoKind{protocol.RepoKind_REPO_KIND_MAILCFG, protocol.RepoKind_REPO_KIND_MAILBOX} {
			if merged[kind.String()] != 1 {
				t.Errorf("the move merged %d of %s", merged[kind.String()], kind)
			}
		}

		// one mailbox at the computer, for both of his addresses
		home.Receiver = desktop
		desktop.awaitServing(ctx, t)
		home.awaitListener(t, desktop, phone, desktop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlaceStore, false, "")
		restartBwEdge(t, run, home.World)
		arrives("the fourth letter", home.Address, desktop)
		arrives("the letter to the other address", ordersAddress, desktop)
		for _, device := range []*bwApp{desktop, phone} {
			for _, letter := range order {
				home.reads(t, device, letter)
			}
			home.requireInbox(t, device)
			shown := device.Messages(ctx, t, "inbox")
			slices.Reverse(shown)
			for index, message := range shown {
				if index < len(order) && message.Subject != order[index].Subject {
					t.Errorf("letter %d of the %s's inbox is %q, not %q: the letters are not in the order they came", index+1, device.Name, message.Subject, order[index].Subject)
				}
				if 0 < index && message.TimeMillis < shown[index-1].TimeMillis {
					t.Errorf("letter %d of the %s's inbox came before the one it follows", index+1, device.Name)
				}
			}
		}
		home.closes(t, desktop, phone)
		home.finish(t, []*bwApp{desktop, phone}, statements)
	})
}
