//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Check attended recovery separately from invoice suspension and reversal.
package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An attended payment with a card that requires authentication cannot
// authorize a later charge. Check notices and manual recovery on both devices.
func TestE2eUserPay3MockAuthenticationRecovery(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.addNetwork(ctx, "pay3-mock-auth-recovery", 2, world.configureStripeBuyer)
		note := closing.tierNote(ctx, t, buyer)
		device := buyer.Owner()
		client := world.client(device)
		networkId := sidecar.Id(buyer.NetworkId)
		computeledger.RegisterComputeSpendableService("pay3-mock-auth-recovery", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()

		const credits = 10
		const pack = credits * computeLedgerCredit
		const spend = 7 * computeLedgerCredit
		const lowBalance = pack - spend
		const attemptsRoute = "POST /v1/payment_intents"
		const captureRoute = "POST /v1/payment_intents/{id}/capture"
		requirePay3LegacyRefused(ctx, world, client, credits, pay3Block)
		initialCheckout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: credits})
		if err != nil || initialCheckout == nil {
			t.Fatalf("open initial private checkout: %+v, %v", initialCheckout, err)
		}
		sessionId, ok := strings.CutPrefix(initialCheckout.Url, world.checkoutUrlBase)
		if !ok || sessionId == "" {
			t.Fatal("initial checkout did not return a private mock session")
		}
		initialIntent, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{
			Label: "pay3-authentication-card", Behavior: computetest.FakeStripeCardRequiresAuthentication,
		})
		if err != nil || initialIntent == "" {
			t.Fatalf("complete attended initial checkout on the mock card: %q, %v", initialIntent, err)
		}
		for _, event := range []struct{ kind, identifier string }{
			{"payment_intent.amount_capturable_updated", initialIntent},
			{"payment_intent.succeeded", initialIntent},
			{"checkout.session.completed", sessionId},
		} {
			if err := world.deliverStripeObject(ctx, event.kind, event.identifier); err != nil {
				t.Fatalf("deliver initial checkout event %s: %v", event.kind, err)
			}
		}
		world.checkCharge(initialIntent, pack, 0)
		setting, err := client.Paygo(ctx)
		if err != nil || setting == nil || setting.State != "off" {
			t.Fatalf("an attended purchase enabled the meter: %+v, %v", setting, err)
		}

		requirePay3BillingMail(ctx, t, buyer, nil)
		watches := observePay3Devices(ctx, world, buyer.Clients...)
		world.settleInference(ctx, device, spend)
		world.book(ctx, networkId, 1)
		review, err := computeledger.ComputeSuspendEvaluate(world.env, ctx, world.settings, networkId)
		if err != nil || review == nil || !review.Changed || review.From != computemodel.ComputeAccountStateActive ||
			review.To != computemodel.ComputeAccountStateLow {
			t.Fatalf("the settled wallet should go low: %+v, %v", review, err)
		}
		same, err := computeledger.ComputeSuspendEvaluate(world.env, ctx, world.settings, networkId)
		if err != nil || same == nil || same.Changed || same.Version != review.Version {
			t.Fatalf("repeating the low balance review changed the ledger: %+v, %v", same, err)
		}
		for _, watch := range watches {
			watch.requireHints(ctx, t, 1)
			watch.awaitEvent(ctx, t, sidecar.ComputeAccountStateActive, sidecar.ComputeAccountStateLow)
		}
		requirePay3BillingMail(ctx, t, buyer, &pay3BillingMail{
			kind: computeledger.ComputeNoticeLow, subject: "Compute credit is running low",
			body: "$3.00 of compute credit left",
		})
		low, err := client.Balance(ctx)
		if err != nil || low == nil || low.BalanceNanoUsd != lowBalance || low.AvailableNanoUsd != lowBalance ||
			low.HeldNanoUsd != 0 || low.State != sidecar.ComputeAccountStateLow {
			t.Fatalf("wallet before the meter sweep: %+v, %v", low, err)
		}

		events := len(world.stripe.Events().All())
		attempts := world.stripe.RequestCount(attemptsRoute)
		captures := world.stripe.RequestCount(captureRoute)
		for range 2 {
			retry, err := computeledger.ComputeAutoRenewRun(world.env, ctx, world.settings, nil)
			if err != nil || retry == nil || retry.NetworkCount != 0 ||
				world.stripe.RequestCount(attemptsRoute) != attempts || world.stripe.RequestCount(captureRoute) != captures ||
				len(world.stripe.Events().All()) != events {
				t.Fatalf("a low balance without a mandate triggered a card attempt: %+v, %v", retry, err)
			}
		}
		requirePay3BillingMail(ctx, t, buyer, nil)
		for _, watch := range watches {
			watch.requireHints(ctx, t, 1)
			watch.requireNoEvent(t)
		}
		off, err := client.Paygo(ctx)
		if err != nil || off == nil || off.State != "off" || off.PeriodBlocksNanoUsd != 0 {
			t.Fatalf("a low balance enabled a meter: %+v, %v", off, err)
		}
		unchanged, err := client.Balance(ctx)
		if err != nil || unchanged == nil || unchanged.BalanceNanoUsd != low.BalanceNanoUsd ||
			unchanged.AvailableNanoUsd != low.AvailableNanoUsd || unchanged.HeldNanoUsd != low.HeldNanoUsd ||
			unchanged.State != low.State || unchanged.Version != low.Version {
			t.Fatalf("worker changed the wallet: before %+v, after %+v, %v", low, unchanged, err)
		}

		// Separate the manual checkout and original lot timestamps for the fixture's statement lookup.
		world.clock.Advance(time.Second)
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		manualIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: credits})
		if manualIntent == initialIntent {
			t.Fatal("manual checkout must capture a separate payment intent")
		}
		world.checkCharge(manualIntent, pack, 0)
		if world.stripe.RequestCount(attemptsRoute) != attempts || world.stripe.RequestCount(captureRoute) != captures+1 {
			t.Fatal("manual recovery should capture once without an off-session attempt")
		}
		for _, watch := range watches {
			watch.requireHints(ctx, t, 2)
			watch.awaitEvent(ctx, t, sidecar.ComputeAccountStateLow, sidecar.ComputeAccountStateActive)
		}
		requirePay3BillingMail(ctx, t, buyer, nil)
		recovered, err := client.Balance(ctx)
		if err != nil || recovered == nil || recovered.BalanceNanoUsd != lowBalance+pack || recovered.AvailableNanoUsd != recovered.BalanceNanoUsd ||
			recovered.HeldNanoUsd != 0 || recovered.State != sidecar.ComputeAccountStateActive || recovered.Version <= unchanged.Version {
			t.Fatalf("manual checkout should restore the active wallet: %+v, %v", recovered, err)
		}
		for _, watch := range watches {
			watch.requireNoEvent(t)
		}
		wallet := paySoloWallet(buyer, note, 2*pack, 0, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spend})
		wallet.says = []string{"state      " + string(sidecar.ComputeAccountStateActive)}
		wallet.statements = append([]string{"sidecar_admit"}, wallet.statements...)
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
	t.Log("two enrolled devices observed one event per wallet state change and one low-balance email across replay")
}

