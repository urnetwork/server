// Stripe setup and metered block reporting (§48.9, §48.10). The Team's
// existing subscription receives one extra item, keeping its own seats,
// transfer, billing anchor, metadata and payment method.
package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Both monthly prices bill exactly one $5 unit of the same sum meter.
type ComputeStripePaygoConfig struct {
	SuccessUrl  string `yaml:"success_url"`
	CancelUrl   string `yaml:"cancel_url"`
	PriceId     string `yaml:"price_id"`
	TeamPriceId string `yaml:"team_price_id"`
	MeterId     string `yaml:"meter_id"`
	EventName   string `yaml:"event_name"`
	TestOnly    bool   `yaml:"test_only"`
}

// The Team identifiers come only from the live subscription mirror.
type ComputeStripePaygoAccount struct {
	CustomerId     string
	SubscriptionId string
}

const (
	computeStripePaygo         = "compute_paygo"
	computeStripePaygoBillAt   = "compute_bill_at_nano_usd"
	computeStripePaygoPrevious = "compute_previous_setup"
	computeStripePaygoTeam     = "compute_team_subscription"
	// on a personal subscription, the setup's session that it was made for
	computeStripePaygoSetup = "compute_setup"
)

// A network which no longer has a Team subscription must never send usage
// to the former Team customer.
func (self *ComputeServerStripe) paygoAccount(ctx context.Context, networkId server.Id, memberId server.Id) (*ComputeStripePaygoAccount, error) {
	if self.deps.PaygoAccount != nil {
		return self.deps.PaygoAccount(ctx, networkId, memberId)
	}
	may, err := (ComputeServerPayers{}).MayBuy(self.deps.Env(), ctx, networkId, memberId)
	if err != nil {
		return nil, err
	}
	if !may {
		return nil, sidecarcontroller.ErrComputePaygoUnavailable
	}
	account := &ComputeStripePaygoAccount{}
	if server.SidecarMg6Linked() && model.NetworkIsTeam(ctx, networkId) {
		team := model.GetLiveTeamSubscription(ctx, networkId)
		if team == nil || team.CustomerId == "" || team.SubscriptionId == "" {
			return nil, sidecarcontroller.ErrComputePaygoUnavailable
		}
		account.CustomerId, account.SubscriptionId = team.CustomerId, team.SubscriptionId
	}
	return account, nil
}

// Fail closed on a missing price, sum meter or test-mode boundary.
func (self *ComputeServerStripe) paygoConfig() (*ComputeStripeConfig, error) {
	config, err := self.deps.Config()
	if err != nil {
		return nil, err
	}
	if config == nil || config.Paygo.SuccessUrl == "" || config.Paygo.CancelUrl == "" || config.Paygo.PriceId == "" || config.Paygo.TeamPriceId == "" || config.Paygo.MeterId == "" || config.Paygo.EventName == "" {
		return nil, ErrComputeStripeConfig
	}
	if config.Paygo.TestOnly {
		key, err := self.deps.ApiKey()
		if err != nil || !strings.HasPrefix(key, "sk_test_") {
			return nil, ErrComputeStripeConfig
		}
	}
	return config, nil
}

