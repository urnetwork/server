//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// TestE2eUserPay3TeamNotices checks compute push and billing mail on a Team
// with a signed Billing Admin and two independently invited Members. A
// synthetic running rate supplies the floor for the real suspension worker.
func TestE2eUserPay3TeamNotices(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		mailbox := &pay3BillingMailbox{}
		previousSender := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(previousSender)
		mailSession := session.Testing_CreateClientSession(ctx, nil)
		defer mailSession.Cancel()
		deliverMail := func() []pay3BillingMail {
			t.Helper()
			start := len(mailbox.messages)
			result, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, mailSession)
			sent := mailbox.messages[start:]
			if err != nil || result == nil || result.SentCount != len(sent) || result.RetryCount != 0 || result.AbandonCount != 0 || result.More {
				t.Fatalf("deliver the account message outbox: %+v, %v, captured %d sends", result, err, len(sent))
			}
			return sent
		}
		requireEmptyMail := func() {
			t.Helper()
			if sent := deliverMail(); len(sent) != 0 {
				t.Fatalf("the outbox delivered extra messages: %+v", sent)
			}
		}

		settings := DefaultWorldTeamSettings()
		settings.Name = "pay3notices"
		settings.OwnerDeviceCount = 1
		settings.OwnerDeviceSettings = world.configureStripeBuyer
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("enroll the Team: %v", err)
		}
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		firstMember := addUserPay6Member(ctx, t, team, "pay3-notice-first-member", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		secondMember := addUserPay6Member(ctx, t, team, "pay3-notice-second-member", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		billing := addUserPay6Member(ctx, t, team, "pay3-notice-billing", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 1)
		networkId := sidecar.Id(team.NetworkId)
		var devices []*sidecart3.T3Device
		members := map[sidecar.Id]bool{}
		emails := map[string]bool{}
		clientIds := map[sidecar.Id]bool{}
		for _, participant := range []struct {
			member      *WorldTeamMember
			role        model.NetworkMemberRole
			deviceCount int
		}{
			{team.Owner, model.NetworkMemberRoleOwner, 1},
			{firstMember, model.NetworkMemberRoleMember, 1},
			{secondMember, model.NetworkMemberRoleMember, 1},
			{billing, model.NetworkMemberRoleBillingAdmin, 1},
		} {
			member := participant.member
			if member.MemberId == (sidecar.Id{}) || members[member.MemberId] || member.Email == "" || emails[member.Email] {
				t.Fatalf("each participant must have a distinct membership and sign-in address: %s", member.Name)
			}
			members[member.MemberId] = true
			emails[member.Email] = true
			if err := team.AwaitServerRole(ctx, member, participant.role); err != nil {
				t.Fatal(err)
			}
			clients := member.Devices()
			if len(clients) != participant.deviceCount {
				t.Fatalf("%s enrolled %d devices, want %d", member.Name, len(clients), participant.deviceCount)
			}
			for _, device := range clients {
				identity := device.Sidecar().Identity()
				if identity == nil || identity.NetworkId != networkId || device.MemberId != member.MemberId ||
					identity.ClientId == (sidecar.Id{}) || clientIds[identity.ClientId] {
					t.Fatalf("%s did not enroll a distinct client for %s in the Team", device.Name, member.Name)
				}
				clientIds[identity.ClientId] = true
				world.awaitApiProjection(ctx, device)
			}
			devices = append(devices, clients...)
		}

		// The signed invitations can owe security messages. Complete setup's
		// outbox work before observing any compute state changes.
		for _, message := range deliverMail() {
			if message.kind != "" || message.templateName == "compute_notice" {
				t.Fatalf("Team enrollment owed an unexpected compute notice: %+v", message)
			}
		}
		requireEmptyMail()

		const initialCredits = 10
		const initialBalance = initialCredits * computeLedgerCredit
		const lowBalance = 3 * computeLedgerCredit
		const recoveryCredits = 25
		const recoveryBalance = recoveryCredits * computeLedgerCredit
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: networkId, hourly: computeLedgerCredit / 4})
		computeledger.RegisterComputeSpendableService("pay3-team-notices", computeLedgerStripeBuyer{networkId: networkId})
		job := work.RegisteredJob(work.ComputeJobSuspend)
		if job == nil {
			t.Fatal("the wallet suspension job is missing")
		}
		runReview := func() {
			t.Helper()
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered wallet suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}

		ownerDevice := team.Owner.Devices()[0]
		owner := world.client(ownerDevice)
		readWallet := func(state sidecar.ComputeAccountState, balance int64) *sidecar.ComputeBalance {
			t.Helper()
			wallet, err := owner.Balance(ctx)
			if err != nil || wallet == nil || wallet.State != state || wallet.BalanceNanoUsd != balance ||
				wallet.AvailableNanoUsd != balance || wallet.HeldNanoUsd != 0 {
				t.Fatalf("the Team wallet: %+v, %v, want %s with balance %d and no holds", wallet, err, state, balance)
			}
			return wallet
		}
		initialIntent, _ := world.purchase(ctx, owner, &sidecar.ComputeCheckoutArgs{Credits: initialCredits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		wallet := readWallet(sidecar.ComputeAccountStateActive, initialBalance)
		requireEmptyMail()
		watches := observePay3Devices(ctx, world, devices...)
		transitions := 0
		requireStable := func() {
			t.Helper()
			runReview()
			if after := readWallet(wallet.State, wallet.BalanceNanoUsd); after.Version != wallet.Version {
				t.Fatalf("repeating the review at %s changed wallet version %d to %d", wallet.State, wallet.Version, after.Version)
			}
			for _, watch := range watches {
				watch.requireHints(ctx, t, transitions)
				watch.requireNoEvent(t)
			}
		}
		observeTransition := func(state sidecar.ComputeAccountState, balance int64) {
			t.Helper()
			transitions++
			for _, watch := range watches {
				watch.requireHints(ctx, t, transitions)
				watch.awaitEvent(ctx, t, wallet.State, state)
			}
			after := readWallet(state, balance)
			if after.Version <= wallet.Version {
				t.Fatalf("the move to %s kept wallet version %d (previous %d)", state, after.Version, wallet.Version)
			}
			for _, watch := range watches {
				if notice := watch.client.LowNotice(); notice == nil || notice.Version != after.Version {
					t.Fatalf("device %s saw notice %+v, want committed wallet version %d", watch.id, notice, after.Version)
				}
			}
			wallet = after
			requireStable()
		}
		requireTeamMail := func(kind computeledger.ComputeNoticeKind, subjectPrefix, body string) {
			t.Helper()
			remaining := map[string]bool{team.Owner.Email: true, billing.Email: true}
			subject := subjectPrefix + "your URnetwork network " + team.networkName
			for _, message := range deliverMail() {
				if !remaining[message.recipient] {
					t.Fatalf("the %s notice went to an unexpected or repeated recipient %q, still waiting for %v", kind, message.recipient, remaining)
				}
				if message.kind != kind || message.templateName != "compute_notice" ||
					message.subject != subject || !strings.Contains(message.body, body) {
					t.Fatalf("the %s mail has the wrong content: %+v, want subject %q and body containing %q", kind, message, subject, body)
				}
				delete(remaining, message.recipient)
			}
			if len(remaining) != 0 {
				t.Fatalf("the %s notice missed billing recipients: %v", kind, remaining)
			}
			requireEmptyMail()
		}

		world.settleInference(ctx, ownerDevice, initialBalance-lowBalance)
		world.book(ctx, networkId, 1)
		runReview()
		observeTransition(sidecar.ComputeAccountStateLow, lowBalance)
		requireTeamMail(computeledger.ComputeNoticeLow, "Compute credit is running low on ", "$3.00 of compute credit left")

		world.settleInference(ctx, ownerDevice, lowBalance)
		world.book(ctx, networkId, 1)
		graceStarted := world.clock.Now()
		runReview()
		observeTransition(sidecar.ComputeAccountStateGrace, 0)
		requireTeamMail(computeledger.ComputeNoticeGrace, "Compute credit ran out on ", "has run out of compute credit ($0.00)")

		deadline := graceStarted.Add(world.settings.GraceMaxAge)
		world.clock.AdvanceTo(deadline.Add(-time.Millisecond))
		requireStable()
		requireEmptyMail()
		world.clock.AdvanceTo(deadline)
		runReview()
		observeTransition(sidecar.ComputeAccountStateSuspended, 0)
		requireTeamMail(computeledger.ComputeNoticeSuspended, "Compute is suspended on ", "is suspended ($0.00)")

		// Stripe's session expiration follows wall time, which the suspended
		// wallet's test clock has advanced past. FakeStripe enforces its expiry.
		checkout, err := owner.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: recoveryCredits})
		if err != nil || checkout == nil {
			t.Fatalf("open the private recovery checkout: %+v, %v", checkout, err)
		}
		sessionId, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("recovery checkout did not return a mock Stripe session")
		}
		intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "pay3-team-recovery"})
		if err != nil || intentId == "" || intentId == initialIntent {
			t.Fatalf("complete the distinct mock recovery payment: %q, %v", intentId, err)
		}
		const captureRoute = "POST /v1/payment_intents/{id}/capture"
		beforeCapture := world.stripe.RequestCount(captureRoute)
		for _, event := range []struct{ kind, id string }{
			{"payment_intent.amount_capturable_updated", intentId},
			{"payment_intent.succeeded", intentId},
			{"checkout.session.completed", sessionId},
		} {
			if err := world.deliverStripeObject(ctx, event.kind, event.id); err != nil {
				t.Fatalf("deliver the signed recovery event %s: %v", event.kind, err)
			}
		}
		if captures := world.stripe.RequestCount(captureRoute) - beforeCapture; captures != 1 {
			t.Fatalf("the recovery and its replay made %d captures, want one", captures)
		}
		world.checkCharge(intentId, recoveryBalance, 0)
		observeTransition(sidecar.ComputeAccountStateActive, recoveryBalance)
		requireEmptyMail()
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, credited: initialBalance + recoveryBalance, files: []*caseRepoFile{note},
			kindSpent: map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: initialBalance},
			statements: []string{"repo_create(directory)", "repo_create", "repo_grant", "member_admit", "sidecar_admit", "member_admit", "sidecar_admit",
				"member_admit", "sidecar_admit"},
			says: []string{"state      " + string(sidecar.ComputeAccountStateActive)},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
	t.Log("the devices of the Owner, Billing Admin and two ordinary members observed each wallet transition once. The Owner and Billing Admin each received one email per billing notice")
}