// A temporary invoice failure stops the meter. An uncollectible invoice
// also reverses just its unpaid block. Chargeback suspension requires review.
func TestE2eUserPay3MockInvoiceSuspension(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, newComputeLedgerWorld, clock, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-mock-invoice")
		note := closing.tierNote(ctx, t, buyer)
		device := buyer.Owner()
		client := world.client(device)
		networkId := sidecar.Id(buyer.NetworkId)
		computeledger.RegisterComputeSpendableService("pay3-mock-invoice", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()

		const initial = 10
		const spend = 7 * computeLedgerCredit
		const remainder = initial*computeLedgerCredit - spend
		clock.AdvanceTo(world.clock.Now())
		intent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: initial})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		enablePay3Meter(ctx, world, buyer, client)
		world.settleInference(ctx, device, spend)
		world.book(ctx, networkId, 1)
		// Drain the separate low-balance notice before testing invoice mail.
		if _, err := computeledger.ComputeSuspendEvaluate(world.env, ctx, world.settings, networkId); err != nil {
			t.Fatalf("review the settled balance: %v", err)
		}
		requirePay3BillingMail(ctx, t, buyer, &pay3BillingMail{
			kind: computeledger.ComputeNoticeLow, subject: "Compute credit is running low",
			body: "$3.00 of compute credit left",
		})
		runPayMockTopupWorker(ctx, world, "charged")
		requirePay3Meter(ctx, world, client, "on", 1)
		requirePay3BillingMail(ctx, t, buyer, nil)
		clock.AdvanceTo(world.clock.Now().Add(time.Second))

		for _, kind := range []string{"invoice.payment_failed", "invoice.marked_uncollectible"} {
			if err := world.stripe.InvoicePaygo("in_pay3_private", kind, 1); err != nil {
				t.Fatalf("create %s: %v", kind, err)
			}
			deliverComputeStripeEvent(t, ctx, world.stripe, kind)
			if kind == "invoice.payment_failed" {
				requirePay3BillingMail(ctx, t, buyer, &pay3BillingMail{
					kind: computeledger.ComputeNoticePaygoFailed, subject: "Pay as you go payment failed for ",
					body: "Stripe will retry the payment if the invoice is still open.",
				})
			} else {
				requirePay3BillingMail(ctx, t, buyer, &pay3BillingMail{
					kind: computeledger.ComputeNoticeSuspended, subject: "Compute is suspended on ",
					body: "Local inference keeps working.",
				})
			}
			// Replay under a fresh event id after the outbox is empty. Both
			// the original retry and a late retry after reversal must be silent.
			if err := world.stripe.InvoicePaygo("in_pay3_private", "invoice.payment_failed", 1); err != nil {
				t.Fatalf("repeat the failed personal invoice: %v", err)
			}
			deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.payment_failed")
			requirePay3BillingMail(ctx, t, buyer, nil)
			requirePay3Meter(ctx, world, client, "suspended", 1)
			want := int64(remainder + pay3Block)
			state := sidecar.ComputeAccountStateActive
			if kind == "invoice.marked_uncollectible" {
				want = remainder
				state = sidecar.ComputeAccountStateSuspended
			}
			balance, err := client.Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != want || balance.HeldNanoUsd != 0 || balance.State != state {
				t.Fatalf("%s: wallet %+v, %v, want %d and %s", kind, balance, err, want, state)
			}
			if _, err := computeledger.ComputeAutoRenewRun(world.env, ctx, world.settings, nil); err != nil {
				t.Fatalf("sweep suspended meter: %v", err)
			}
			requirePay3Meter(ctx, world, client, "suspended", 1)
		}
		world.checkCharge(intent, initial*computeLedgerCredit, 0)
		// the failed invoice reversed its one block
		wallet := paySoloWallet(buyer, note, initial*computeLedgerCredit, 0, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spend})
		wallet.says = []string{"state      " + string(sidecar.ComputeAccountStateSuspended)}
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}

