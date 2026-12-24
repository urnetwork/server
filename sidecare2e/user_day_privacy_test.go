//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-3 follows one free-tier account through the real mail receiver, burner,
// local spam filter, signed private socket and fresh SDK recovery. The NAS
// object protocol and removable-media handoff use the existing test fixtures.
// Mail and authorization still use the private hosted stack in this slice.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's old phone reads the burner and the NAS file before losing its profile.
// A fresh signed-in SDK phone recovers with the same words that open Sam's
// encrypted export and verifies the old profile's signed retirement. Sam's network is from before entry 23's move, so
// the hosted store still holds what its free plan made there: TestE2eUserDay3 is the month of one made since, whose
// store is Sam's own NAS. With chaos api refuses the entry that starts the recovery or the one that retires the old phone,
// or its answer is lost.
func TestE2eUserDay3PrivateMailAndNasRecovery(t *testing.T) {
	run := newUserVariantRun(t, "DAY-3", "default")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "DAY-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// The MX router uses wall time. The recovery clock below only moves
		// the hosted config sequencer and the recovering device.
		mxStartedAt := time.Now()
		mxDialer := make(chan *sidecar.SocketEdgeDialer, 1)
		world, space, clock := newUserRecoveryWorld(t, func(settings *WorldSettings) {
			settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
			settings.mailWakeDialReady = mxDialer
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		stopEffects := worldRunConfigLogEffects(world.T3().Context())
		defer stopEffects()
		capture := world.T3().Net().Capture()
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		private := func(name string) string {
			value := "day-three-" + sidecar.NewId().String()
			capture.Forbid(name, []byte(value))
			return value
		}
		network, err := world.AddNetworkBeforeMove(ctx, "sam-private-month", 3, nil)
		if err != nil {
			world.FailProgress(t, "enroll Sam's NAS and first phone", err, nil)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the privacy journey must run on the free tier, got %s", tier)
		}
		laptop, oldPhone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		lost := oldPhone.Sidecar().Identity()
		nasId := nas.Sidecar().Identity().SidecarId
		laptopId := laptop.Sidecar().Identity().SidecarId
		smoke := defaultWorldSmokeSettings()
		if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		data := configureUserHomeStore(ctx, t, world, network, laptop, oldPhone, nas)
		grants := []string{
			smoke.Mail.AclGrants[0],
			fmt.Sprintf(`{"src":["sidecar:%s"],"dst":["sock:smtp/25/mx","sock:%s"],"allow":["listen"]}`, nasId, userHomeStoreSocket),
			fmt.Sprintf(`{"src":["sidecar:%s","sidecar:%s"],"dst":["sock:%s"],"allow":["dial"]}`, laptopId, lost.SidecarId, userHomeStoreSocket),
			fmt.Sprintf(`{"src":["sidecar:%s"],"dst":["sock:share/*"],"allow":["listen"]}`, lost.SidecarId),
			fmt.Sprintf(`{"src":["sidecar:%s"],"dst":["sock:share/*"],"allow":["dial"]}`, laptopId),
		}
		if _, err := world.SaveAclPolicy(ctx, network, laptop, worldAclPolicy(grants...)); err != nil {
			t.Fatal(err)
		}

		// The last enrolled device is the real receiver, so the same NAS
		// handles the SMTP session and the private file socket below.
		smoke.Mail.Alias = "daythree"
		smoke.Mail.Subject = "Sam's private inbox introduction " + private("regular subject")
		smoke.Mail.Body = "Account receipt " + private("regular message")
		mailbox := worldSmokeMailInbound(t, world, smoke, network)
		nasMail, err := nas.Sidecar().Mail()
		if err != nil {
			t.Fatal(err)
		}
		oldMail, err := world.StartMail(ctx, oldPhone, false, smoke.Mail.Mail)
		if err != nil {
			t.Fatal(err)
		}
		spki, err := worldTlsKeySpkiSha256(nas)
		if err != nil {
			t.Fatal(err)
		}
		burner := func(site string) (*sidecar.MailBurnerCreated, *WorldMailDns) {
			t.Helper()
			created, err := mailbox.Mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
			if err != nil || created == nil || created.Info == nil || !created.Info.Granted || created.EntryId == (sidecar.Id{}) {
				t.Fatalf("create Sam's burner for the synthetic site: %v", err)
			}
			_, domain, ok := strings.Cut(created.Address, "@")
			if !ok {
				t.Fatal("the burner has no mail domain")
			}
			route, err := world.AwaitMailDns(ctx, domain, [][]byte{spki}, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Wildcard DNS can be ready before the receiver follows the
			// signed mailcfg write. Wait for each device's live record before
			// making the sender's single acceptance attempt.
			userRecoveryWait(ctx, t, "the NAS and original phone's signed live burner", func() (bool, error) {
				for _, mail := range []*sidecar.MailClient{nasMail, oldMail} {
					burners, err := mail.Burners(ctx)
					if err != nil {
						return false, err
					}
					if !slices.ContainsFunc(burners, func(held *sidecar.MailBurnerInfo) bool {
						return held.Label == created.Label && held.State == protocol.MailBurnerState_MAIL_BURNER_LIVE &&
							held.Granted && held.MailboxRepoId == mailbox.MailboxId && held.CreatorSidecarId == laptopId
					}) {
						return false, nil
					}
				}
				return true, nil
			})
			return created, route
		}
		retiring, retiringRoute := burner("https://notebook-shelf.example/" + private("old private signup name"))
		keeper, keeperRoute := burner("https://seed-shelf.example/" + private("new private signup name"))
		if retiring.Address == keeper.Address || retiring.EntryId == keeper.EntryId {
			t.Fatal("the synthetic sites reused the same address or vault entry")
		}
		password := private("saved site credential")
		label := private("saved account name")
		if _, err := mailbox.Mail.UpdateVaultEntry(ctx, &sidecar.MailVaultEntryUpdate{EntryId: keeper.EntryId, Title: &label, Password: &password}); err != nil {
			t.Fatal(err)
		}
		mailSettings := smoke.Mail.Mail
		const from = "signup@seed-shelf.example"
		deliver := func(phase string, route *WorldMailDns, address, subject, messageId, body string) {
			t.Helper()
			t.Logf("deliver %s through the NAS receiver", phase)
			deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
				Dns: route, From: from, To: []string{address},
				Message: worldMailMessageBytes(from, address, subject, messageId, body),
			}, mailSettings)
		}
		const verification = "583902"
		const verificationId = "verification@seed-shelf.example"
		verificationSubject := "Verify the seed shelf account " + private("signup subject")
		verificationBody := "Your verification code is " + verification + ". " + private("signup message")
		deliver("the signup verification", keeperRoute, keeper.Address, verificationSubject, verificationId, verificationBody)
		original, err := world.AwaitMailMessage(ctx, oldPhone, oldMail, verificationSubject, nil, mailSettings)
		if err != nil || original.Read.RepoId != mailbox.MailboxId || strings.TrimSpace(original.Read.Text) != verificationBody {
			t.Fatalf("the original phone did not read its burner delivery from Sam's mailbox: %v", err)
		}
		codeAccepted := false
		codes, err := oldMail.OneTimeCodes(ctx, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		for _, code := range codes {
			if code.Code == verification && code.Address == keeper.Address && bytes.Equal(code.MessageId.Bytes(), original.Entry.Entry.GetId()) {
				codeAccepted = true // the synthetic site's verification criterion
			}
		}
		if !codeAccepted {
			t.Fatal("the first phone could not verify the signup using its mail code")
		}
		originalRead := userDayPrivacyMailRead(t, original)
		oldEntry, err := oldMail.VaultEntry(ctx, keeper.EntryId)
		if err != nil || oldEntry.GetPassword() != password || oldEntry.GetTitle() != label {
			t.Fatalf("the original phone did not open the same signup entry: %v", err)
		}

		const outgoingId = "old-order@seed-shelf.example"
		const oldReceiptBody = "The old store's receipt."
		oldSubject := "An order at the other store " + private("retiring address subject")
		deliver("the receipt before the burner is retired", retiringRoute, retiring.Address, oldSubject, outgoingId, oldReceiptBody)
		oldReceipt, err := world.AwaitMailMessage(ctx, oldPhone, oldMail, oldSubject, nil, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		replySubject := "Sam saved a reply " + private("reply subject")
		replyText := "A private copy of the reply " + private("reply text")
		// This is the real same-network reply route. The free fixture does
		// not run the paid outside sending leg.
		reply, err := mailbox.Mail.Reply(ctx, &sidecar.MailReplyArgs{
			From: retiring.Address, To: []string{mailbox.Address}, Subject: replySubject, Text: replyText, InReplyTo: outgoingId,
		})
		if err != nil || reply == nil || len(reply.Recipients) != 1 || reply.Recipients[0].Outcome != sidecar.MailSendDelivered {
			t.Fatalf("Sam's private reply did not take the local delivery route: %v", err)
		}
		replyCopy, err := world.AwaitMailMessage(ctx, oldPhone, oldMail, replySubject, nil, mailSettings)
		if err != nil || replyCopy.Read.RepoId != mailbox.MailboxId || strings.TrimSpace(replyCopy.Read.Text) != replyText {
			t.Fatalf("Sam's old phone did not read the private reply: %v", err)
		}
		replyRead := userDayPrivacyMailRead(t, replyCopy)
		if err := mailbox.Mail.Burn(ctx, retiring.Address); err != nil {
			t.Fatal(err)
		}
		requireOfflineMailBurnObserved(t, ctx, nasMail, retiring.Label, mailSettings)
		checkBurnerRcptRefused(ctx, t, world, &WorldMailDelivery{
			Dns: retiringRoute, From: from, To: []string{retiring.Address},
			Message: worldMailMessageBytes(from, retiring.Address, "This retired burner is closed", "closed@seed-shelf.example", "Unexpected mail."),
		}, mailSettings)

		sender := world.dnssec.sender
		spamFrom := sender.Address("day-three-spam")
		spamSubject := "A synthetic solicitation " + private("spam subject")
		spamBody := "An unwanted solicitation " + private("spam text")
		spamMessage, err := sender.Message(ctx, worldSenderDmarcFail, spamFrom, keeper.Address, spamSubject, "junk@"+sender.Domain(), spamBody)
		if err != nil {
			t.Fatal(err)
		}
		spamSettings := *mailSettings
		spamSettings.SenderAddress = sender.Source(worldSenderDmarcFail)
		spamSettings.SenderHelo = sender.settings.MtaHost
		t.Log("deliver the synthetic spam sample to the live burner")
		deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{Dns: keeperRoute, From: spamFrom, To: []string{keeper.Address}, Message: spamMessage}, &spamSettings)
		spam, err := world.AwaitMailMessage(ctx, oldPhone, oldMail, spamSubject, nil, mailSettings)
		if err != nil || !spam.Read.Spam || !spam.Entry.Spam || spam.Entry.Entry.GetSpamScore() != 1000 ||
			spam.Entry.Entry.GetAuthResults().GetDmarc() != protocol.DmarcVerdict_DMARC_FAIL {
			t.Fatalf("the on-device mail filter did not file the authenticated spam verdict: %v", err)
		}
		spamRead := userDayPrivacyMailRead(t, spam)
		t.Log("Sam's original phone verified a burner signup, kept a private reply and classified spam from the receiver's sealed evidence")
		// The synthetic sender changes one exact line after signing this sample.
		spamText := spamBody + "\n" + sender.settings.ChangedBodyLine
		if spam.Read.RepoId != mailbox.MailboxId || spam.Read.Entry.GetAddress() != keeper.Address ||
			spam.Read.Trust != sidecar.MailTrustUntrusted || strings.TrimSuffix(spam.Read.Text, "\n") != spamText {
			t.Fatal("the original phone did not read the exact two-line spam sample at the live burner")
		}
		third, _ := burner("https://paper-shelf.example/" + private("third private signup name"))
		requireUserDay3BurnerQuota(ctx, t, mailbox.Mail, retiring, keeper, third)
		schedule := newUserDay3MailSchedule(ctx, t, world, network, mailbox.MailboxId, laptop, oldPhone, []*userDay3Review{
			{day: 1, message: spamRead, body: spamText, spam: true,
				decision: "The solicitation stays in Spam.", canary: private("first local review"), query: private("first review query")},
			{day: 8, body: "The seed shelf will send the next mailing soon. " + private("resumed burner message"),
				decision: "Flag the mailing update for follow-up.", canary: private("resumed local review"), query: private("resumed review query")},
			{day: 30, message: userDayPrivacyMailRead(t, oldReceipt), body: oldReceiptBody,
				decision: "Keep the receipt from the retired burner.", canary: private("last local review"), query: private("last review query")},
		})
		schedule.start(ctx, t)

		fileText := strings.Repeat("Sam's shared notebook "+private("file body")+"\n", 1400)
		lateText := strings.Repeat("Sam's saved follow-up "+private("second file body")+"\n", 1400)
		first := sealUserHomeStoreObject(t, data.laptopKey, fileText)
		second := sealUserHomeStoreObject(t, data.laptopKey, lateText)
		tickets := userHomeStoreTicketKeys(ctx, t, world)
		nasRoot := t.TempDir()
		capped := startUserHomeStoreCappedHolder(ctx, t, world, nas, laptop, oldPhone, tickets, data.repoId, nasRoot, int64(len(first.sealed)))
		defer capped.close(t)
		laptopSocket := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
		defer laptopSocket.CloseIdleConnections()
		phoneSocket := newUserHomeStoreClient(oldPhone.Sidecar(), nas.Sidecar().Identity())
		defer phoneSocket.CloseIdleConnections()
		requireUserHomeStorePut(ctx, t, laptopSocket, first, http.StatusCreated)
		cached := requireUserHomeStoreGet(ctx, t, phoneSocket, first)
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://nas.invalid/objects/"+hex.EncodeToString(second.id[:]), bytes.NewReader(second.sealed))
		if err != nil {
			t.Fatal(err)
		}
		response, err := laptopSocket.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("the NAS did not signal its real disk cap: %s", response.Status)
		}
		requireUserHomeStoreDisk(ctx, t, capped.store, first)
		capped.close(t)
		requireUserHomeStoreOffline(ctx, t, phoneSocket, second)
		requireUserHomeStoreContent(t, data.phoneKey, first, cached, fileText)
		mailingSubject := "The seed shelf's next mailing " + private("resumed burner subject")
		mailRetry := deferUserDay3Mail(ctx, t, world, mailbox, nas, oldMail, nasMail, keeperRoute, mxDialer,
			keeper.Address, mailingSubject, schedule.reviews[1].body, mailSettings)
		schedule.away(ctx, t, false)
		requireUserHomeStoreOffline(ctx, t, phoneSocket, second)
		mailRetry.restartReceiver(ctx, t, world, mailbox, nas, keeper.Info)
		laptopSocket.CloseIdleConnections()
		phoneSocket.CloseIdleConnections()
		reopened := startUserHomeStoreHolder(ctx, t, world, nas, laptop, oldPhone, tickets, data.repoId, nasRoot)
		defer reopened.close(t)
		requireUserHomeStorePut(ctx, t, laptopSocket, second, http.StatusCreated)
		returned := requireUserHomeStoreGet(ctx, t, phoneSocket, second)
		requireUserHomeStoreContent(t, data.phoneKey, second, returned, lateText)
		requireUserHomeStoreDisk(ctx, t, reopened.store, first, second)
		schedule.reviews[1].message = mailRetry.deliver(ctx, t, world, oldPhone, oldMail)
		schedule.resume(ctx, t, oldMail, mailbox.Mail)
		selected, err := openUserHomeUpgradePayload(data.phoneKey, second, returned)
		if err != nil {
			t.Fatalf("materialize the notebook Sam selected from the NAS: %v", err)
		}
		defer clear(selected)
		shareUserDay3File(ctx, t, world, oldPhone, laptop, private("shared notebook name")+".txt", selected)
		schedule.finish(ctx, t)
		media := t.TempDir()
		words := exportUserDayPrivacyMedia(ctx, t, network, laptop, phoneSocket, media, data.laptopKey, first, second)
		defer clear(words)
		capture.Forbid("recovery words", []byte(strings.Join(words, " ")))
		// the file listener alone goes away once more, and comes back with the same files beside the mail it never cut
		restored := checkUserDay3FileCut(ctx, t, nas, oldPhone, oldMail, mailRetry, reopened, func() *userHomeStoreHolder {
			return startUserHomeStoreHolder(ctx, t, world, nas, laptop, oldPhone, tickets, data.repoId, nasRoot)
		}, userDay3CutFile{reader: laptop.Sidecar(), key: data.laptopKey, object: second, content: lateText})
		defer restored.close(t)
		requireUserHomeStoreDisk(ctx, t, restored.store, first, second)
		restored.close(t)
		t.Log("the same phone kept its cached file through the NAS socket outage and saved both sealed objects after the disk cap was lifted")

		// The lost test profile remains separate until it demonstrates the
		// ordinary refusal. It supplies no files or state to the new SDK app.
		network.Retire(oldPhone)
		api := world.T3().Api()
		oldCredential := api.ClientToken(lost.ClientId)
		claims, err := session.ParseByJwt(ctx, oldCredential)
		if err != nil || claims.ClientId == nil || *claims.ClientId != server.Id(lost.ClientId) || claims.IssuedAt == nil {
			t.Fatalf("the old profile lacks its own client credential: %v", err)
		}
		// a device enrolled after the move founds an island of its own, whose words are TestE2eUserDay3's: this one signs
		// in as the network's others did, and api names it the store for as long as its app runs, which asks again
		if err := worldNameHostedStore(ctx, network.NetworkId, true); err != nil {
			t.Fatal(err)
		}
		replacement := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer replacement.close(t)
		fresh := replacement.app.Core()
		if fresh.Identity().SidecarId == lost.SidecarId || fresh.GkmHeldKey(data.repoId, data.laptopKey.Generation()) != nil {
			t.Fatal("the replacement app reused the lost profile or its file key")
		}
		awaitUserRecoveryJoining(ctx, t, fresh)
		assertUserRecoveryHeld(t, fresh)
		recoverWords := func() (*sidecar.SidecarRecovery, error) {
			code, err := sidecar.ParseRecoveryCode(strings.Join(words, " "))
			if err != nil {
				return nil, err
			}
			defer code.Erase()
			return fresh.RecoverWithCode(ctx, code, sidecar.SidecarActConfirmed)
		}
		signs := sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/delta", Status: run.faultStatus(2), Count: 1,
			Match: userAskedBy(fresh.Identity().ClientId)}
		over := run.Disturb(t, world, 0, 2, signs)
		pending, err := recoverWords()
		if run.Picks(0, 2) && (err != nil || pending.ActivatesAfter.IsZero()) {
			// the phone says that his admission is filed and not yet landed, so Sam gives his words again
			userRecoveryWait(ctx, t, "Sam's entry in api's log", func() (bool, error) {
				pending, err = recoverWords()
				return err == nil && !pending.ActivatesAfter.IsZero(), err
			})
		}
		if err != nil || pending == nil || pending.Phase != sidecar.SidecarRecoveryPending || pending.MemberId != network.MemberId() ||
			!pending.Proposal || len(pending.StatementId) != sha256.Size || pending.ActivatesAfter.Before(clock.Now().Add(72*time.Hour-time.Minute)) {
			t.Fatalf("the real recovery entry did not start Sam's signed consent window: %v", err)
		}
		over()
		assertUserRecoveryHeld(t, fresh)
		clock.advanceTo(pending.ActivatesAfter)
		if activation := activateUserRecovery(ctx, t, network.NetworkId, pending.StatementId); activation.N == nil {
			t.Fatal("the real activation worker did not complete the elapsed recovery")
		}
		userRecoveryWait(ctx, t, "the replacement's verified anchor", func() (bool, error) {
			recovered, err := recoverWords()
			return err == nil && recovered != nil && recovered.Phase == sidecar.SidecarRecoveryAnchored &&
				bytes.Equal(recovered.StatementId, pending.StatementId) && fresh.Admitted(), err
		})

		destination := t.TempDir()
		if err := importUserHomeBackup(ctx, media, destination, sidecar.Id(network.NetworkId), words); err != nil {
			t.Fatalf("open Sam's removable media in a fresh local store: %v", err)
		}
		catalog, recoveredKey, err := openUserHomeBackup(media, sidecar.Id(network.NetworkId), words)
		if err != nil || catalog.RepoId != data.repoId || len(catalog.Objects) != 2 {
			t.Fatalf("the export from the old device did not recover the same repo: %v", err)
		}
		anchor, err := fresh.Anchor()
		genesis := sha256.Sum256(catalog.Genesis)
		if err != nil || anchor == nil || !bytes.Equal(anchor.GenesisSha256, genesis[:]) {
			t.Fatalf("the new phone and local media did not verify the same signed Genesis: %v", err)
		}
		store := server.NewLocalBlobStore(destination, userHomeStoreObjectPrefix)
		for index, content := range []string{fileText, lateText} {
			object := catalog.Objects[index]
			sealed, err := readUserHomeBackupObject(ctx, store, object)
			if err != nil {
				t.Fatal(err)
			}
			reference := &userHomeStoreObject{id: object.Digest, fileId: object.FileId, recordId: object.RecordId, place: object.Place}
			requireUserHomeStoreContent(t, recoveredKey, reference, sealed, content)
		}
		var freshMail *sidecar.MailClient
		userRecoveryWait(ctx, t, "the new SDK phone's same signup, reply, saved credential and spam verdict", func() (bool, error) {
			mail, err := fresh.Mail()
			if err != nil {
				return false, err
			}
			message, err := mail.Read(ctx, originalRead)
			if err != nil || message == nil {
				return false, err
			}
			junk, err := mail.Read(ctx, spamRead)
			if err != nil || junk == nil {
				return false, err
			}
			answered, err := mail.Read(ctx, replyRead)
			if err != nil || answered == nil {
				return false, err
			}
			entry, err := mail.VaultEntry(ctx, keeper.EntryId)
			if err != nil || entry == nil {
				return false, err
			}
			burned, err := mail.VaultEntry(ctx, retiring.EntryId)
			if err != nil || burned == nil {
				return false, err
			}
			freshMail = mail
			return message.RepoId == mailbox.MailboxId && message.Entry.GetAddress() == keeper.Address &&
				strings.TrimSpace(message.Text) == verificationBody && junk.Spam && strings.TrimSpace(answered.Text) == replyText &&
				entry.GetPassword() == password && entry.GetTitle() == label &&
				burned.GetState() == protocol.VaultEntryState_VAULT_ENTRY_BURNED, nil
		})
		schedule.verifyRecovered(ctx, t, fresh, freshMail)
		mailRetry.verifyRecovered(ctx, t, fresh, freshMail)

		plan, err := fresh.PreviewDeviceRevoke(ctx, lost.SidecarId, "lost", time.Time{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		over = run.Disturb(t, world, 1, 2, signs)
		revoked, err := fresh.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil)
		client, version := fresh.ConfigFollower().Client(), uint64(0)
		if run.Picks(1, 2) && errors.Is(err, sidecar.ErrSidecarActPending) {
			// the phone keeps what Sam signed, and sends the same statement again by itself
			awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the lost phone's kept revocation", func(ctx context.Context) (bool, error) {
				return client.State().SidecarRow(lost.SidecarId).GetRevokedAt() != 0, client.CatchUp(ctx)
			})
			version = client.Pin().GetVersion()
		} else if err != nil || revoked == nil || revoked.Entry == nil {
			t.Fatalf("the replacement could not file the lost phone's signed revocation: %v", err)
		} else {
			version = revoked.Entry.GetVersion()
		}
		over()
		verified, err := client.WaitFor(ctx, version)
		if err != nil || verified.Sidecar(lost.SidecarId) == nil || verified.Sidecar(lost.SidecarId).Row.GetRevokedAt() == 0 {
			t.Fatalf("the new phone did not verify the signed revocation: %v", err)
		}
		userRecoveryWait(ctx, t, "the old client credential has a durable revocation", func() (bool, error) {
			row, err := world.revocations().Revocation(ctx, sidecar.Id(network.NetworkId), sidecar.RevocationKindSidecar, lost.SidecarId)
			return err == nil && row != nil && row.Voids(claims.IssuedAt.Time), err
		})
		lateSubject := "Only Sam's replacement can open this " + private("post-revocation subject")
		lateBody := "A new seed shelf receipt " + private("post-revocation message")
		deliver("the message after the first phone is revoked", keeperRoute, keeper.Address, lateSubject, "after-device-removal@seed-shelf.example", lateBody)
		late, err := world.AwaitMailMessage(ctx, laptop, mailbox.Mail, lateSubject, nil, mailSettings)
		if err != nil || late.Read.RepoId != mailbox.MailboxId || strings.TrimSpace(late.Read.Text) != lateBody {
			t.Fatalf("the NAS did not deposit the new message in Sam's original mailbox: %v", err)
		}
		newRead := userDayPrivacyMailRead(t, late)
		userRecoveryWait(ctx, t, "the recovered SDK phone's new delivery", func() (bool, error) {
			got, err := freshMail.Read(ctx, newRead)
			return err == nil && got != nil && got.RepoId == mailbox.MailboxId && strings.TrimSpace(got.Text) == lateBody, err
		})
		if old, err := oldMail.Read(ctx, newRead); err == nil || old != nil {
			t.Fatal("the revoked phone could read the newly delivered message")
		}
		status, _, err := api.Call(ctx, http.MethodGet, "/auth/refresh", "Bearer "+oldCredential, nil)
		if err != nil || status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("the retired profile's issued credential was still accepted: HTTP %d, %v", status, err)
		}
		oldPhone.Close()

		fleetKeyNames := map[string]struct{}{}
		// the sockets service keeps the NAS listener's lease key in its lease, and nowhere else (D-SOCK-23)
		if err := capture.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"); err != nil {
			t.Fatal(err)
		}
		findings := capture.Scan()
		mxScannedAt := time.Now()
		for _, finding := range findings {
			if key := userDayPrivacyMxFleetKey(finding, mxStartedAt, mxScannedAt); key != "" {
				fleetKeyNames[key] = struct{}{}
				continue
			}
			t.Error(life2PrivacyFindingText(finding))
		}
		objects, keys, rows := stores.Counts()
		readErrors := len(stores.Errors())
		if objects == 0 || keys == 0 || rows == 0 || readErrors != 0 {
			t.Fatalf("the privacy check read %d objects, %d Redis keys and %d PostgreSQL rows with %d store errors", objects, keys, rows, readErrors)
		}
		// the shared close lets the scan pass the fleet's key in its daily rows (expectCaseServiceKeys), so they are read by name
		names, err := sidecart3.RedisKeyNames(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if userDayPrivacyMxDay(name, mxStartedAt, mxScannedAt) {
				fleetKeyNames[name] = struct{}{}
			} else if strings.HasPrefix(name, userDayPrivacyMxDayPrefix) {
				t.Errorf("the MX fleet keeps a key of another day than the case's: %s", name)
			}
		}
		if len(fleetKeyNames) == 0 {
			t.Fatal("the MX fleet kept no daily Redis key")
		}
		// Inspect only expiry on these private Redis rows. Do not fetch or report the key material here.
		server.Redis(ctx, func(redis server.RedisClient) {
			for key := range fleetKeyNames {
				ttl, err := redis.PTTL(ctx, key).Result()
				if err != nil {
					t.Fatal("could not read the MX daily Redis key expiry")
				}
				if ttl <= 0 || ttl > 25*time.Hour {
					t.Fatalf("the MX daily Redis key expiry was outside its documented bound, TTL %s", ttl)
				}
			}
		})
		t.Logf("the MX fleet keeps its key in %d documented daily Redis rows with bounded expiry", len(fleetKeyNames))
		// the plan paid for what the phone's app received, and a balance with pending debits is kept for them
		if err := worldFlushServiceDebits(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worldNameHostedStore(ctx, network.NetworkId, false); err != nil {
			t.Fatal(err)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("the completed journey used a paid tier: %s", tier)
		}
		t.Log("one free account recovered its original mailbox and private export, and its revoked phone could not read newly delivered mail")

		// Sam's three devices, the lost phone among them, each warn of the phone that came in by his words
		for kind, reason := range map[sidecar.SidecarEventKind]string{
			sidecar.SidecarEventAdmissionAlarm: "each of Sam's devices warns of a device under his name that none of them signed (DESIGN.md 5.6)",
			sidecar.SidecarEventRecoveryUnseen: "the 72 h window passes on api's log clock alone, so by its own clock each device sees it activate too soon (DESIGN.md 7.9)",
		} {
			if err := closing.Surprises().Expect(reason, sidecartest.CaseSurpriseAlarm, "^"+string(kind)+`\b`, 3, 3); err != nil {
				t.Fatal(err)
			}
		}
		closing.Plant(capture, "signup mail", verificationBody)
		closing.Plant(capture, "reply", replyText)
		closing.Plant(capture, "mail after the old phone", lateBody)
		closing.Plant(capture, "notebook", strings.TrimSpace(strings.SplitN(fileText, "\n", 2)[0]))
		closing.Screens().Showed("old phone", "notebook", fileText)
		closing.Screens().Says("old phone", "notebook", strings.TrimSpace(strings.SplitN(fileText, "\n", 2)[0]))
		messages := map[string]string{verificationSubject: verificationBody, replySubject: replyText, lateSubject: lateBody}
		for subject, read := range map[string]*sidecar.MailReadArgs{verificationSubject: originalRead, replySubject: replyRead, lateSubject: newRead} {
			closing.Screens().Reads("new phone", subject, func(ctx context.Context) (string, error) {
				message, err := freshMail.Read(ctx, read)
				if err != nil {
					return "", err
				}
				return message.Text, nil
			})
			closing.Screens().Says("new phone", subject, messages[subject])
		}
		for _, made := range []*sidecar.MailBurnerCreated{retiring, keeper, third} {
			closing.Effects().Did("burner", made.Label)
		}
		closing.Effects().Read("burner", func(ctx context.Context) ([]string, error) {
			burners, err := mailbox.Mail.Burners(ctx)
			if err != nil {
				return nil, err
			}
			labels := []string{}
			for _, held := range burners {
				labels = append(labels, held.Label)
			}
			return labels, nil
		})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{laptopId: "laptop", lost.SidecarId: "old phone", nasId: "nas", fresh.Identity().SidecarId: "new phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1, sidecar.QuotaMeterMx: 1},
			statements: []string{
				"sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop", "repo_grant by laptop",
				"repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop",
				// the NAS's model, registered as an agent for the reviews
				"repo_create(agents) by laptop", "repo_create(agent) by laptop",
				"recovery_bind by laptop", "authority_proposal by " + caseRecoverySigner, "sidecar_revoke by new phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// DESIGN §2.8 mx-1 keeps the raw fleet HMAC key in a daily Redis row.
// In a fresh world the router can create only rows for its current UTC day.
func userDayPrivacyMxFleetKey(finding *sidecartest.PrivacyFinding, startedAt, scannedAt time.Time) string {
	if finding.Needle != "K_mxc_day" || finding.NeedleKind != "secret" || finding.Class != sidecartest.PrivacyClassRedis ||
		finding.Form != "raw" || finding.View != "" {
		return ""
	}
	name, ok := strings.CutPrefix(finding.Source, "redis ")
	if !ok || !userDayPrivacyMxDay(name, startedAt, scannedAt) {
		return ""
	}
	return name
}

// The Redis rows the MX fleet keeps its key in, each named by its UTC day.
const userDayPrivacyMxDayPrefix = "{vhk}mx:"

// Whether name is the fleet's row of a UTC day between the two times.
func userDayPrivacyMxDay(name string, startedAt, scannedAt time.Time) bool {
	dayText, ok := strings.CutPrefix(name, userDayPrivacyMxDayPrefix)
	if !ok {
		return false
	}
	day, err := time.Parse("20060102", dayText)
	const utcDay = 24 * time.Hour
	return err == nil && !day.Before(startedAt.UTC().Truncate(utcDay)) && !day.After(scannedAt.UTC().Truncate(utcDay))
}

// A refused finding may include the storage name and arbitrary error text.
func userDayPrivacyFindingText(finding *sidecartest.PrivacyFinding) string {
	if finding.NeedleKind == "refused" {
		return fmt.Sprintf("the privacy scan refused to inspect data in %s", finding.Class)
	}
	return fmt.Sprintf("the privacy scan found an unexpected %s in %s", finding.NeedleKind, finding.Class)
}

// The generic scanner still finds the synthetic bytes. Only the raw MX key
// in its exact designated row passes the scenario's privacy boundary.
func TestUserDay3MxPrivacyScope(t *testing.T) {
	const (
		dailyRow = "redis {vhk}mx:20261203"
		nextRow  = "redis {vhk}mx:20261204"
	)
	// Express the boundary in the same local date on both sides of UTC midnight.
	startedAt := time.Date(2026, 12, 3, 23, 59, 59, 0, time.UTC).In(time.FixedZone("fixture local time", -8*60*60))
	scannedAt := startedAt.Add(2 * time.Second)
	key := sha256.Sum256([]byte("synthetic DAY-3 scanner fixture"))
	tests := []struct {
		name         string
		source       string
		class        sidecartest.PrivacyClass
		label        string
		privateValue bool
		body         []byte
		copies       int
		allowedCount int
	}{
		{name: "the raw day row is captured twice", source: dailyRow, class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:], copies: 2, allowedCount: 2},
		{name: "the fresh row after midnight", source: nextRow, class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:], allowedCount: 1},
		{name: "valid date before startup", source: "redis {vhk}mx:20261202", class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:]},
		{name: "valid date after the scan", source: "redis {vhk}mx:20261205", class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:]},
		{name: "different Redis row", source: "redis {unrelated}", class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:]},
		{name: "day row suffix", source: dailyRow + ":extra", class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:]},
		{name: "invalid date", source: "redis {vhk}mx:20260230", class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:]},
		{name: "different capture class", source: dailyRow, class: sidecartest.PrivacyClassLog, label: "K_mxc_day", body: key[:]},
		{name: "different secret", source: dailyRow, class: sidecartest.PrivacyClassRedis, label: "fixture vault key", body: key[:]},
		{name: "private content with the same label", source: dailyRow, class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: key[:], privateValue: true},
		{name: "encoded value", source: dailyRow, class: sidecartest.PrivacyClassRedis, label: "K_mxc_day", body: []byte(hex.EncodeToString(key[:]))},
	}
	for _, item := range tests {
		capture := sidecartest.NewPrivacyCapture()
		if item.privateValue {
			capture.Forbid(item.label, key[:])
		} else {
			capture.AddSecret(item.label, key[:])
		}
		for range max(1, item.copies) {
			capture.Add(item.class, item.source, item.body)
		}
		findings := capture.Scan()
		allowed := 0
		for _, finding := range findings {
			if userDayPrivacyMxFleetKey(finding, startedAt, scannedAt) != "" {
				allowed++
			}
		}
		if len(findings) != max(1, item.copies) || allowed != item.allowedCount {
			t.Errorf("%s scanned %d matches and allowed %d, want %d matches and %d allowed", item.name, len(findings), allowed, max(1, item.copies), item.allowedCount)
		}
	}

	t.Run("unreadable items have a redacted diagnostic", func(t *testing.T) {
		capture := sidecartest.NewPrivacyCapture()
		capture.AddSecret("K_mxc_day", key[:])
		capture.AddItem(&sidecartest.PrivacyItem{
			Class: sidecartest.PrivacyClassRedis,
			Name:  "redis synthetic identifier to withhold",
			Open: func() (io.ReadCloser, error) {
				return nil, fmt.Errorf("synthetic backend error to withhold")
			},
		})
		findings := capture.Scan()
		if len(findings) != 1 || findings[0].NeedleKind != "refused" || userDayPrivacyMxFleetKey(findings[0], startedAt, scannedAt) != "" {
			t.Fatal("the scanner did not reject the unreadable Redis item")
		}
		if got := userDayPrivacyFindingText(findings[0]); got != "the privacy scan refused to inspect data in CC3/redis" {
			t.Fatal("the unreadable item diagnostic did not use its fixed message")
		}
	})
}

