//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// A hosted burner lifecycle through the mail component, real mail edges and DNS,
// and the fixture's shop MX as the correspondent.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAIL-3's reply, manual address replacement and burn. Sam keeps both addresses
// live until the old one is explicitly burned.
func TestE2eMailBurnerReplyAndReplacement(t *testing.T) {
	runMailBurnerReplyAndReplacement(t, mailBurnerLifecycleScenario{})
}

// Sam's second enrolled device signs the burner replies and opens their
// durable outcomes. The same lifecycle exercises the timed receive overlap.
func TestE2eUserMail3(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == "store" {
		runUserMail3Store(t)
		return
	}
	qualification := readUserMail3Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runMailBurnerReplyAndReplacement(t, mailBurnerLifecycleScenario{
		timedRotation: true, signedReplies: true, qualification: qualification,
	})
}

type mailBurnerLifecycleScenario struct {
	timedRotation bool
	signedReplies bool
	qualification *userMail3Qualification
}

func runMailBurnerReplyAndReplacement(t *testing.T, scenario mailBurnerLifecycleScenario) {
	closing := newCaseClose(t, "MAIL-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		// a reply that does not arrive prints why each of its attempts was held, which the sender logs at level 2
		worldSettings.DumpLogLineCount = 200000
		worldSettings.T3 = cmp.Or(worldSettings.T3, sidecart3.DefaultT3WorldSettings())
		sidecarSettings := *cmp.Or(worldSettings.T3.Sidecar, sidecart3.DefaultT3SidecarSettings())
		sidecarSettings.MaxLogLevel = 2
		worldSettings.T3.Sidecar = &sidecarSettings
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		joinUserMailWorld(closing, worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		settings := defaultWorldSmokeMailSettings()
		settings.Mail.DeliveryTimeout = time.Minute
		prover := settings.Prover
		network, err := world.AddNetwork(ctx, "burner-lifecycle", 2, func(_ string, deviceSettings *sidecar.SidecarSettings) {
			proverSettings := sidecartest.SmtpSendWorldProver(prover.DataProofByteCount)
			proverSettings.Measure = &sidecar.SmtpProverMeasure{
				DataProofBytes: prover.DataProofByteCount, DataBytesPerSecond: prover.DataBytesPerSecond,
				MeasureTime: time.Now(), UnitTime: prover.UnitTime, HeadByteCount: prover.HeadByteCount,
				HeaderRecordByteCount: prover.HeaderRecordByteCount, EnvelopeGroupCount: prover.EnvelopeGroupCount,
			}
			deviceSettings.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(proverSettings)
			deviceSettings.Connect.SmtpSender.OutboxPollInterval = time.Second
		})
		if err != nil {
			t.Fatal(err)
		}
		owner, receiver := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(settings.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		fixtures := []sidecar.SidecarActionKind{sidecar.SidecarActionAliasCreate}
		if !scenario.signedReplies {
			fixtures = append(fixtures, sidecar.SidecarActionMail)
		}
		if _, err := world.InstallDeviceGate(ctx, owner, fixtures...); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
			t.Fatal(err)
		}
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		senderSettings := sidecar.DefaultMailSettings()
		senderSettings.CheckInterval = settings.Mail.CheckInterval
		senderSettings.UnboundCheckInterval = settings.Mail.UnboundCheckInterval
		senderSettings.Receive.Enabled = false
		senderSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
		}
		if _, err := owner.Sidecar().MailWith(senderSettings); err != nil {
			t.Fatal(err)
		}
		ownerMail, err := world.StartMail(ctx, owner, false, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, ownerMail, settings.Mail); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, settings.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, owner, nil); err != nil {
			t.Fatal(err)
		}
		personal, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || !personal.Known {
			t.Fatalf("creating Sam's ordinary address: %v", err)
		}
		receiverMail, err := world.StartMail(ctx, receiver, true, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, receiver, receiverMail, settings.Mail); err != nil {
			t.Fatal(err)
		}
		spki, err := worldTlsKeySpkiSha256(receiver)
		if err != nil {
			t.Fatal(err)
		}
		awaitBurnerSender(ctx, t, ownerMail, settings.Mail)
		zone, err := worldDeviceZone(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}

		shop := world.dnssec.sender
		support := shop.Address("support")
		var approvals *userMail3ReplyApprovals
		if scenario.signedReplies {
			vaultId, err := createWorldMemberVault(ctx, network)
			if err != nil {
				t.Fatalf("register Sam's shared approval vault: %v", err)
			}
			approvals = &userMail3ReplyApprovals{
				vaultId: vaultId, sender: owner.Sidecar(), approver: receiver.Sidecar(),
				senderRecord:   bindUserMailApprovalRecord(ctx, t, owner, vaultId),
				approverRecord: bindUserMailApprovalRecord(ctx, t, receiver, vaultId),
			}
		}
		const site = "https://notebook-shop.example/account"
		create := func() *sidecar.MailBurnerCreated {
			t.Helper()
			before, err := model.GetDnsZoneVersion(ctx, zone.Root, network.NetworkId)
			if err != nil {
				t.Fatal(err)
			}
			created, err := ownerMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
			if err != nil || created == nil || created.Info == nil || created.Info.Replying || !created.Info.Granted || created.EntryId == (sidecar.Id{}) {
				t.Fatalf("creating a receive-only address for the shop: %v", err)
			}
			if after, err := model.GetDnsZoneVersion(ctx, zone.Root, network.NetworkId); err != nil || after != before {
				t.Fatalf("the receive-only address changed the zone version from %d to %d: %v", before, after, err)
			}
			awaitBurnerRecipient(ctx, t, receiverMail, created.Info, settings.Mail)
			return created
		}
		lookup := func(burner *sidecar.MailBurnerCreated) *WorldMailDns {
			t.Helper()
			_, domain, ok := strings.Cut(burner.Address, "@")
			if !ok {
				t.Fatalf("the burner has no domain: %q", burner.Address)
			}
			mailDns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return mailDns
		}
		deliver := func(burner *sidecar.MailBurnerCreated, route *WorldMailDns, subject string, messageId string, replyTo string, body string, afterRcpt func() error) *WorldMailMessage {
			t.Helper()
			message, err := shop.Message(ctx, worldSenderAligned, support, burner.Address, subject, messageId, body)
			if err != nil {
				t.Fatal(err)
			}
			if replyTo != "" {
				message = bytes.Replace(message, []byte("\r\n\r\n"), []byte("\r\nIn-Reply-To: <"+replyTo+">\r\n\r\n"), 1)
			}
			t.Logf("Submitting %q to the private MX for burner %s", subject, burner.Label)
			deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{
				Dns: route, From: support, To: []string{burner.Address}, Message: message, AfterRcpt: afterRcpt,
			}, settings.Mail)
			closing.Effects().Did(userMail1ListEffect, messageId)
			got, err := world.AwaitMailMessage(ctx, owner, ownerMail, subject, nil, settings.Mail)
			if err != nil || got.Entry.Entry.GetAddress() != burner.Address || got.Header("Message-ID") != "<"+messageId+">" ||
				!strings.Contains(got.Header("From"), support) || strings.TrimSpace(got.Read.Text) != body {
				t.Fatalf("Sam did not read the support message for %s: %v", subject, err)
			}
			if replyTo != "" && got.Header("In-Reply-To") != "<"+replyTo+">" {
				t.Fatal("the support answer did not link to Sam's reply")
			}
			scenario.qualification.checkDelivery(t, ctx, world, owner, receiver, messageId, got, message)
			return got
		}
		answer := func(burner *sidecar.MailBurnerCreated, route *WorldMailDns, subject string, body string, replyTo string, transactionIndex int) (string, string) {
			t.Helper()
			args := &sidecar.MailReplyArgs{
				From: burner.Address, To: []string{support}, Subject: subject, Text: body, InReplyTo: replyTo,
			}
			var sent *sidecar.MailSendResult
			var err error
			if approvals == nil {
				sent, err = ownerMail.Reply(ctx, args)
			} else {
				sent = approvals.submit(ctx, t, ownerMail, shop.Mx(), args, settings.Mail)
			}
			if err != nil || sent == nil || sent.SendId == (sidecar.Id{}) || !sent.SentCopy || len(sent.Recipients) != 1 || sent.Recipients[0].Outcome != sidecar.MailSendQueued {
				t.Fatalf("queueing the burner reply: %v", err)
			}
			closing.Effects().Did(userMail4TakenEffect, userMailTakenKey(subject, shop.Domain()))
			awaitBurnerSendResult(ctx, t, world, owner, ownerMail, sent.SendId, shop.Domain(), settings.Mail)
			if approvals != nil {
				awaitBurnerSendResult(ctx, t, world, receiver, receiverMail, sent.SendId, shop.Domain(), settings.Mail)
			}
			transactions := shop.Mx().Transactions()
			if len(transactions) != transactionIndex+1 {
				t.Fatalf("the shop received %d SMTP messages after reply %d", len(transactions), transactionIndex+1)
			}
			return checkBurnerWireReply(ctx, t, world, transactions[transactionIndex], burner.Address, support, personal.Address, route, subject, body, replyTo)
		}

		old := create()
		oldRoute := lookup(old)
		checkBurnerDnsRecords(ctx, t, zone.Root, network, oldRoute.Domain, false)
		const first = "Your notebook order"
		firstId := "order@" + shop.Domain()
		capture := world.T3().Net().Capture()
		firstMail := deliver(old, oldRoute, first, firstId, "", "Your order is ready to ship. "+capture.CanaryText("the shop's message"), nil)
		oldReplyId, oldSelector := answer(old, oldRoute, "Re: "+first, "Please send the shipping date. "+capture.CanaryText("Sam's reply"), firstId, 0)
		checkBurnerDnsRecords(ctx, t, zone.Root, network, oldRoute.Domain, true)
		const response = "Support confirms your shipping date"
		responseMail := deliver(old, oldRoute, response, userMail3SupportAnswerId+"@"+shop.Domain(), oldReplyId, "We will ship the notebook on Monday.", nil)

		replacement := create()
		if replacement.Label == old.Label || replacement.EntryId == old.EntryId {
			t.Fatal("creating the replacement reused the original label or vault entry")
		}
		burnOld := func() error {
			return ownerMail.Burn(ctx, old.Address)
		}
		if scenario.timedRotation {
			oldLocalPart, _, _ := strings.Cut(old.Address, "@")
			newLocalPart, _, _ := strings.Cut(replacement.Address, "@")
			if newLocalPart != oldLocalPart {
				t.Fatal("rotating the category changed the name before the @")
			}
			// Keep SMTP, DNS, TLS and signed config on their stock clocks. Only the
			// category retention schedule advances through 30 simulated days.
			rotationClock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
			const gracePeriod = 30 * 24 * time.Hour
			const beforeBurn = time.Millisecond
			retire := burnOld
			var burnErr error
			stopTimer := rotationClock.AfterFunc(gracePeriod, func() { burnErr = retire() })
			defer stopTimer()
			rotationClock.Advance(gracePeriod - beforeBurn)
			burnOld = func() error {
				rotationClock.Advance(beforeBurn)
				return burnErr
			}
		}
		newRoute := lookup(replacement)
		checkBurnerDnsRecords(ctx, t, zone.Root, network, newRoute.Domain, false)
		const oldFollowup = "Order reminder for the old address"
		oldFollowupMail := deliver(old, oldRoute, oldFollowup, "reminder@"+shop.Domain(), "", "The old address is still accepting mail.", nil)
		const newFollowup = "Welcome to the replacement address"
		newFollowupId := userMail3ReplacementId + "@" + shop.Domain()
		newFollowupMail := deliver(replacement, newRoute, newFollowup, newFollowupId, "", "We will use this address from now on.", nil)
		if firstMail.Read.RepoId != newFollowupMail.Read.RepoId || responseMail.Read.RepoId != firstMail.Read.RepoId ||
			oldFollowupMail.Read.RepoId != firstMail.Read.RepoId {
			t.Fatal("the two addresses did not share one mailbox")
		}
		checkBurnerInbox(ctx, t, ownerMail, old.Address, first, response, oldFollowup)
		checkBurnerInbox(ctx, t, ownerMail, replacement.Address, newFollowup)
		if scenario.timedRotation {
			t.Log("Both addresses accepted mail into the same mailbox one millisecond before the simulated burn deadline")
		}
		_, newSelector := answer(replacement, newRoute, "Re: "+newFollowup, "Thank you for updating the address.", newFollowupId, 1)
		if newSelector == oldSelector {
			t.Fatal("the two burners shared a DKIM selector")
		}

		const unsolicited = "promotions@unsolicited.example"
		refused := &WorldMailDelivery{Dns: oldRoute, From: unsolicited, To: []string{old.Address},
			Message: worldMailMessageBytes(unsolicited, old.Address, "A message after the burn", "refused@unsolicited.example", "This should never be accepted.")}
		refusedSettings := *settings.Mail
		refusedSettings.SenderAddress = shop.Source(worldSenderSpfFail)
		const inFlight = "A receipt already in flight"
		deliver(old, oldRoute, inFlight, userMail3InFlightId+"@"+shop.Domain(), "", "The shop opened this transaction before the burn.", func() error {
			if err := burnOld(); err != nil {
				return err
			}
			requireOfflineMailBurnObserved(t, ctx, receiverMail, old.Label, settings.Mail)
			checkBurnerRcptRefused(ctx, t, world, refused, &refusedSettings)
			return nil
		})
		if err := ownerMail.PauseBurner(ctx, old.Address, false); !errors.Is(err, sidecar.ErrMailConfigBurned) {
			t.Fatalf("attempting to resume the burned label: %v", err)
		}
		burned, err := ownerMail.VaultEntry(ctx, old.EntryId)
		if err != nil || burned.GetState() != protocol.VaultEntryState_VAULT_ENTRY_BURNED {
			t.Fatalf("the original vault entry did not record the burn: %v", err)
		}
		if scenario.timedRotation {
			live, err := ownerMail.VaultEntry(ctx, replacement.EntryId)
			if err != nil || live.GetState() != protocol.VaultEntryState_VAULT_ENTRY_LIVE ||
				live.GetAddress() != replacement.Address || !slices.Equal(live.GetUrls(), []string{site}) ||
				burned.GetAddress() != old.Address || !slices.Equal(burned.GetUrls(), live.GetUrls()) {
				t.Fatalf("the timed burn did not leave distinct old and live vault entries for the site: %v", err)
			}
		}
		checkBurnerInbox(ctx, t, ownerMail, old.Address, first, response, oldFollowup, inFlight)
		const afterBurn = "Your replacement address still works"
		deliver(replacement, newRoute, afterBurn, "live@"+shop.Domain(), "", "This reached the replacement after the old address was burned.", nil)
		checkBurnerInbox(ctx, t, ownerMail, replacement.Address, newFollowup, afterBurn)
		if scenario.timedRotation {
			t.Log("At the simulated deadline a fresh RCPT was refused while the accepted transaction and both histories survived")
		}
		if approvals != nil {
			checkUserMail3BurnedReply(ctx, t, ownerMail, receiverMail, shop.Mx(), old.Address, support, firstId)
		}
		fresh := create()
		if fresh.Label == old.Label || fresh.Label == replacement.Label {
			t.Fatal("creating another address reissued a used label")
		}
		checkBurnerDkimRetirement(ctx, t, world, oldRoute, oldSelector, newRoute, newSelector, settings.Mail)
		checkBurnedDnsRecords(ctx, t, zone.Root, network, oldRoute.Domain)
		checkBurnerDnsRecords(ctx, t, zone.Root, network, newRoute.Domain, true)
		awaitBurnedNullMx(ctx, t, world, oldRoute.Domain)
		sentCopy, err := world.AwaitMailMessage(ctx, owner, ownerMail, "Re: "+first, nil, settings.Mail)
		if err != nil {
			t.Fatalf("Sam's own copy of his reply: %v", err)
		}
		closing.Screens().Showed("Sam's laptop", "the shop's message", firstMail.Read.Text)
		closing.Screens().Says("Sam's laptop", "the shop's message", "Your order is ready to ship.")
		closing.Screens().Showed("Sam's laptop", "his reply", sentCopy.Read.Text)
		closing.Screens().Says("Sam's laptop", "his reply", "Please send the shipping date.")
		closing.Effects().Read(userMail1ListEffect, userMailListed(ownerMail, sidecar.MailFolderInbox, ""))
		closing.Effects().Read(userMail4TakenEffect, userMailTaken(shop.Mx()))
		leaveOutUserMailReads(closing)
		closing.finish(ctx, t)
		if scenario.qualification != nil {
			scenario.qualification.finish(t, world)
		}
	})
}

