//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/work"
)

// TestE2eUserPay3WalletMailContinuity receives new mail on the network whose
// compute wallet the registered suspension job takes through grace and suspension.
func TestE2eUserPay3WalletMailContinuity(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	requireUserHomeDowngradePrivateNetwork(t)
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newPay3WalletMailWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		network := world.addNetwork(ctx, "pay3-mail-continuity", 2, world.configureStripeBuyer)
		note := closing.tierNote(ctx, t, network)
		owner, receiver := network.Owner(), network.Clients[1]
		ownerIdentity, receiverIdentity := owner.Sidecar().Identity(), receiver.Sidecar().Identity()
		if ownerIdentity == nil || receiverIdentity == nil || ownerIdentity.NetworkId != network.NetworkId ||
			receiverIdentity.NetworkId != network.NetworkId || ownerIdentity.SidecarId == receiverIdentity.SidecarId {
			t.Fatal("the wallet owner and MX receiver must be distinct enrolled devices on the same network")
		}

		const initialCredits = 10
		const initial = initialCredits * computeLedgerCredit
		const firstSpend = 7 * computeLedgerCredit
		const remaining = initial - firstSpend
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: network.NetworkId, hourly: computeLedgerCredit / 4})
		computeledger.RegisterComputeSpendableService("pay3-mail-continuity", computeLedgerStripeBuyer{networkId: network.NetworkId})
		client := world.client(owner)
		job := work.RegisteredJob(work.ComputeJobSuspend)
		if job == nil {
			t.Fatal("the registered compute suspension job is missing")
		}
		runReview := func() {
			t.Helper()
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered compute suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}
		readWallet := func(state sidecar.ComputeAccountState, amount int64) *sidecar.ComputeBalance {
			t.Helper()
			wallet, err := client.Balance(ctx)
			if err != nil || wallet == nil || wallet.State != state || wallet.BalanceNanoUsd != amount ||
				wallet.AvailableNanoUsd != amount || wallet.HeldNanoUsd != 0 {
				t.Fatalf("wallet = %+v, %v, want %s with %d available and no holds", wallet, err, state, amount)
			}
			return wallet
		}
		requireWalletUnchanged := func(before *sidecar.ComputeBalance, step string) {
			t.Helper()
			after := readWallet(before.State, before.BalanceNanoUsd)
			if after.Version != before.Version {
				t.Fatalf("%s changed the %s wallet from version %d to %d", step, before.State, before.Version, after.Version)
			}
		}

		world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		active := readWallet(sidecar.ComputeAccountStateActive, initial)
		smoke := defaultWorldSmokeSettings()
		smoke.Mail.Alias = "inbox"
		mailSettings := smoke.Mail.Mail
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(smoke.Mail.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		world.awaitApiProjection(ctx, owner)
		mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
		requireWalletUnchanged(active, "mail setup and initial delivery")
		ownerMailbox, ok := worldMemberMailboxId(owner)
		if !ok || mailbox.Reader != owner || mailbox.MailboxId != ownerMailbox {
			t.Fatal("the mail reader did not open the wallet owner's enrolled mailbox")
		}
		baseline, err := world.AwaitMailMessage(ctx, owner, mailbox.Mail, smoke.Mail.Subject, nil, mailSettings)
		if err != nil || baseline.Read.RepoId != mailbox.MailboxId {
			t.Fatalf("read the previously acknowledged message in the wallet owner's mailbox: %v", err)
		}
		requireOfflineMailCount(t, ctx, mailbox.Mail, 1)

		_, domain, ok := strings.Cut(mailbox.Address, "@")
		sender := world.dnssec.sender
		if !ok || !strings.HasSuffix(domain, ".example") || sender == nil || !strings.HasSuffix(sender.Domain(), ".example") {
			t.Fatal("the mail fixture requires private reserved sender and recipient domains")
		}
		receiverKey, err := receiver.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := receiverKey.SpkiSha256()
		route, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		deliverySettings := *mailSettings
		deliverySettings.SenderAddress = sender.Source(worldSenderAligned)
		deliverySettings.SenderHelo = sender.settings.MtaHost
		from := sender.Address("pay3-continuity")
		receive := func(wallet *sidecar.ComputeBalance, mailboxCount int) {
			t.Helper()
			subject := "PAY-3 mail during " + string(wallet.State)
			messageId := "pay3-" + string(wallet.State) + "@" + sender.Domain()
			body := "The enrolled mailbox received this message while the wallet was " + string(wallet.State) + "."
			message, err := sender.Message(ctx, worldSenderAligned, from, mailbox.Address, subject, messageId, body)
			if err != nil {
				t.Fatal(err)
			}
			delivery := &WorldMailDelivery{Dns: route, From: from, To: []string{mailbox.Address}, Message: message}
			if err := world.DeliverMail(ctx, delivery, &deliverySettings); err != nil {
				t.Fatalf("SMTP did not acknowledge DATA in wallet state %s: %v", wallet.State, err)
			}
			got, err := world.AwaitMailMessage(ctx, owner, mailbox.Mail, subject, nil, mailSettings)
			if err != nil {
				t.Fatal(err)
			}
			worldSmokeMailCheck(t, owner, got, from, messageId, body, sidecar.MailTrustUntrusted)
			auth := got.Entry.Entry.GetAuthResults()
			if got.Read.RepoId != mailbox.MailboxId || auth == nil || auth.GetDkim() != protocol.DkimVerdict_DKIM_PASS ||
				auth.GetSpf() != protocol.SpfVerdict_SPF_PASS || auth.GetDmarc() != protocol.DmarcVerdict_DMARC_PASS ||
				auth.GetChecksIncomplete() || auth.GetEvidenceUnavailable() {
				t.Fatalf("mail during %s was read from repo %s with reception results %+v", wallet.State, got.Read.RepoId, auth)
			}
			requireOfflineMailCount(t, ctx, mailbox.Mail, mailboxCount)
			requireWalletUnchanged(wallet, "SMTP delivery and mailbox ingest")
		}

		world.settleInference(ctx, owner, firstSpend)
		world.book(ctx, network.NetworkId, 1)
		runReview()
		readWallet(sidecar.ComputeAccountStateLow, remaining)
		world.settleInference(ctx, owner, remaining)
		world.book(ctx, network.NetworkId, 1)
		empty := readWallet(sidecar.ComputeAccountStateLow, 0)
		graceStart := world.clock.Now()
		runReview()
		grace := readWallet(sidecar.ComputeAccountStateGrace, 0)
		if grace.Version != empty.Version+1 {
			t.Fatalf("entering grace advanced the wallet from %d to %d", empty.Version, grace.Version)
		}
		receive(grace, 2)

		deadline := graceStart.Add(world.settings.GraceMaxAge)
		world.clock.AdvanceTo(deadline.Add(-time.Millisecond))
		runReview()
		requireWalletUnchanged(grace, "the review before the grace deadline")
		world.clock.AdvanceTo(deadline)
		runReview()
		suspended := readWallet(sidecar.ComputeAccountStateSuspended, 0)
		if suspended.Version != grace.Version+1 {
			t.Fatalf("suspending the wallet advanced it from %d to %d", grace.Version, suspended.Version)
		}
		receive(suspended, 3)

		again, err := world.AwaitMailMessage(ctx, owner, mailbox.Mail, smoke.Mail.Subject, nil, mailSettings)
		if err != nil || again.Read.RepoId != mailbox.MailboxId ||
			!bytes.Equal(again.Entry.Entry.GetId(), baseline.Entry.Entry.GetId()) || again.Read.Text != baseline.Read.Text {
			t.Fatalf("read the same acknowledged pre-grace message after suspension: %v", err)
		}
		closing.expectWallets(ctx, t, &payWallet{
			network: network, credited: initial, files: []*caseRepoFile{note},
			kindSpent: map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: initial},
			// the letters its mailbox took in every state of the wallet
			draws:      map[string]int64{sidecar.QuotaMeterMx: int64(len(smoke.Mail.Subject))},
			statements: []string{"sidecar_admit", "repo_create", "repo_grant", "repo_create(mailcfg)", "repo_create(mailbox)"},
			says:       []string{"state      " + string(sidecar.ComputeAccountStateSuspended)},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}

func newPay3WalletMailWorld(t testing.TB) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	caseCloseRunning.Load().join(settings)
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
	configureComputeLedgerWorld(settings, "")
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute in the received-mail world: %v", err)
	}
	return world
}
