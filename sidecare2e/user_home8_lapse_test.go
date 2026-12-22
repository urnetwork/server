//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's other two journeys: a mailbox whose network fell to Community, and a hosted copy that stays on credits.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// HOME-8, the mail: Dana's card failed, and mail reaches her mailbox until it holds as much as the plan she had
// allows. Her devices show and open it from where it was left, since the mailbox itself takes no write. Sam cancelled,
// and mail for him waits with its senders from the first day. Sam takes hosting again on day 20 and Dana on day 60. What
// waited then arrives, and Dana's mailbox keeps what came while her plan was over.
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
	settings.SenderTiming.RetryMaxTimeout = 8 * time.Second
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
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		networks := setUpMailNetworks(ctx, t, world, settings, addMailNetworks(ctx, t, world, settings))
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		mail := &userHome8MailCase{t: t, world: world, settings: settings, networks: networks, from: networks[0], ledger: newMailLedger()}
		dana, sam := mail.open(ctx, journey, networks[1]), mail.open(ctx, journey, networks[2])

		// 1. Both had Pro from the App Store and a mailbox in the hosted store. Her card failed and he cancelled.
		store := openUserHome8Store(t, world)
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			userHome8ForgetPlan(ctx, t, mailbox.NetworkId)
			store.subscribe(ctx, mailbox.userHome8Network)
		}
		store.cancel(ctx, sam.userHome8Network, server.NowUtc().Add(-time.Hour))
		store.failCard(ctx, dana.userHome8Network, server.NowUtc().Add(-time.Hour))
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			journey.count(ctx, mailbox.userHome8Network)
		}
		journey.pass(ctx)
		journey.requireGrace(ctx, dana.userHome8Network, model.NetworkDowngradeGraceKindLapse, dana.fell.AddDate(0, 0, 90))
		journey.requireGrace(ctx, sam.userHome8Network, model.NetworkDowngradeGraceKindChosen, sam.fell.AddDate(0, 0, 30))

		// 2. Dana's mail keeps arriving. Mail for Sam is answered to come back later and stays with who sent it.
		requireHome5HostedMailStatus(ctx, t, dana.api, false)
		requireHome5HostedMailStatus(ctx, t, sam.api, true)
		mail.sent(ctx, dana, "home8-in-the-lapse")
		mail.requireWaiting(ctx, dana, mail.awaitEntries(ctx, dana, 1)[0], "home8-in-the-lapse")
		mail.awaitRefused(ctx, sam)
		toSam := mail.deferred(ctx, sam, "home8-after-the-cancellation")
		mail.awaitEntries(ctx, sam, 0)

		// 3. Dana's mailbox reaches what her old plan allowed.
		journey.count(ctx, dana.userHome8Network)
		grace, err := model.GetNetworkDowngradeGrace(ctx, dana.NetworkId)
		if err != nil || grace == nil || grace.PaidStorageLimitByteCount <= grace.StoredByteCount {
			t.Fatalf("Dana's lapse leaves her mail no room: %+v, %v", grace, err)
		}
		clearLimit, err := worldSetNetworkLimit(ctx, dana.NetworkId, "storage", grace.StoredByteCount)
		if err != nil {
			t.Fatal(err)
		}
		mail.awaitRefused(ctx, dana)
		requireHome5HostedMailStatus(ctx, t, dana.api, true)
		toDana := mail.deferred(ctx, dana, "home8-at-the-old-limit")
		mail.awaitEntries(ctx, dana, 1)
		if run.Chaos {
			// the senders keep what waits while the edge that takes it goes
			if err := world.Restart(WorldBlockMxedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		// 4. Sam takes hosting again on day 20 and Dana on day 60. Nobody sends anything again.
		journey.clock.advanceTo(sam.fell.AddDate(0, 0, 20))
		journey.pass(ctx)
		journey.buyHosting(ctx, sam.userHome8Network)
		mail.arrived(ctx, sam, toSam, 1)
		journey.clock.advanceTo(dana.fell.AddDate(0, 0, 60).Add(-userHome8LookAround))
		journey.pass(ctx)
		clearLimit()
		journey.buyHosting(ctx, dana.userHome8Network)
		mail.arrived(ctx, dana, toDana, 2)
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			journey.requireNoGrace(ctx, mailbox.userHome8Network)
			requireHome5HostedMailStatus(ctx, t, mailbox.api, false)
		}
		mail.from.Prover().Stop()
		for _, mailbox := range []*userHome8Mailed{dana, sam} {
			entries, err := mailListAll(ctx, mailbox.mail.ReaderMail, settings.Mail.ListEntryCount)
			if err != nil {
				t.Fatal(err)
			}
			mailCheckMailbox(ctx, t, world, mailbox.mail, mail.ledger, entries, map[string]int64{}, map[string]int64{})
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

func (self *userHome8MailCase) open(ctx context.Context, journey *userHome8Journey, network *mailNetwork) *userHome8Mailed {
	self.t.Helper()
	api, err := controlPlaneDeviceApi(ctx, network.Receiver)
	if err != nil {
		self.t.Fatal(err)
	}
	opened := &userHome8Network{WorldNetwork: network.WorldNetwork}
	journey.networks = append(journey.networks, opened)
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

func (self *userHome8MailCase) awaitEntries(ctx context.Context, of *userHome8Mailed, count int) []*sidecar.MailViewEntry {
	self.t.Helper()
	return awaitHome5HostedMailbox(ctx, self.t, of.mail.ReaderMail, count, self.settings.Mail)
}

// The reader's device opens the message of token from its deposit, which its read-only mailbox has not filed.
func (self *userHome8MailCase) requireWaiting(ctx context.Context, of *userHome8Mailed, entry *sidecar.MailViewEntry, token string) {
	self.t.Helper()
	read, err := mailReadEntry(ctx, of.mail.ReaderMail, entry)
	if err != nil || !entry.Waiting || !read.Read.Waiting || !strings.Contains(read.Read.Entry.GetSubject(), token) || !strings.Contains(read.Read.Text, token) {
		self.t.Fatalf("%s's reader does not open %s where it waits: %+v, %+v, %v", of.Name, token, entry, read, err)
	}
}

// Waits until the mailbox's receiver answers a sender to come back later, before it takes any of the message.
func (self *userHome8MailCase) awaitRefused(ctx context.Context, of *userHome8Mailed) {
	self.t.Helper()
	stopAfterRcpt := errors.New("the probe ends before DATA")
	probe := &WorldMailDelivery{
		Dns: of.mail.MailDns, From: self.world.dnssec.sender.Address("probe"), To: of.mail.Addresses[:1],
		AfterRcpt: func() error { return stopAfterRcpt },
	}
	var answered error
	if err := controlPlaneAwait(ctx, userHome8ShownLimit, time.Second, func() (bool, error) {
		answered = self.world.DeliverMail(ctx, probe, self.settings.Mail)
		reply := mailSmtpReplyOf(answered)
		return reply != nil && reply.Code == 452 && strings.HasPrefix(reply.Msg, "4.2.2 ") && strings.HasPrefix(answered.Error(), "RCPT:"), nil
	}); err != nil {
		self.t.Fatalf("%s's receiver did not answer 452 4.2.2 at RCPT: %v (%v)", of.Name, answered, err)
	}
}

// HOME-8 after a compute plan: Dana's 41 GB stay in the hosted store on her credits, with 30 days of them set aside,
// while she keeps Pro and after that ends too. No free window starts, no warning goes out, and every hour is charged.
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
		settings.FileByteCount = 2 << 20
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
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
			if sent := len(journey.mailbox.mails); sent != 0 {
				t.Fatalf("%s: %d owners were warned of a deletion", step, sent)
			}
			if state := dana.laptop.Sidecar().StorageStatus(); state.GraceKind != "" || !state.GraceEnd.IsZero() {
				t.Fatalf("%s: the laptop shows a %s window to %s", step, state.GraceKind, state.GraceEnd)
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

		// 2. Pro ends too, and the worker looks again on each day a window would have warned her or ended.
		if err := worldAgeProRows(ctx, networkId, userHome8ProEnd(ctx, networkId).Sub(server.NowUtc().Add(-time.Hour))); err != nil {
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

func userHome8SdkId(t testing.TB, id sidecar.Id) *sdk.Id {
	t.Helper()
	sdkId, err := sdk.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	return sdkId
}

// HOME-8's moves home: the hosted copy, its mail first and its signed log, moves to Sam's NAS before a window ends, and
// a network that had a compute plan does the same.
func TestE2eUserHome8MoveDown(t *testing.T) {
	t.Skip("HOME-8's move from the hosted store to a local one is not built: sidecar/storage_migrate_whole.go refuses a whole move " +
		"(errStorageMigrateWholeIncomplete: its log handover, config and repo copy are not wired), the core proposes no migration for a downgrade or a lapse " +
		"(sdk/sidecar_storage_bar.go), so ST14 leads to no Move, and the sdk answers Migrate as not built (sdk/sidecar_storage_migrations.go)")
}

// HOME-8's ST14 line after a failed card: "Your Pro payment didn't go through", beside Update payment.
func TestE2eUserHome8PaymentNamed(t *testing.T) {
	t.Skip("ST14 cannot tell a known failed payment from an unknown reason: GET /sidecar/limits gives a device the window's kind and end alone " +
		"(sidecar.QuotaLimits.GraceKind and GraceEndTime), and network_quota_state keeps no reason beside the kind, so no app can name the payment")
}