const (
	userMail3SupportAnswerId = "date"
	userMail3ReplacementId   = "replacement"
	userMail3InFlightId      = "in-flight"
)

type userMail3Qualification struct {
	seed       string
	chaos      bool
	messageId  string
	checkpoint string
	witnessed  bool
	faults     int
	completed  bool
}

func readUserMail3Qualification(t *testing.T) *userMail3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MAIL-3 scheduling requires the hosted stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]struct{ messageId, description string }{
		{userMail3SupportAnswerId, "after the original burner's support answer"},
		{userMail3ReplacementId, "after the replacement's delivery during overlap"},
		{userMail3InFlightId, "after the accepted message completed through the burn"},
	}
	chosen := checkpoints[seed%uint64(len(checkpoints))]
	return &userMail3Qualification{seed: seedText, chaos: chaos == "1", messageId: chosen.messageId, checkpoint: chosen.description}
}

// The independent receiver reopens already accepted mail. In full mode the exact
// fresh read must fail during the private EVS stop and recover on the same stores.
func (run *userMail3Qualification) checkDelivery(t testing.TB, ctx context.Context, world *World, owner, reader *sidecart3.T3Device,
	messageId string, received *WorldMailMessage, payload []byte) {
	t.Helper()
	localId, _, _ := strings.Cut(messageId, "@")
	if run == nil || run.messageId != localId {
		return
	}
	if run.witnessed {
		t.Fatal("MAIL-3 reached the selected delivery twice")
	}
	repoId := received.Read.RepoId
	readerRepo, ok := worldMemberMailboxId(reader)
	ownerId, readerId := owner.Sidecar().Identity(), reader.Sidecar().Identity()
	if !ok || readerRepo != repoId || ownerId == nil || readerId == nil || !reader.Sidecar().Admitted() ||
		ownerId.SidecarId == readerId.SidecarId || ownerId.ClientId == readerId.ClientId {
		t.Fatal("the other enrolled device did not verify the same member mailbox with its own identity")
	}
	acl, err := reader.Follower().VerifiedState().Acl()
	if err != nil || !acl.ConsentedFor(readerId.SidecarId, owner.MemberId) ||
		!acl.EvsAccess(sidecar.AclSidecarSubject(readerId.SidecarId), repoId, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsRead) {
		t.Fatalf("the other device did not verify consent and read access to the mailbox: %v", err)
	}
	ownerEvs, readerEvs := owner.Sidecar().EvsClient(), reader.Sidecar().EvsClient()
	if ownerEvs == nil || readerEvs == nil || ownerEvs == readerEvs {
		t.Fatal("MAIL-3 needs two separately authorized mailbox clients")
	}
	entry := received.Read.Entry
	id, err := sidecar.IdFromBytes(entry.GetId())
	if err != nil || entry.GetMessageId() != messageId {
		t.Fatalf("the original SMTP acceptance did not identify its stored message: %v", err)
	}
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(entry.GetTime()), id)
	args := &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: 128 << 10}
	openCtx, stopOpen := context.WithTimeout(ctx, 20*time.Second)
	var original bytes.Buffer
	signed, err := ownerEvs.Repo(repoId).ReadHead(openCtx, args, &original)
	stopOpen()
	if err != nil || signed == nil || signed.Path != path || signed.RefId == (sidecar.Id{}) || signed.PushId == (sidecar.Id{}) ||
		signed.Version == 0 || signed.CommitVersion == 0 || !acl.ConsentedFor(signed.SignerSidecarId, owner.MemberId) ||
		!bytes.HasSuffix(original.Bytes(), payload) {
		t.Fatalf("the owner's signed mailbox file did not contain the original SMTP payload: %v", err)
	}
	readerFile := readerEvs.Repo(repoId)
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wire bytes.Buffer
		file, err := readerFile.ReadVersion(readCtx, &sidecar.EvsReadArgs{
			RefId: &signed.RefId, Path: path, Version: signed.Version, Fresh: true, MaxByteCount: args.MaxByteCount,
		}, &wire)
		return file, wire.Bytes(), err
	}
	verify := func() {
		t.Helper()
		file, wire, err := read()
		if err != nil || file == nil || file.Path != path || file.RefId != signed.RefId || file.PushId != signed.PushId ||
			file.Version != signed.Version || file.CommitVersion != signed.CommitVersion || file.SignerSidecarId != signed.SignerSidecarId ||
			!bytes.Equal(wire, original.Bytes()) {
			t.Fatalf("the other device did not verify the same signed mailbox file %s: %v", run.checkpoint, err)
		}
	}
	verify()
	if run.chaos {
		block := world.Block(WorldBlockEvs)
		if block.RunCount() != 1 {
			t.Fatal("the private EVS block had already restarted")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the private EVS block: %v", err)
		}
		file, wire, err := read()
		refusal, typed := sidecar.EvsErrorOf(err)
		if file != nil || len(wire) != 0 || !typed || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
			t.Fatalf("the other device did not see a retryable EVS 503 with zero mail bytes %s: %v", run.checkpoint, err)
		}
		if _, available := block.Status(); available || block.RunCount() != 1 {
			t.Fatal("EVS did not stay stopped through the enrolled reader's failed request")
		}
		t.Logf("MAIL-3 seed %s saw a retryable EVS 503 with zero mail bytes %s", run.seed, run.checkpoint)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the private EVS block on the same stores: %v", err)
		}
		if block.RunCount() != 2 {
			t.Fatal("the private EVS block did not start exactly one replacement")
		}
		verify()
		run.faults++
		t.Logf("MAIL-3 seed %s recovered the same signed mailbox file on the other enrolled device %s", run.seed, run.checkpoint)
	}
	run.witnessed = true
}