// No credits, charge or subscription exist on creation of this session.
func (self *ComputeServerStripe) PaygoCheckout(ctx context.Context, change *sidecarcontroller.ComputePaygoChange, current *sidecarmodel.ComputePaygoBilling) (string, error) {
	config, err := self.paygoConfig()
	if err != nil {
		return "", sidecarcontroller.ErrComputePaygoUnavailable
	}
	client, err := self.client()
	if err != nil {
		return "", err
	}
	account, err := self.paygoAccount(ctx, change.NetworkId, change.MemberId)
	if err != nil {
		return "", err
	}
	customerId := account.CustomerId
	metadata := map[string]string{
		ComputeStripeMetadataCompute:  computeStripeMetadataVersion,
		computeStripePaygo:            "1",
		computeStripeMetadataNetwork:  change.NetworkId.String(),
		computeStripeMetadataMember:   change.MemberId.String(),
		computeStripeMetadataBelow:    strconv.FormatInt(change.ThresholdNanoUsd, 10),
		computeStripePaygoBillAt:      strconv.FormatInt(change.BillAtNanoUsd, 10),
		computeStripeMetadataMonthMax: strconv.FormatInt(change.CapNanoUsd, 10),
	}
	if current != nil {
		metadata[computeStripePaygoPrevious] = current.SetupBinding()
		if !current.Team && account.SubscriptionId == "" {
			if current.MemberId != change.MemberId {
				return "", sidecarcontroller.ErrComputePaygoUnavailable
			}
			customerId = current.CustomerId
			if unpaid, err := self.paygoEndedUnpaid(ctx, client, current); err != nil || unpaid {
				if err == nil {
					// a setup finished now could not be used (paygoSetup)
					err = sidecarcontroller.ErrComputePaygoSuspended
				}
				return "", err
			}
		}
	}
	if account.SubscriptionId != "" {
		metadata[computeStripePaygoTeam] = account.SubscriptionId
	} else if customerId == "" {
		customerId, err = self.customer(ctx, client, change.NetworkId, change.MemberId)
		if err != nil {
			return "", err
		}
	}
	session, err := client.V1CheckoutSessions.Create(ctx, &stripe.CheckoutSessionCreateParams{
		Mode: stripe.String(string(stripe.CheckoutSessionModeSetup)), Customer: stripe.String(customerId),
		PaymentMethodTypes: []*string{stripe.String(computeStripePaymentCard)},
		Currency:           stripe.String(computeStripeCurrency), Metadata: metadata,
		SuccessURL: stripe.String(config.Paygo.SuccessUrl), CancelURL: stripe.String(config.Paygo.CancelUrl),
	})
	if err != nil {
		return "", err
	}
	if session.URL == "" || session.ID == "" {
		return "", ErrComputeStripeConfig
	}
	return session.URL, nil
}

// Whether current's personal subscription ended at Stripe with blocks that no
// invoice has paid for.
func (self *ComputeServerStripe) paygoEndedUnpaid(ctx context.Context, client *stripe.Client, current *sidecarmodel.ComputePaygoBilling) (bool, error) {
	unpaid, err := sidecarcontroller.ComputePaygoUnpaid(self.deps.Env(), ctx, current.NetworkId)
	if err != nil || unpaid <= 0 || current.StripeSub == "" {
		return false, err
	}
	sub, err := client.V1Subscriptions.Retrieve(ctx, current.StripeSub, nil)
	if err != nil {
		return false, err
	}
	return stripeSubscriptionTerminal(string(sub.Status)), nil
}

// The customer's own pay as you go subscriptions for the network that Stripe
// still bills, a Team's never among them.
func (self *ComputeServerStripe) paygoSubscriptions(ctx context.Context, client *stripe.Client, customerId string, networkId server.Id) ([]*stripe.Subscription, error) {
	subs := []*stripe.Subscription{}
	for sub, err := range client.V1Subscriptions.List(ctx, &stripe.SubscriptionListParams{Customer: stripe.String(customerId)}).All(ctx) {
		if err != nil {
			return nil, err
		}
		if sub.Metadata[computeStripePaygo] == "1" && sub.Metadata[computeStripeMetadataNetwork] == networkId.String() &&
			!stripeSubscriptionTerminal(string(sub.Status)) {
			subs = append(subs, sub)
		}
	}
	return subs, nil
}