// Observe push hints and independently delivered wallet events.
type pay3NoticeDevice struct {
	id        connect.Id
	client    *sidecar.ComputeClient
	events    chan sidecar.SidecarEvent
	redis     *model.SidecarPushRedis
	hintStart int
}

// Prime the balance trackers before arming the listeners. The scenario waits
// for the events before manually reading the new state on either device.
func observePay3Devices(ctx context.Context, world *computeLedgerStripeFixture, clients ...*sidecart3.T3Device) []*pay3NoticeDevice {
	t := world.t
	t.Helper()
	redis := model.NewSidecarPushRedis(nil)
	var devices []*pay3NoticeDevice
	for _, device := range clients {
		client := world.client(device)
		balance, err := client.Balance(ctx)
		if err != nil || balance == nil || balance.State != sidecar.ComputeAccountStateActive {
			t.Fatalf("prime the enrolled device's compute state: %+v, %v", balance, err)
		}
		watch := &pay3NoticeDevice{
			id: connect.Id(device.Sidecar().Identity().ClientId), client: client,
			events: make(chan sidecar.SidecarEvent, 8), redis: redis,
		}
		remove := device.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
			if event.Kind == sidecar.SidecarEventComputeLow {
				select {
				case watch.events <- event:
				default:
				}
			}
		})
		t.Cleanup(remove)
		watch.hintStart = watch.countHints(ctx, t)
		devices = append(devices, watch)
	}
	return devices
}

// Match the delivered event to the device's previous and current states.
func (self *pay3NoticeDevice) awaitEvent(ctx context.Context, t testing.TB, previous, state sidecar.ComputeAccountState) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	select {
	case event := <-self.events:
		notice := self.client.LowNotice()
		if event.Outcome != string(state) || notice == nil || notice.State != state || notice.Previous != previous {
			t.Fatalf("device %s got event %+v and notice %+v, want %s to %s", self.id, event, notice, previous, state)
		}
	case <-wait.Done():
		t.Fatalf("device %s never received a compute event for %s to %s: %v", self.id, previous, state, wait.Err())
	}
}