func (run *userMail3Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	want := 0
	if run.chaos {
		want = 1
	}
	if !run.witnessed || run.faults != want || world.Block(WorldBlockEvs).RunCount() != 1+want {
		t.Fatalf("MAIL-3 signed mailbox witness=%t with %d verified EVS outages, want %d", run.witnessed, run.faults, want)
	}
	run.completed = true
}

func (run *userMail3Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !run.completed {
		t.Fatal("MAIL-3 did not complete its stock qualification")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		run.seed, run.chaos, run.faults)
}

type userMail3ReplyApprovals struct {
	vaultId        sidecar.Id
	sender         *sidecar.Sidecar
	approver       *sidecar.Sidecar
	senderRecord   *sidecar.SidecarRecord
	approverRecord *sidecar.SidecarRecord
}

// What a reply's request binds beside its sender and recipients: its subject, its text and the message that it answers. A
// reply's sum begins with 0xfe, and each value goes after its length in eight bytes.
func userMail3ReplySha256(t testing.TB, args *sidecar.MailReplyArgs) []byte {
	t.Helper()
	if args.InReplyTo == "" || len(args.References) != 0 || len(args.Files) != 0 {
		t.Fatalf("the case answers one message with text alone: %+v", args)
	}
	sum := sha256.New()
	sum.Write([]byte{0xfe})
	for _, value := range [][]byte{[]byte(args.Subject), []byte(args.Text), []byte(args.InReplyTo), binary.BigEndian.AppendUint64(nil, 0)} {
		sum.Write(binary.BigEndian.AppendUint64(nil, uint64(len(value))))
		sum.Write(value)
	}
	return sum.Sum(nil)
}

