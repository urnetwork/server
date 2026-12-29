//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's other two journeys: a mailbox whose network fell to Community, and a hosted copy that stays on credits.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// HOME-8, the mail: Dana's card failed and Sam cancelled, and nothing pays for their mailboxes. What Dana has stays and
// opens, a letter among it that came as the plan was over and that her read-only mailbox had not filed. From the worker's
// next look on our servers take no letter for either: each waits with its sender, who is answered to come again. Their
// owners are told the day the mailboxes go. Sam takes hosting again on day 20 and Dana on day 60, before it. What waited
// then arrives, once, and nothing they had is missing.
func TestE2eUserHome8Mail(t *testing.T) {
	requireLoopbackOnly(t, "the mail fixture")
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	closing.leaveOut("the case counts each message once in the mailbox it names and in no other (mailCheckMailbox)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case buys no credits, and TestE2eUserHome8 holds the transfer ledger of the same plans", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case verifies each message's signer and body as its reader opens it (mailCheckMailbox)", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads each mailbox's list and what the sender is told of each send", sidecartest.CaseCheckScreen)
	settings := defaultMailConcurrencySettings()
	settings.NetworkCount, settings.ClientsPerNetwork = 3, 3
	settings.Aliases, settings.Groups = []string{"inbox"}, nil
	settings.SenderTiming.RetryFirstTimeout = 4 * time.Second
	// two letters wait through every step of the clock, and each try of one writes its claim, its start and its answer in
	// the store, which each step's evacuation carries
	settings.SenderTiming.RetryMaxTimeout = 16 * time.Second
	settings.SenderTiming.RetryUnitsPerMessagePerDay = 60
	settings.CaseTimeout = 9 * time.Minute
	settings.SidecarSettings = func(_ string, settings *sidecar.SidecarSettings) {
		settings.Storage.Device.LimitsRefreshInterval = userHome8LimitsInterval
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount, worldSettings.ClientsPerNetwork = settings.NetworkCount, settings.ClientsPerNetwork
		worldSettings.Hosts = defaultE2eHostsSettings()
		worldSettings.Hosts.CaseTimeout = settings.CaseTimeout
		worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		networks := setUpMailNetworks(ctx, t, world, settings, addMailNetworks(ctx, t, world, settings))
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		mail := &userHome8MailCase{t: t, world: world, settings: settings, networks: networks, from: networks[0], ledger: newMailLedger()}
		dana, sam := mail.open(ctx, journey, networks[1]), mail.open(ctx, journey, networks[2])

		// 1. Both had Pro from the App Store and a mailbox in the hosted store, and Dana got a letter. Her card failed and he
		// cancelled.
		store := openUserHome8Store(t, world)
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			userHome8ForgetPlan(ctx, t, mailbox.NetworkId)
			store.subscribe(ctx, mailbox.userHome8Network)
		}
		capture := closing.currentCapture()
		onPro, inTheHour := capture.CanaryText("the letter to Dana on Pro"), capture.CanaryText("the letter to Dana as her plan was over")
		mail.sent(ctx, dana, onPro)
		mail.requireOpens(ctx, dana, mail.awaitEntries(ctx, dana, 1), onPro, false)
		store.cancel(ctx, sam.userHome8Network, server.NowUtc().Add(-time.Hour))
		store.failCard(ctx, dana.userHome8Network, server.NowUtc().Add(-time.Hour))
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			journey.count(ctx, mailbox.userHome8Network)
			mail.awaitReadOnly(ctx, mailbox)
		}

		// 2. Until the worker's next hourly look evs takes a letter still. Dana's devices know that nothing pays, so none files
		// it, and she opens it where it waits.
		mail.sent(ctx, dana, inTheHour)
		entries := mail.awaitEntries(ctx, dana, 2)
		mail.requireOpens(ctx, dana, entries, inTheHour, true)
		mail.requireOpens(ctx, dana, entries, onPro, false)

		// 3. The worker looks. Dana has 90 days and Sam 30, each is told the day, and no letter is taken for either: an outside
		// sender and the case's own are answered to come again, and hold what they send.
		journey.pass(ctx)
		journey.requirePlanEnd(ctx, dana.userHome8Network, false, journey.looked)
		journey.requirePlanEnd(ctx, sam.userHome8Network, true, journey.looked)
		journey.requireNoGrace(ctx, journey.networks...)
		journey.requireMails(ctx)
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		mail.requireRefused(ctx, dana)
		mail.requireRefused(ctx, sam)
		toDana := mail.deferred(ctx, dana, capture.CanaryText("the letter to Dana after her card failed"))
		toSam := mail.deferred(ctx, sam, capture.CanaryText("the letter to Sam after he cancelled"))
		mail.awaitEntries(ctx, sam, 0)
		entries = mail.awaitEntries(ctx, dana, 2)
		mail.requireOpens(ctx, dana, entries, inTheHour, true)
		mail.requireOpens(ctx, dana, entries, onPro, false)
		if run.Chaos {
			// the senders keep what waits while the edge that takes it goes
			if err := world.Restart(WorldBlockMxedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		// 4. Sam takes hosting again on day 20 and Dana on day 60, after every notice that was due by then. Nobody sends
		// anything again. No day counts for either now, and what waited is filed.
		journey.walk(ctx, sam.fell.AddDate(0, 0, 20))
		journey.buyHosting(ctx, sam.userHome8Network)
		mail.arrived(ctx, sam, toSam, 1)
		journey.pass(ctx)
		journey.requireNoPlanEnd(ctx, sam.userHome8Network)
		journey.walk(ctx, dana.fell.AddDate(0, 0, 60).Add(2*time.Hour))
		journey.requirePlanEnd(ctx, dana.userHome8Network, false, dana.planEnd.unpaid)
		mail.requireOpens(ctx, dana, mail.awaitEntries(ctx, dana, 2), inTheHour, true)
		journey.buyHosting(ctx, dana.userHome8Network)
		mail.arrived(ctx, dana, toDana, 3)
		mail.awaitFiled(ctx, dana, 3)
		mail.awaitFiled(ctx, sam, 1)
		journey.pass(ctx)
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			journey.requireNoGrace(ctx, mailbox.userHome8Network)
			journey.requireNoPlanEnd(ctx, mailbox.userHome8Network)
			requireHome5HostedMailStatus(ctx, t, mailbox.api, false)
		}
		journey.requireMails(ctx)
		mail.from.Prover().Stop()
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			entries, err := mailListAll(ctx, mailbox.mail.ReaderMail, settings.Mail.ListEntryCount)
			if err != nil {
				t.Fatal(err)
			}
			mailCheckMailbox(ctx, t, world, mailbox.mail, mail.ledger, entries, map[string]int64{}, map[string]int64{})
			for _, entry := range entries {
				read, err := mailReadEntry(ctx, mailbox.mail.ReaderMail, entry)
				if err != nil {
					t.Fatalf("%s's reader opens a letter: %v", mailbox.Name, err)
				}
				closing.Screens().Showed(mailbox.Name+"'s reader", "mail", read.Read.Entry.GetSubject()+"\n"+read.Read.Text)
			}
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The network is one that had Pro before the hosted store became a compute plan's: its plan goes without a trace, and
// what it paid for beside it stays.
func userHome8ForgetPlan(ctx context.Context, t testing.TB, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		for _, statement := range []string{
			`DELETE FROM compute_tier WHERE network_id = $1`,
			`DELETE FROM subscription_renewal WHERE network_id = $1`,
			`UPDATE transfer_balance SET pro = false WHERE network_id = $1 AND pro`,
		} {
			server.RaisePgResult(tx.Exec(ctx, statement, networkId))
		}
	})
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
	model.UpdateProNetwork(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted || plan.OnCredits {
		t.Fatalf("without its compute plan the network's storage plan is %+v", plan)
	}
}

// A sender's network and the mail it sent the two mailboxes.
type userHome8MailCase struct {
	t        testing.TB
	world    *World
	settings *mailConcurrencySettings
	networks []*mailNetwork
	from     *mailNetwork
	ledger   *mailLedger
}

// A network whose plan ended, and its mailbox.
type userHome8Mailed struct {
	*userHome8Network
	mail *mailNetwork
	api  *sidecar.SidecarApi
}

// Adds a network with mail to the journey, with its receiving device's own way to api.
func (self *userHome8MailCase) open(ctx context.Context, journey *userHome8Journey, network *mailNetwork) *userHome8Mailed {
	self.t.Helper()
	api, err := controlPlaneDeviceApi(ctx, network.Receiver)
	if err != nil {
		self.t.Fatal(err)
	}
	opened := &userHome8Network{WorldNetwork: network.WorldNetwork}
	journey.follow(ctx, opened)
	return &userHome8Mailed{userHome8Network: opened, mail: network, api: api}
}

// The sender's laptop sends one message to the mailbox.
func (self *userHome8MailCase) submit(ctx context.Context, to *userHome8Mailed, token string) *sidecar.MailSendResult {
	self.t.Helper()
	if err := mailNetworkSend(ctx, self.world, self.settings, self.ledger, self.networks, self.from, 0, token, to.mail.Addresses[:1]); err != nil {
		self.t.Fatal(err)
	}
	return self.ledger.get(token).Sent
}

// One message arrives at once.
func (self *userHome8MailCase) sent(ctx context.Context, to *userHome8Mailed, token string) {
	self.t.Helper()
	awaitHome5HostedOutcome(ctx, self.t, self.from, to.mail.Domain, self.submit(ctx, to, token), sidecar.SmtpOutcomeSent, self.settings.Mail)
}

// One message is refused for now, and its sender holds it to try again.
func (self *userHome8MailCase) deferred(ctx context.Context, to *userHome8Mailed, token string) *sidecar.MailSendResult {
	self.t.Helper()
	send := self.submit(ctx, to, token)
	outcome := awaitHome5HostedOutcome(ctx, self.t, self.from, to.mail.Domain, send, sidecar.SmtpOutcomeDeferred, self.settings.Mail)
	if outcome.RetryAfter <= 0 {
		self.t.Fatalf("the sender of %s is told no time to try again: %+v", token, outcome)
	}
	mailbox, err := self.from.SenderMails[1].SmtpMailbox()
	if err != nil {
		self.t.Fatal(err)
	}
	file, err := mailbox.ReadOutbox(ctx, send.EffectKey)
	if err != nil {
		self.t.Fatalf("the sender's other device does not hold %s: %v", token, err)
	}
	file.Close()
	return send
}

// The message that waited arrives by its sender's own next try, once, and the mailbox then holds count.
func (self *userHome8MailCase) arrived(ctx context.Context, to *userHome8Mailed, send *sidecar.MailSendResult, count int) {
	self.t.Helper()
	awaitHome5HostedOutcome(ctx, self.t, self.from, to.mail.Domain, send, sidecar.SmtpOutcomeSent, self.settings.Mail)
	self.awaitEntries(ctx, to, count)
}

// Waits until the network's reader shows count messages.
func (self *userHome8MailCase) awaitEntries(ctx context.Context, of *userHome8Mailed, count int) []*sidecar.MailViewEntry {
	self.t.Helper()
	return awaitHome5HostedMailbox(ctx, self.t, of.mail.ReaderMail, count, self.settings.Mail)
}

// The reader's device opens the message of token among entries, from its deposit where it is one that a read-only mailbox
// has not filed (waiting), else from the mailbox.
func (self *userHome8MailCase) requireOpens(ctx context.Context, of *userHome8Mailed, entries []*sidecar.MailViewEntry, token string, waiting bool) {
	self.t.Helper()
	index := slices.IndexFunc(entries, func(entry *sidecar.MailViewEntry) bool { return strings.Contains(entry.Entry.GetSubject(), token) })
	if index < 0 {
		self.t.Fatalf("%s's reader does not list %s among %d letters", of.Name, token, len(entries))
	}
	entry := entries[index]
	read, err := mailReadEntry(ctx, of.mail.ReaderMail, entry)
	if err != nil || entry.Waiting != waiting || read.Read.Waiting != waiting || !strings.Contains(read.Read.Entry.GetSubject(), token) || !strings.Contains(read.Read.Text, token) {
		self.t.Fatalf("%s's reader does not open %s, unfiled %t: %+v, %+v, %v", of.Name, token, waiting, entry, read, err)
	}
}

// Waits until the network's reader shows count messages, each filed in the mailbox.
func (self *userHome8MailCase) awaitFiled(ctx context.Context, of *userHome8Mailed, count int) {
	self.t.Helper()
	var entries []*sidecar.MailViewEntry
	if err := controlPlaneAwait(ctx, self.settings.Mail.Timeout, self.settings.Mail.RetryInterval, func() (bool, error) {
		listed, err := mailListAll(ctx, of.mail.ReaderMail, self.settings.Mail.ListEntryCount)
		entries = listed
		return err == nil && len(entries) == count && !slices.ContainsFunc(entries, func(entry *sidecar.MailViewEntry) bool { return entry.Waiting }), nil
	}); err != nil {
		self.t.Fatalf("%s's mailbox did not file %d letters: %+v, %v", of.Name, count, entries, err)
	}
}

// Waits until every device of the mailbox's network knows that nothing pays for it, from which on none files a letter.
func (self *userHome8MailCase) awaitReadOnly(ctx context.Context, of *userHome8Mailed) {
	self.t.Helper()
	for _, device := range of.Devices() {
		var limits *sidecar.QuotaLimits
		if err := controlPlaneAwait(ctx, userHome8ShownLimit, 100*time.Millisecond, func() (bool, error) {
			limits, _ = device.Sidecar().StorageLimits()
			return sidecar.MailGraceOf(limits, true).ReadOnly(), nil
		}); err != nil {
			self.t.Fatalf("%s does not hold its mailbox read-only after the plan: %+v, %v", device.Name, limits, err)
		}
	}
}

// An outside sender's letter to the mailbox is answered at its end to come again later, 451 4.3.0, and none of it is kept.
// Any other refusal on the way is tried again, as a sender does.
func (self *userHome8MailCase) requireRefused(ctx context.Context, of *userHome8Mailed) {
	self.t.Helper()
	sender, kind, address := self.world.dnssec.sender, worldSenderAligned, of.mail.Addresses[0]
	from := sender.Address(kind.String())
	message, err := sender.Message(ctx, kind, from, address, "After the plan", "after-the-plan-"+of.NetworkId.String()+"@"+sender.Domain(), "Nobody keeps this letter.")
	if err != nil {
		self.t.Fatal(err)
	}
	settings := *self.settings.Mail
	settings.SenderAddress, settings.SenderHelo = sender.Source(kind), sender.settings.MtaHost
	delivery := &WorldMailDelivery{Dns: of.mail.MailDns, From: from, To: []string{address}, Message: message}
	var answered error
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, time.Second, func() (bool, error) {
		if answered = self.world.DeliverMail(ctx, delivery, &settings); answered == nil {
			return false, errors.New("the receiver took the letter")
		}
		reply := mailSmtpReplyOf(answered)
		return reply != nil && reply.Code == 451 && strings.HasPrefix(reply.Msg, "4.3.0") && strings.HasPrefix(answered.Error(), "the DATA's end:"), nil
	}); err != nil {
		self.t.Fatalf("%s's receiver did not answer 451 4.3.0 at the letter's end: %v (%v)", of.Name, answered, err)
	}
}