// Ends the subscriptions that finished setups made and that can never be used:
// session's own, once session is answered for good, and one older than the
// subscription in use, whose setup a later one has outrun. Each would bill the
// same usage a second time. One made after the subscription in use stays: its
// setup may yet be applied.
func (self *ComputeServerStripe) paygoEndUnused(ctx context.Context, networkId server.Id, session *stripe.CheckoutSession) error {
	if session.ID == "" || session.Customer == nil || session.Customer.ID == "" {
		return nil
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	subs, err := self.paygoSubscriptions(ctx, client, session.Customer.ID, networkId)
	if err != nil {
		return err
	}
	applied, err := sidecarcontroller.ComputePaygoRead(self.deps.Env(), ctx, networkId)
	if err != nil {
		return err
	}
	used := func(sub *stripe.Subscription) bool {
		return applied != nil && !applied.Team && applied.StripeSub == sub.ID
	}
	since := int64(0)
	for _, sub := range subs {
		if used(sub) {
			since = sub.Created
		}
	}
	for _, sub := range subs {
		if used(sub) || sub.Metadata[computeStripePaygoSetup] != session.ID && since <= sub.Created {
			continue
		}
		glog.Infof("[compute]stripe subscription %s of an unused setup is ended\n", sub.ID)
		if err := self.CancelSubscription(ctx, sub.ID); err != nil {
			return err
		}
	}
	return nil
}

// Verify the configured price and billing mode. The item threshold is in
// whole meter units. The subscription's other lines never count toward it.
func computeStripePaygoPrice(price *stripe.Price, config ComputeStripePaygoConfig, block int64) bool {
	return price != nil && price.Active && (!config.TestOnly || !price.Livemode) &&
		price.Currency == stripe.CurrencyUSD && price.BillingScheme == stripe.PriceBillingSchemePerUnit &&
		block > 0 && block%computeStripeNanoUsdPerCent == 0 && price.UnitAmount == block/computeStripeNanoUsdPerCent &&
		price.Recurring != nil && price.Recurring.Interval == stripe.PriceRecurringIntervalMonth &&
		price.Recurring.IntervalCount == 1 && price.Recurring.UsageType == stripe.PriceRecurringUsageTypeMetered &&
		price.Recurring.Meter == config.MeterId
}

// The current compute item alone. Reject a duplicate instead of guessing
// which one Stripe will bill.
func computePaygoItem(sub *stripe.Subscription, priceId string) (string, error) {
	if sub == nil || sub.Items == nil || sub.Items.HasMore {
		return "", ErrComputeStripeConfig
	}
	var id string
	for _, item := range sub.Items.Data {
		if item != nil && item.Price != nil && item.Price.ID == priceId {
			if id != "" || item.ID == "" {
				return "", ErrComputeStripeConfig
			}
			id = item.ID
		}
	}
	return id, nil
}

// A finished setup's session names no network, payer or limits of ours, or
// another customer than it was opened for.
var errComputeStripePaygoSession = errors.New("compute stripe: no pay as you go setup of ours")

// Answers a finished setup. One that no repeat of its event could apply is
// done with: an alarm tells of it, and the network's pages say why it isn't
// used. Any other error, as an unpaid invoice or a payer who may not buy now,
// can pass, so it has Stripe deliver the event again. finished is the event's
// time in Unix seconds, the same at every delivery, 0 for none.
func (self *ComputeServerStripe) paygoSetupFinished(ctx context.Context, session *stripe.CheckoutSession, finished int64) error {
	env := self.deps.Env()
	err := self.paygoSetup(ctx, session)
	refusal := sidecarmodel.ComputePaygoRefusalNone
	switch {
	case errors.Is(err, errComputeStripePaygoSession):
	case errors.Is(err, sidecarcontroller.ErrComputePaygoChanged):
		refusal = sidecarmodel.ComputePaygoRefusalChanged
	case errors.Is(err, sidecarcontroller.ErrComputePaygoCard):
		refusal = sidecarmodel.ComputePaygoRefusalCard
	case err != nil:
		return err
	}
	networkId, networkErr := server.ParseId(session.Metadata[computeStripeMetadataNetwork])
	if networkErr == nil {
		// before the event is answered for good: a failure has Stripe deliver it
		// again
		if endErr := self.paygoEndUnused(ctx, networkId, session); endErr != nil {
			return endErr
		}
	}
	if err != nil {
		sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPaygoSetupUnused)
		glog.Errorf("[compute]stripe setup %s isn't used: %s\n", session.ID, err)
		if refusal == sidecarmodel.ComputePaygoRefusalNone {
			return nil
		}
	}
	if networkErr != nil {
		return networkErr
	}
	finishTime := time.Unix(finished, 0)
	if finished <= 0 {
		clock, err := env.Clock()
		if err != nil {
			return err
		}
		finishTime = clock.Now()
	}
	return sidecarcontroller.ComputePaygoSetupEnded(env, ctx, self.deps.Ledger, networkId, refusal, finishTime)
}