// The ordinary reply waits for a signed decision on Sam's other device.
func (self *userMail3ReplyApprovals) submit(ctx context.Context, t testing.TB, sender *sidecar.MailClient,
	mx *sidecartest.ScriptedMx, args *sidecar.MailReplyArgs, settings *WorldMailSettings) *sidecar.MailSendResult {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	mailbox, err := sender.SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}
	before, err := mailbox.ListOutbox(step)
	if err != nil {
		t.Fatal(err)
	}
	connections := mx.Connections()
	sent, err := sender.Reply(step, args)
	var pending *sidecar.ApprovalPendingError
	if sent != nil || !errors.As(err, &pending) || pending.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the burner reply did not enter the stock approval gate: %v", err)
	}
	held, err := mailbox.ListOutbox(step)
	if err != nil || mx.Connections() != connections || userMail3NewOutboxEntry(before, held) {
		t.Fatalf("the pending burner reply opened an SMTP connection or queued mail: %v", err)
	}
	if err := self.senderRecord.Flush(step); err != nil {
		t.Fatalf("file the sender's approval request: %v", err)
	}
	filed, err := self.senderRecord.Approvals().Pending(step)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(filed, func(item *sidecar.RecordPendingApproval) bool {
		return item.LogId == self.vaultId && item.Request != nil && item.Request.ApprovalId() == pending.ApprovalId
	})
	requesterId, approverId := self.sender.Identity().SidecarId, self.approver.Identity().SidecarId
	if index < 0 || filed[index].WriterSidecarId != requesterId || filed[index].Request.Action == nil {
		t.Fatal("the burner reply did not file its exact request in Sam's approved vault")
	}
	request := filed[index].Request
	action := request.Action.Action
	if action.GetKind() != uint32(sidecar.SidecarActionMail) || action.GetAlias() != args.From ||
		!slices.Equal(action.GetRecipients(), args.To) || !bytes.Equal(action.GetBodySha256(), userMail3ReplySha256(t, args)) {
		t.Fatal("the filed action did not bind the exact burner, recipient, draft and the message it answers")
	}
	if requesterId == approverId {
		t.Fatal("the signer must be Sam's independent enrolled device")
	}
	approveUserMailDraft(step, t, self.approver, requesterId, pending.ApprovalId, &sidecar.DaemonMailDraftParams{
		From: args.From, To: args.To, Subject: args.Subject, Text: args.Text,
	}, settings)
	if err := self.approverRecord.Flush(step); err != nil {
		t.Fatalf("file the other device's signed approval: %v", err)
	}
	decision, err := self.senderRecord.Approvals().Decision(step, pending.ApprovalId)
	signerKey := self.sender.ConfigFollower().VerifiedState().IdentityKey(approverId)
	if err != nil || decision == nil || decision.Signed == nil || !decision.Binds(request) ||
		!bytes.Equal(decision.Signed.GetSignerId(), approverId.Bytes()) ||
		!bytes.Equal(decision.Decision.GetRequesterSidecarId(), requesterId.Bytes()) ||
		decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) ||
		decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) ||
		bridge.VerifySigned(decision.Signed, sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, bridge.SignedKeyAlgDouble, signerKey) != nil {
		t.Fatalf("the sender did not verify the independent signed response to its exact request: %v", err)
	}
	for {
		sent, err = sender.Reply(step, args)
		if err == nil && sent != nil {
			t.Log("Sam's other device signed the exact burner reply before the sender queued it")
			return sent
		}
		var waiting *sidecar.ApprovalPendingError
		if !errors.As(err, &waiting) || waiting.ApprovalId != pending.ApprovalId {
			t.Fatalf("the stock sender did not use the signed burner approval: %v", err)
		}
		select {
		case <-step.Done():
			t.Fatalf("the signed burner approval did not reach the sender: %v", step.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

func userMail3NewOutboxEntry(before, after [][]byte) bool {
	return slices.ContainsFunc(after, func(key []byte) bool {
		return !slices.ContainsFunc(before, func(previous []byte) bool { return bytes.Equal(previous, key) })
	})
}

// The burned From no longer reaches the outbox or sent folder on either device.
func checkUserMail3BurnedReply(ctx context.Context, t testing.TB, sender, receiver *sidecar.MailClient,
	mx *sidecartest.ScriptedMx, from, to, replyTo string) {
	t.Helper()
	const subject = "Follow-up from an already burned burner"
	args := &sidecar.MailReplyArgs{
		From: from, To: []string{to}, Subject: subject, Text: "The retired address cannot send this reply.", InReplyTo: replyTo,
	}
	mailbox, err := sender.SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}
	before, err := mailbox.ListOutbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	connections, deliveries := mx.Connections(), len(mx.Transactions())
	for _, device := range []*sidecar.MailClient{sender, receiver} {
		result, err := device.Reply(ctx, args)
		if result != nil || !errors.Is(err, sidecar.ErrMailSendFromRefused) {
			t.Fatalf("an enrolled device did not refuse the burned From: %v", err)
		}
		page, err := device.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSent})
		if err != nil || page == nil || page.Next != nil || page.Unreadable != 0 || slices.ContainsFunc(page.Entries, func(entry *sidecar.MailViewEntry) bool {
			return entry.Entry.GetSubject() == subject
		}) {
			t.Fatalf("the refused From left a sent copy or the sent view was incomplete: %v", err)
		}
	}
	after, err := mailbox.ListOutbox(ctx)
	if err != nil || userMail3NewOutboxEntry(before, after) || mx.Connections() != connections || len(mx.Transactions()) != deliveries {
		t.Fatalf("the refused burner reply queued mail or touched the shop's SMTP receiver: %v", err)
	}
	t.Log("Both enrolled devices refused the retired From and the shop received no new transaction")
}