// An unchanged state owes no additional event.
func (self *pay3NoticeDevice) requireNoEvent(t testing.TB) {
	t.Helper()
	select {
	case event := <-self.events:
		t.Fatalf("device %s received an extra compute event: %+v", self.id, event)
	default:
	}
}

// Compare the hint count to the initial observation.
func (self *pay3NoticeDevice) requireHints(ctx context.Context, t testing.TB, want int) {
	t.Helper()
	if count := self.countHints(ctx, t) - self.hintStart; count != want {
		t.Fatalf("device %s has %d new compute hints, want %d", self.id, count, want)
	}
}

// Read the ordered hint versions from the private push stream.
func (self *pay3NoticeDevice) countHints(ctx context.Context, t testing.TB) int {
	t.Helper()
	entries, err := self.redis.StreamRange(ctx, pushservice.HintStreamKey(self.id), "", 256)
	if err != nil {
		t.Fatalf("read the compute push stream for device %s: %v", self.id, err)
	}
	count := 0
	var version uint64
	for _, entry := range entries {
		hint, err := pushservice.ParseHintEntry(entry)
		if err != nil {
			t.Fatalf("read the push envelope for device %s: %v", self.id, err)
		}
		if hint.Topic == sidecar.PushTopicCompute {
			if hint.Version <= version || len(hint.Hint) != 0 {
				t.Fatalf("device %s received an invalid compute clock hint: %+v", self.id, hint)
			}
			version = hint.Version
			count++
		}
	}
	return count
}

// Compare only the intended recipient and rendered billing information.
type pay3BillingMail struct {
	kind         computeledger.ComputeNoticeKind
	recipient    string
	templateName string
	subject      string
	body         string
	// the notice after a plan's end that it is, nil for any other
	planEnd *userPlanEndMail
}

// Collect messages instead of forwarding them to a mail provider.
type pay3BillingMailbox struct {
	messages []pay3BillingMail
}

// Render the production template while keeping delivery in memory.
func (self *pay3BillingMailbox) SendAccountMessageTemplate(recipient string, template controller.Template, _ ...any) error {
	message := pay3BillingMail{recipient: recipient, templateName: template.Name()}
	if notice, ok := template.(*controller.ComputeNoticeTemplate); ok {
		subject, _, body, err := controller.RenderEmailTemplate(notice)
		if err != nil {
			return err
		}
		message.kind = computeledger.ComputeNoticeKind(notice.Kind)
		message.subject = subject
		message.body = strings.Join(strings.Fields(body), " ")
	}
	notice, err := readUserPlanEndMail(recipient, template)
	if err != nil {
		return err
	}
	if notice != nil {
		message.planEnd, message.subject, message.body = notice, notice.subject, notice.body
	}
	self.messages = append(self.messages, message)
	return nil
}

// Drain the production outbox at the mail transport seam, then run its
// delivery task again to check that one owed message produces one delivery.
func requirePay3BillingMail(ctx context.Context, t testing.TB, buyer *WorldNetwork, want *pay3BillingMail) {
	t.Helper()
	mailbox := &pay3BillingMailbox{}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	defer controller.SetMessageSender(previous)
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	defer clientSession.Cancel()
	for pass := range 2 {
		wantSent := 0
		if pass == 0 && want != nil {
			wantSent = 1
		}
		before := len(mailbox.messages)
		result, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, clientSession)
		if err != nil || result == nil || result.RetryCount != 0 || result.AbandonCount != 0 || result.More {
			t.Fatalf("deliver the billing outbox: %+v, %v", result, err)
		}
		sent := mailbox.messages[before:]
		if result.SentCount != wantSent || len(sent) != wantSent {
			t.Fatalf("billing outbox pass %d sent %d and recorded %d, want %d: %+v", pass+1, len(sent), result.SentCount, wantSent, sent)
		}
	}
	if want == nil {
		return
	}
	message := mailbox.messages[0]
	recipient := buyer.NetworkId.String() + "@bringyour.com"
	if message.recipient != recipient || message.kind != want.kind || !strings.Contains(message.subject, want.subject) ||
		!strings.Contains(message.subject, buyer.Name) || !strings.Contains(message.body, want.body) {
		t.Fatalf("unexpected billing mail for %s: %+v", want.kind, message)
	}
}