// Complete the same setup idempotently. A Team receives only a new item or
// a threshold edit on that item. A personal network gets its own subscription.
func (self *ComputeServerStripe) paygoSetup(ctx context.Context, session *stripe.CheckoutSession) error {
	if session.ID == "" || session.Mode != stripe.CheckoutSessionModeSetup || session.Status != stripe.CheckoutSessionStatusComplete ||
		session.SetupIntent == nil || session.SetupIntent.ID == "" || session.Customer == nil || session.Customer.ID == "" {
		return errComputeStripePaygoSession
	}
	meta := session.Metadata
	networkId, networkErr := server.ParseId(meta[computeStripeMetadataNetwork])
	memberId, memberErr := server.ParseId(meta[computeStripeMetadataMember])
	if networkErr != nil || memberErr != nil {
		return errComputeStripePaygoSession
	}
	env := self.deps.Env()
	settings := self.deps.Ledger
	current, err := sidecarcontroller.ComputePaygoRead(env, ctx, networkId)
	if err != nil {
		return err
	}
	if current != nil && current.SetupId == session.ID {
		return nil
	}
	previous := meta[computeStripePaygoPrevious]
	if current.SetupBinding() != previous {
		return sidecarcontroller.ErrComputePaygoChanged
	}
	if current != nil && (current.InvoiceFailed || current.State == sidecarmodel.ComputePaygoStateSuspended) {
		return sidecarcontroller.ErrComputePaygoSuspended
	}
	account, err := self.paygoAccount(ctx, networkId, memberId)
	if err != nil {
		return err
	}
	team := account.SubscriptionId != ""
	if meta[computeStripePaygoTeam] != account.SubscriptionId || team && account.CustomerId != session.Customer.ID {
		// the network became a Team, or has another Team subscription
		return sidecarcontroller.ErrComputePaygoChanged
	}
	billing := &sidecarmodel.ComputePaygoBilling{
		ComputePaygo: sidecarmodel.ComputePaygo{NetworkId: networkId, State: sidecarmodel.ComputePaygoStateOn},
		SetupId:      session.ID, CustomerId: session.Customer.ID, Team: team, MemberId: memberId,
	}
	for key, amount := range map[string]*int64{computeStripeMetadataBelow: &billing.ThresholdNanoUsd, computeStripePaygoBillAt: &billing.BillAtNanoUsd, computeStripeMetadataMonthMax: &billing.CapNanoUsd} {
		value, err := strconv.ParseInt(meta[key], 10, 64)
		if err != nil || value <= 0 {
			return errComputeStripePaygoSession
		}
		*amount = value
	}
	block := settings.PaygoBlockNanoUsd
	if block <= 0 || billing.BillAtNanoUsd%block != 0 || billing.CapNanoUsd%block != 0 ||
		(current == nil || !current.FirstPaid) && billing.BillAtNanoUsd > settings.PaygoFirstBillAtMaxNanoUsd {
		return sidecarcontroller.ErrComputePaygoArgs
	}
	config, err := self.paygoConfig()
	if err != nil {
		return err
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	intent, err := client.V1SetupIntents.Retrieve(ctx, session.SetupIntent.ID, nil)
	if err != nil {
		return err
	}
	switch {
	case intent.Customer == nil || intent.Customer.ID != billing.CustomerId:
		return errComputeStripePaygoSession
	case intent.Status == stripe.SetupIntentStatusCanceled:
		return sidecarcontroller.ErrComputePaygoCard
	case intent.Status != stripe.SetupIntentStatusSucceeded:
		return sidecarcontroller.ErrComputePaygoArgs
	case intent.PaymentMethod == nil || intent.PaymentMethod.ID == "":
		return sidecarcontroller.ErrComputePaygoCard
	}
	fingerprint, err := self.CardFingerprint(ctx, intent.PaymentMethod.ID)
	if err != nil {
		return err
	}
	if fingerprint == "" {
		return sidecarcontroller.ErrComputePaygoCard
	}
	billing.PayerHash, err = sidecarcontroller.ComputePayerHash(self.deps.Secrets(), sidecarcontroller.ComputePayerStripeCard, fingerprint)
	if err != nil {
		return err
	}
	priceId := config.Paygo.PriceId
	subscriptionId := account.SubscriptionId
	if team {
		priceId = config.Paygo.TeamPriceId
	} else if current != nil && !current.Team {
		subscriptionId = current.StripeSub
	}
	price, err := client.V1Prices.Retrieve(ctx, priceId, nil)
	if err != nil {
		return err
	}
	if !computeStripePaygoPrice(price, config.Paygo, block) {
		return ErrComputeStripeConfig
	}
	threshold := billing.BillAtNanoUsd / block
	var standing *stripe.Subscription
	if subscriptionId != "" {
		standing, err = client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
		if err != nil {
			return err
		}
		if !team && stripeSubscriptionTerminal(string(standing.Status)) {
			// an ended subscription never bills again: the setup starts another
			// one, once the blocks of the ended one are paid
			unpaid, err := sidecarcontroller.ComputePaygoUnpaid(env, ctx, networkId)
			if err != nil {
				return err
			}
			if 0 < unpaid {
				return sidecarcontroller.ErrComputePaygoSuspended
			}
			subscriptionId = ""
		}
	}
	var sub *stripe.Subscription
	key := "compute_meter_" + session.ID
	if subscriptionId == "" {
		// one that an earlier delivery made stands: Stripe forgets an idempotency
		// key before it stops to repeat an event
		made, err := self.paygoSubscriptions(ctx, client, billing.CustomerId, networkId)
		if err != nil {
			return err
		}
		for _, one := range made {
			if one.Metadata[computeStripePaygoSetup] == session.ID {
				sub = one
			}
		}
	}
	if subscriptionId == "" && sub == nil {
		params := &stripe.SubscriptionCreateParams{
			Customer: stripe.String(billing.CustomerId), DefaultPaymentMethod: stripe.String(intent.PaymentMethod.ID),
			Metadata: map[string]string{ComputeStripeMetadataCompute: computeStripeMetadataVersion, computeStripePaygo: "1", computeStripeMetadataNetwork: networkId.String(),
				computeStripePaygoSetup: session.ID},
			Items: []*stripe.SubscriptionCreateItemParams{{Price: stripe.String(priceId),
				BillingThresholds: &stripe.SubscriptionCreateItemBillingThresholdsParams{UsageGTE: stripe.Int64(threshold)}}},
		}
		params.SetIdempotencyKey(key)
		sub, err = client.V1Subscriptions.Create(ctx, params)
	} else if subscriptionId != "" {
		if standing.Customer == nil || standing.Customer.ID != billing.CustomerId || standing.Status != stripe.SubscriptionStatusActive ||
			team && (!stripeTeamMarked(standing.Metadata) || standing.Metadata[stripeMetadataNetworkId] != networkId.String()) ||
			!team && (standing.Metadata[computeStripePaygo] != "1" || standing.Metadata[computeStripeMetadataNetwork] != networkId.String()) {
			return sidecarcontroller.ErrComputePaygoArgs
		}
		item, err := computePaygoItem(standing, priceId)
		if err != nil {
			return err
		}
		update := &stripe.SubscriptionUpdateItemParams{Price: stripe.String(priceId), BillingThresholds: &stripe.SubscriptionUpdateItemBillingThresholdsParams{UsageGTE: stripe.Int64(threshold)}}
		if item != "" {
			update.ID = stripe.String(item)
		}
		params := &stripe.SubscriptionUpdateParams{Items: []*stripe.SubscriptionUpdateItemParams{update}, ProrationBehavior: stripe.String("none")}
		if !team {
			params.DefaultPaymentMethod = stripe.String(intent.PaymentMethod.ID)
		}
		params.SetIdempotencyKey(key)
		sub, err = client.V1Subscriptions.Update(ctx, subscriptionId, params)
		if err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if sub == nil || sub.ID == "" || subscriptionId != "" && sub.ID != subscriptionId || sub.Customer == nil || sub.Customer.ID != billing.CustomerId || sub.BillingCycleAnchor <= 0 || sub.Status != stripe.SubscriptionStatusActive {
		return ErrComputeStripeConfig
	}
	billing.StripeSub = sub.ID
	billing.Anchor = time.Unix(sub.BillingCycleAnchor, 0).UTC()
	billing.ItemId, err = computePaygoItem(sub, priceId)
	if err != nil || billing.ItemId == "" {
		return ErrComputeStripeConfig
	}
	return sidecarcontroller.ComputePaygoActivate(env, ctx, settings, billing, previous)
}

// Ends a deleted network's own metered subscription, whose saved card is then never charged for a new block. Stripe
// invoices the blocks no invoice has yet at once, less what their refund left on the customer's balance.
func (self *ComputeServerStripe) PaygoEnd(ctx context.Context, row *sidecarmodel.ComputePaygoBilling) error {
	if row.Team {
		return nil
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	sub, err := client.V1Subscriptions.Retrieve(ctx, row.StripeSub, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: the metered subscription %s: %w", row.StripeSub, err)
	}
	if stripeSubscriptionTerminal(string(sub.Status)) {
		return nil
	}
	params := &stripe.SubscriptionCancelParams{InvoiceNow: stripe.Bool(true)}
	if _, err := client.V1Subscriptions.Cancel(ctx, row.StripeSub, params); err != nil && !computeStripeGone(err) {
		return fmt.Errorf("compute stripe: the end of the metered subscription %s: %w", row.StripeSub, err)
	}
	return nil
}

// Make sure the subscription and payer still belong to the current network.
// A changed Team billing card must be confirmed in setup before new credit.
func (self *ComputeServerStripe) PaygoMayBill(ctx context.Context, row *sidecarmodel.ComputePaygoBilling) (bool, error) {
	account, err := self.paygoAccount(ctx, row.NetworkId, row.MemberId)
	if err != nil {
		return false, err
	}
	if row.Team != (account.SubscriptionId != "") || row.Team && (account.CustomerId != row.CustomerId || account.SubscriptionId != row.StripeSub) {
		return false, nil
	}
	config, err := self.paygoConfig()
	if err != nil {
		return false, err
	}
	client, err := self.client()
	if err != nil {
		return false, err
	}
	sub, err := client.V1Subscriptions.Retrieve(ctx, row.StripeSub, nil)
	if err != nil {
		return false, err
	}
	if sub.Status != stripe.SubscriptionStatusActive || sub.Customer == nil || sub.Customer.ID != row.CustomerId {
		return false, nil
	}
	priceId := config.Paygo.PriceId
	if row.Team {
		priceId = config.Paygo.TeamPriceId
	}
	item, err := computePaygoItem(sub, priceId)
	if err != nil || item != row.ItemId {
		return false, err
	}
	method := sub.DefaultPaymentMethod
	if method == nil {
		customer, err := client.V1Customers.Retrieve(ctx, row.CustomerId, nil)
		if err != nil {
			return false, err
		}
		if customer.InvoiceSettings == nil {
			return false, nil
		}
		method = customer.InvoiceSettings.DefaultPaymentMethod
	}
	if method == nil {
		return false, nil
	}
	fingerprint, err := self.CardFingerprint(ctx, method.ID)
	if err != nil || fingerprint == "" {
		return false, err
	}
	hash, err := sidecarcontroller.ComputePayerHash(self.deps.Secrets(), sidecarcontroller.ComputePayerStripeCard, fingerprint)
	return bytes.Equal(hash, row.PayerHash), err
}

// Keep both idempotency mechanisms stable on an uncertain response. Unlike
// Team's daily replacements, a sum meter takes exactly one unit per block.
func (self *ComputeServerStripe) PaygoMeter(ctx context.Context, usage *sidecarmodel.ComputePaygoUsage) error {
	config, err := self.paygoConfig()
	if err != nil {
		return err
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	params := &stripe.BillingMeterEventCreateParams{EventName: stripe.String(config.Paygo.EventName), Identifier: stripe.String(usage.Reference), Timestamp: stripe.Int64(usage.Time.Unix()),
		Payload: map[string]string{"stripe_customer_id": usage.CustomerId, "value": "1"}}
	params.SetIdempotencyKey(usage.Reference)
	receipt, err := client.V1BillingMeterEvents.Create(ctx, params)
	if err != nil {
		if stripeMeterErrorOutcome(err, usage.Reference, DefaultStripeMeterSettings().DuplicateIdentifierCodes) == model.StripeMeterOutcomeSent {
			return nil
		}
		return err
	}
	if receipt == nil || receipt.Identifier != usage.Reference {
		return errors.New("compute paygo: unmatched meter receipt")
	}
	return nil
}