// Saves the real message locator from the original phone for the replacement.
func userDayPrivacyMailRead(t testing.TB, message *WorldMailMessage) *sidecar.MailReadArgs {
	t.Helper()
	id, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	return &sidecar.MailReadArgs{Id: id, Month: sidecar.MailYearMonthOf(message.Entry.Entry.GetTime())}
}

// Captures the already-running actor's own signed config and GKM recovery
// material. Every file is fetched through the original phone's signed socket.
func exportUserDayPrivacyMedia(ctx context.Context, t testing.TB, network *WorldNetwork, owner *sidecart3.T3Device, phone *http.Client,
	media string, repoKey *sidecar.EvsRepoKey, objects ...*userHomeStoreObject,
) []string {
	t.Helper()
	client := owner.Follower().Client()
	configRepoId, err := sidecar.IdFromBytes(client.State().Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	configKey, err := worldKeysAwaitGeneration(ctx, owner, configRepoId, 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatal(err)
	}
	rotation := rotateUserRecoveryCode(ctx, t, owner.Sidecar(), network.MemberId(), false)
	args, err := owner.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepoId, Role: sidecar.GkmScopeRoleRead}, {RepoId: repoKey.RepoId(), Role: sidecar.GkmScopeRoleRead}})
	var wraps *protocol.GkmRecoveryWrapsReply
	userRecoveryWait(ctx, t, "the actual wraps for the private export", func() (bool, error) {
		wraps, err = gkm.RecoveryWraps(ctx, network.MemberId(), false)
		return err == nil && len(wraps.GetWraps()) > 0, err
	})
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sequencer.Read(ctx, network.NetworkId, 0)
	if err != nil || snapshot.More || snapshot.Tip == nil || len(snapshot.SignedGenesis) == 0 {
		t.Fatalf("read Sam's real signed config snapshot: %v", err)
	}
	verified, err := client.WaitFor(ctx, snapshot.Tip.GetVersion())
	if err != nil || !verified.OnChain(snapshot.Tip) || !verified.OnChain(rotation.Entry) {
		t.Fatalf("verify the media's signed tip and recovery binding: %v", err)
	}
	catalog := &userHomeBackupCatalog{
		NetworkId: sidecar.Id(network.NetworkId), MemberId: network.MemberId(), RepoId: repoKey.RepoId(),
		Genesis: snapshot.SignedGenesis, Entries: snapshot.Entries, Rows: snapshot.Rows, Tip: snapshot.Tip,
		ConfigKey: exportUserHomeBackupWrap(ctx, t, gkm, wraps, configKey, rotation.KeySha256),
		RepoKey:   exportUserHomeBackupWrap(ctx, t, gkm, wraps, repoKey, rotation.KeySha256),
	}
	for _, object := range objects {
		catalog.Objects = append(catalog.Objects, userHomeBackupObject{
			Digest: object.id, FileId: object.fileId, RecordId: object.recordId, Place: object.place, Size: int64(len(object.sealed)),
		})
	}
	store := server.NewLocalBlobStore(media, userHomeStoreObjectPrefix)
	if copied, err := copyUserHomeBackup(ctx, phone, store, t.TempDir(), catalog.Objects); err != nil || copied != len(objects) {
		t.Fatalf("export Sam's actual sealed NAS objects through the first phone: copied %d, %v", copied, err)
	}
	if err := sealUserHomeBackupCatalog(media, catalog, repoKey); err != nil {
		t.Fatal(err)
	}
	return rotation.Words
}