// HOME-8 after a compute plan: Dana's 41 GB stay in the hosted store on her credits, with 30 days of them set aside,
// while she keeps Pro and after that ends too. No day counts for them, no notice goes out, and every hour is charged.
func TestE2eUserHome8OnCredits(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	closing.leaveOut("the case counts each hour's charge and the reserve in the step that makes them", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the kept file on Dana's phone, and no signed log records her plan", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		settings := defaultUserTierStorageSettings()
		settings.FileByteCount = 2 * 1024 * 1024
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		answerUserPlanEndStripe(t)
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId
		dana.repoId = dana.createRepo(ctx, "Client films")
		paths := world.write(ctx, dana.laptop, dana.repoId, "films", 8, 4)
		noteText := closing.currentCapture().CanaryText("film note")
		requireUserHomeDowngradeWrite(ctx, t, userHomeDowngradeRepo(t, dana.laptop, dana.repoId), "note.txt", noteText)
		world.scale(world.count(ctx, networkId), 41)
		balance := dana.balance()
		balance.hour(ctx)
		journey := newUserHome8Journey(ctx, t, world.World, closing)
		defer journey.jobs.close()
		network := &userHome8Network{WorldNetwork: dana.network, repo: userHomeDowngradeRepo(t, dana.laptop, dana.repoId)}
		noWindow := func(step string) {
			t.Helper()
			journey.pass(ctx)
			journey.jobs.run(ctx)
			journey.requireNoGrace(ctx, network)
			journey.requireNoPlanEnd(ctx, network)
			if sent := len(journey.mailbox.mails); sent != 0 {
				t.Fatalf("%s: %d owners were told of a deletion", step, sent)
			}
			if state := dana.laptop.Sidecar().StorageStatus(); state.GraceKind != "" || !state.GraceEnd.IsZero() || state.PlanEnd != nil {
				t.Fatalf("%s: the laptop shows a %q window to %s, and after the plan %+v", step, state.GraceKind, state.GraceEnd, state.PlanEnd)
			}
			balance.hour(ctx)
			// the app and ur show the reserve beside the balance
			dana.checkBalance(ctx, balance.nanoUsd)
			if read := userFindRead(ctx, t, dana.phone.app.GetEvs(), userHome8SdkId(t, dana.repoId), "note.txt", 0); string(read.Data) != noteText {
				t.Fatalf("%s: Dana's phone reads %d bytes of her note", step, len(read.Data))
			}
		}

		// 1. The compute plan ends and Pro goes on, which stores at home.
		world.endPlan(ctx, networkId)
		if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierPro || plan.Hosted || !plan.OnCredits {
			t.Fatalf("after the compute plan Dana's storage plan is %+v", plan)
		}
		noWindow("on Pro")

		// 2. Pro ends too, and the worker looks again on each day a notice would have told her of, or the files have gone.
		if err := worldAgeProRows(ctx, networkId, userProEnd(ctx, networkId).Sub(server.NowUtc().Add(-time.Hour))); err != nil {
			t.Fatal(err)
		}
		if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierFree || plan.Hosted || !plan.OnCredits {
			t.Fatalf("on Community Dana's storage plan is %+v", plan)
		}
		if run.Chaos {
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		fell := server.NowUtc()
		for _, days := range []int{0, 31, 61, 84, 91} {
			journey.clock.advanceTo(fell.AddDate(0, 0, days))
			noWindow(fmt.Sprintf("day %d on Community", days))
		}
		client, err := dana.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			body := &bytes.Buffer{}
			if _, err := client.Repo(dana.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, body); err != nil || body.Len() != settings.FileByteCount {
				t.Fatalf("Dana's laptop reads %d bytes of %s: %v", body.Len(), path, err)
			}
		}
		words := dana.checkBalance(ctx, balance.nanoUsd)
		closing.Screens().Showed("phone", "note.txt", noteText)
		closing.Screens().Says("phone", "note.txt", noteText)
		closing.Screens().Showed("laptop", "compute status", words)
		closing.Screens().Says("laptop", "compute status", "Storage reserve  "+userTierStorageCredits(balance.reserveNanoUsd))
		if strings.Contains(words, "due for deletion") {
			t.Fatalf("ur compute status says the store goes:\n%s", words)
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// An id as the app takes it.
func userHome8SdkId(t testing.TB, id sidecar.Id) *sdk.Id {
	t.Helper()
	sdkId, err := sdk.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return sdkId
}