// The wildcard MX can resolve before the serving device applies a new signed burner row.
func awaitBurnerRecipient(ctx context.Context, t testing.TB, receiver *sidecar.MailClient, expected *sidecar.MailBurnerInfo, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	var observed *sidecar.MailBurnerInfo
	for {
		burners, err := receiver.Burners(ctx)
		if err == nil {
			for _, burner := range burners {
				if burner.Label != expected.Label {
					continue
				}
				observed = burner
				if burner.CreatorSidecarId != expected.CreatorSidecarId || burner.MailboxRepoId != expected.MailboxRepoId ||
					burner.CreatedMillis != expected.CreatedMillis || burner.State != protocol.MailBurnerState_MAIL_BURNER_LIVE || burner.Replying {
					t.Fatalf("the serving receiver loaded a different burner record for %q: %+v", expected.Label, burner)
				}
				if burner.Granted {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the serving receiver to grant burner %q: %v (last matching record %+v, list error %v)", expected.Label, ctx.Err(), observed, err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Waits for the stock mail component to compose its sender over the private resolver.
func awaitBurnerSender(ctx context.Context, t testing.TB, client *sidecar.MailClient, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		status, err := client.Status(ctx)
		if err == nil && status.Sender.Running {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the native SMTP sender: %+v, %v (%v)", status, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Reads the terminal status through the same mail API the application wraps. A reply that does not arrive says the last
// status device read and what its mail wrote to its log.
func awaitBurnerSendResult(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, client *sidecar.MailClient, sendId sidecar.Id, domain string, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	mailLines := func() string {
		lines := slices.DeleteFunc(world.SidecarLogLines(device.Name), func(line string) bool {
			return !strings.Contains(line, "[smtp]") && !strings.Contains(line, "[mail]")
		})
		return strings.Join(lines[max(0, len(lines)-80):], "\n")
	}
	read := "none"
	for {
		result, err := client.SendResult(ctx, sendId)
		if err == nil {
			outcomes := []string{}
			for _, outcome := range result.Domains {
				outcomes = append(outcomes, fmt.Sprintf("%+v", *outcome))
			}
			read = fmt.Sprint(outcomes)
		}
		if err == nil && len(result.Domains) == 1 {
			outcome := result.Domains[0]
			if outcome.Outcome == sidecar.SmtpOutcomeSent && outcome.Domain == domain {
				return
			}
			if outcome.Outcome != sidecar.SmtpOutcomeQueued && outcome.Outcome != sidecar.SmtpOutcomeDeferred {
				t.Fatalf("the burner reply ended before reaching the shop: %+v; %s's mail lines:\n%s", outcome, device.Name, mailLines())
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the reply did not reach the shop's MX: the last status read %s, the last answer %v (%v); %s's mail lines:\n%s",
				read, err, ctx.Err(), device.Name, mailLines())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Checks the actual SMTP DATA the fixture's shop accepted and verifies both signatures with DNS keys.
func checkBurnerWireReply(ctx context.Context, t testing.TB, world *World, transaction *sidecartest.MxTransaction, from string, to string, personal string, route *WorldMailDns, subject string, body string, replyTo string) (string, string) {
	t.Helper()
	if !transaction.Secure || !slices.Equal(transaction.Recipients, []string{"<" + to + ">"}) || strings.Contains(transaction.Sender, personal) {
		t.Fatal("the shop's SMTP envelope exposed Sam's regular address or took a different recipient")
	}
	message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
	if err != nil {
		t.Fatal(err)
	}
	sender, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || sender.Address != from || message.Header.Get("Subject") != subject ||
		message.Header.Get("In-Reply-To") != "<"+replyTo+">" || message.Header.Get("References") != "<"+replyTo+">" {
		t.Fatalf("the shop did not read a reply from the expected burner: %v", err)
	}
	// a line over 76 characters is broken by the encoding, so the shop reads the decoded text (RFC 2045 section 6.7)
	if encoding := message.Header.Get("Content-Transfer-Encoding"); encoding != "quoted-printable" {
		t.Fatalf("the reply's body is encoded as %q", encoding)
	}
	text, err := io.ReadAll(io.LimitReader(quotedprintable.NewReader(message.Body), 16*1024))
	if err != nil || strings.TrimSpace(string(text)) != body {
		t.Fatalf("the reply body the shop received: %q (%v)", text, err)
	}
	for _, name := range []string{"Received", "User-Agent", "X-Mailer", "X-Client-Id", "Reply-To", "Bcc"} {
		if _, found := message.Header[textproto.CanonicalMIMEHeaderKey(name)]; found {
			t.Fatalf("the reply exposed the %s header", name)
		}
	}
	if bytes.Contains(transaction.Message, []byte(personal)) || bytes.Contains(transaction.Message, []byte(route.MxHost)) {
		t.Fatal("the reply exposed the personal address or the receiving MX")
	}
	date, err := message.Header.Date()
	if err != nil || date.Second() != 0 || !strings.HasSuffix(message.Header.Get("Date"), " +0000") {
		t.Fatalf("the burner reply's UTC minute date: %v", err)
	}
	messageId := strings.Trim(message.Header.Get("Message-ID"), "<>")
	if !strings.HasSuffix(messageId, "@"+route.Domain) {
		t.Fatal("the reply's Message-ID was outside the burner's domain")
	}
	var selector string
	signatures := message.Header[textproto.CanonicalMIMEHeaderKey("DKIM-Signature")]
	if len(signatures) != 2 {
		t.Fatalf("the shop received %d DKIM signatures", len(signatures))
	}
	for _, signature := range signatures {
		var domain, signatureSelector string
		for _, field := range strings.Split(signature, ";") {
			name, value, _ := strings.Cut(strings.TrimSpace(field), "=")
			switch name {
			case "d":
				domain = strings.TrimSpace(value)
			case "s":
				signatureSelector = strings.TrimSpace(value)
			}
		}
		if domain != route.Domain || signatureSelector == "" || (selector != "" && selector != signatureSelector) {
			t.Fatal("the reply signatures did not use the same selector under the burner domain")
		}
		selector = signatureSelector
	}
	owner := dns.Fqdn(selector + "._domainkey." + route.Domain)
	answer, err := world.AwaitDnsAnswer(ctx, owner, dns.TypeTXT, func(answer *dns.Msg) bool {
		return dnsAnswerSigned(answer, dns.TypeTXT)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, record := range answer.Answer {
		if txt, ok := record.(*dns.TXT); ok && dns.CanonicalName(txt.Hdr.Name) == owner {
			keys = append(keys, strings.Join(txt.Txt, ""))
		}
	}
	if len(keys) != 1 {
		t.Fatalf("the published burner selector answered %d keys", len(keys))
	}
	resolver := moxdns.MockResolver{TXT: map[string][]string{owner: keys}}
	verified, err := moxdkim.Verify(ctx, slog.New(slog.DiscardHandler), resolver, false, func(*moxdkim.Sig) error { return nil }, bytes.NewReader(transaction.Message), false)
	if err != nil || len(verified) != 2 || verified[0].Status != moxdkim.StatusPass || verified[1].Status != moxdkim.StatusPass {
		t.Fatalf("the shop could not verify both burner signatures: %v, %v", verified, err)
	}
	return messageId, selector
}

// Looks for explicit records in the authoritative zone behind the fixture's signed DNS replies.
func checkBurnerDnsRecords(ctx context.Context, t testing.TB, root string, network *WorldNetwork, domain string, explicit bool) {
	t.Helper()
	zone, err := model.GetDnsZoneView(ctx, root, network.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	owner := dns.CanonicalName(dns.Fqdn(domain))
	var copied bool
	for _, record := range zone.RecordSets {
		name := dns.CanonicalName(dns.Fqdn(record.Name))
		if !dns.IsSubDomain(owner, name) {
			continue
		}
		if !explicit {
			t.Fatalf("the wildcard-only burner has an explicit %s record at %s", record.Type, record.Name)
		}
		copied = copied || (name == owner && record.Kind == string(dnsservice.DnsRecordKindCopy))
	}
	if explicit && !copied {
		t.Fatal("the replying burner never acquired a copy of the wildcard records")
	}
}

// A burned label's zone holds its null MX and nothing of its own beside it once its last selector is gone. As any
// name with a row of its own it keeps a copy row, by which the zone's wildcard still answers its other types (QD-1190).
func checkBurnedDnsRecords(ctx context.Context, t testing.TB, root string, network *WorldNetwork, domain string) {
	t.Helper()
	zone, err := model.GetDnsZoneView(ctx, root, network.NetworkId)
	if err != nil {
		t.Fatal(err)
	}
	owner := dns.CanonicalName(dns.Fqdn(domain))
	nullMx := false
	for _, record := range zone.RecordSets {
		name := dns.CanonicalName(dns.Fqdn(record.Name))
		if !dns.IsSubDomain(owner, name) || name == owner && record.Kind == string(dnsservice.DnsRecordKindCopy) {
			continue
		}
		if name != owner || record.Type != "MX" || !slices.Equal(record.Values, []string{"0 ."}) {
			t.Fatalf("the burned label still has a %s record at %s", record.Type, record.Name)
		}
		nullMx = true
	}
	if !nullMx {
		t.Fatal("the burned label has no null MX")
	}
}

// Waits until the dns edge answers domain's MX with RFC 7505's null MX alone, signed.
func awaitBurnedNullMx(ctx context.Context, t testing.TB, world *World, domain string) {
	t.Helper()
	if _, err := world.AwaitDnsAnswer(ctx, domain, dns.TypeMX, func(answer *dns.Msg) bool {
		exchanges := []string{}
		for _, record := range answer.Answer {
			if mx, ok := record.(*dns.MX); ok {
				exchanges = append(exchanges, strconv.Itoa(int(mx.Preference))+" "+mx.Mx)
			}
		}
		return slices.Equal(exchanges, []string{"0 ."}) && dnsAnswerSigned(answer, dns.TypeMX)
	}, nil); err != nil {
		t.Fatalf("mail to a burned label is not refused in DNS: %v", err)
	}
}

// An address filter returns precisely the expected messages from the shared inbox.
func checkBurnerInbox(ctx context.Context, t testing.TB, client *sidecar.MailClient, address string, subjects ...string) {
	t.Helper()
	page, err := client.ListAddress(ctx, address, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox})
	if err != nil || page.Next != nil || page.Unreadable != 0 {
		t.Fatalf("the burner's inbox view could not list its messages: %v", err)
	}
	got := make([]string, 0, len(page.Entries))
	for _, entry := range page.Entries {
		got = append(got, entry.Entry.GetSubject())
	}
	want := slices.Clone(subjects)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the burner's inbox subjects: %q, want %q", got, want)
	}
}

// The old address is refused at the envelope, before any DATA is sent.
func checkBurnerRcptRefused(ctx context.Context, t testing.TB, world *World, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	err := world.DeliverMail(ctx, delivery, settings)
	var reply *textproto.Error
	if !errors.As(err, &reply) || reply.Code != 550 || !strings.HasPrefix(reply.Msg, "5.1.1") || !strings.HasPrefix(err.Error(), "RCPT:") {
		t.Fatalf("the burned label was not refused at RCPT with 550 5.1.1: %v", err)
	}
}

// Runs the production expiry job at its scheduled time using the private fixture's clock input.
func checkBurnerDkimRetirement(ctx context.Context, t testing.TB, world *World, oldRoute *WorldMailDns, oldSelector string, newRoute *WorldMailDns, newSelector string, settings *WorldMailSettings) {
	t.Helper()
	retireCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	var retiredAt time.Time
	for retiredAt.IsZero() {
		key, err := model.FindSmtpDkimKey(retireCtx, oldSelector, oldRoute.Domain)
		if err == nil && key != nil && !key.RetireTime.IsZero() {
			retiredAt = key.RetireTime
			break
		}
		select {
		case <-retireCtx.Done():
			t.Fatalf("the burned label's selector did not retire: %v (%v)", err, retireCtx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
	owner := oldSelector + "._domainkey." + oldRoute.Domain
	if _, err := world.AwaitDnsAnswer(ctx, owner, dns.TypeTXT, func(answer *dns.Msg) bool {
		return dnsAnswerSigned(answer, dns.TypeTXT)
	}, nil); err != nil {
		t.Fatal(err)
	}
	retention := model.DefaultSmtpRetentionSettings()
	result := model.ExpireSmtpDkimKeys(ctx, retiredAt.Add(retention.DkimRetiredKeepTimeout+time.Minute), retention)
	if result.FailedCount != 0 || result.RemovedFromDnsCount != 1 {
		t.Fatalf("expiring the burned label's final selector: %+v", result)
	}
	// The burned label keeps its null MX, so the zone's wildcard says nothing below it (RFC 4592): the key's name holds
	// nothing, which the zone denies under its signature.
	if _, err := world.AwaitDnsAnswer(ctx, owner, dns.TypeTXT, func(answer *dns.Msg) bool {
		return answer.Authoritative && (answer.Rcode == dns.RcodeSuccess || answer.Rcode == dns.RcodeNameError) && len(answer.Answer) == 0 &&
			slices.ContainsFunc(answer.Ns, func(record dns.RR) bool {
				signature, ok := record.(*dns.RRSIG)
				return ok && signature.TypeCovered == dns.TypeSOA
			})
	}, nil); err != nil {
		t.Fatal(err)
	}
	if key, err := model.FindSmtpDkimKey(ctx, newSelector, newRoute.Domain); err != nil || key == nil || !key.RetireTime.IsZero() {
		t.Fatalf("the replacement's selector did not remain live: %v", err)
	}
}
