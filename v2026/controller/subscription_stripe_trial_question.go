package controller

// The question after a refused free trial (owner, 2026-12-22: "If the trial is
// blocked we should ask the user if they want to start a sub now").
//
// A trial refused because its card or its account had one before, or because its
// payment method is not a card (subscription_stripe_trial_rule.go) is stamped and canceled, and nothing is charged or credited. The card stays with
// the Stripe customer, so that a yes needs no second card entry:
//
//   - The purchase report (/subscription/verify-stripe-checkout) answers invalid
//     with error trial_used (or trial_needs_card) and trial_question: what is charged today, what the
//     plan renews for, and until when it can be answered.
//   - Yes, with the amount the customer saw, makes one paid subscription on that
//     card, however often it is sent: the subscription names the refused trial
//     (refused_trial), and Stripe's idempotency key is made from it. When the
//     answer was lost, the report of the refused trial answers for the paid plan.
//   - Yes, when the way to pay is not a card, charges nothing yet: it opens Stripe's
//     page for the plan (subscription_stripe_trial_pay_page.go).
//   - No detaches the card. So does the hourly sheet sweep, a day after the refusal.
//   - An app that doesn't know the question shows the error, which says to try
//     again: while the question is open, the network's next purchase of the plan
//     has no free days (stripePurchaseTrial). Not after a payment method that is not
//     a card: with a card the trial still starts.
//
// Nothing is charged without the yes. Redis holds which refused trial a network was
// asked about, for a day, and nothing of the card.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What the purchase report says, for an app that does not know the question, beside
// PurchaseErrorCodeTrialUsed and PurchaseErrorCodeTrialNeedsCard (owner, 2026-12-22).
const (
	purchaseCardTrialUsedMessage    = "This card already had a free trial, so nothing was charged. Try again to subscribe without the free days."
	purchaseAccountTrialUsedMessage = "This account already had a free trial, so nothing was charged. Try again to subscribe without the free days."
	purchaseTrialNeedsCardMessage   = "This isn't a card, so we didn't start a free trial. Nothing was charged."
)

// Why the trial did not start (StripeTrialQuestion.Reason).
const (
	StripeTrialQuestionReasonCard    = "card"
	StripeTrialQuestionReasonAccount = "account"
	StripeTrialQuestionReasonNoCard  = "no_card"
)

// What became of an answer (StripeTrialAnswerResult.Status).
const (
	// the plan is paid for and runs
	StripeTrialAnswerStatusSubscribed = "subscribed"
	// the customer confirms the payment on ConfirmUrl: with the bank, or with a way
	// to pay that is not a card
	StripeTrialAnswerStatusConfirm = "confirm"
	// no plan, and nothing was charged
	StripeTrialAnswerStatusClosed = "closed"
)

const (
	// Subscription metadata of a paid plan: the refused trial it was the yes to.
	stripeMetadataRefusedTrial = "refused_trial"
	// Subscription metadata of a refused trial whose question is over.
	stripeMetadataTrialAnswer = "trial_answer"
	stripeTrialAnswerClosed   = "closed"
)

// How long the question can be answered, and the card stays for it.
const stripeTrialQuestionTime = 24 * time.Hour

// The card_check stamps of the refusals that ask.
var stripeTrialAskingStamps = []string{stripeCardCheckTrialUsed, stripeCardCheckAccountTrialUsed, stripeCardCheckNoCard}

// Whether a trial refused for reason (a card_check stamp) asks the customer whether
// to subscribe now.
func stripeTrialRefusalAsks(reason string) bool {
	for _, stamp := range stripeTrialAskingStamps {
		if reason == stamp {
			return true
		}
	}
	return false
}

// StripeTrialQuestion is what the customer is asked.
type StripeTrialQuestion struct {
	// the refused trial's: goes back with the answer
	SubscriptionId string `json:"subscription_id"`
	// card | account: which of them had a free trial; no_card: a trial needs a card
	Reason string `json:"reason"`
	Plan   string `json:"plan"`
	// charged with a yes, and what each later period costs
	AmountDue  *SubscriptionPrice `json:"amount_due"`
	RenewPrice *SubscriptionPrice `json:"renew_price"`
	// afterwards the card is gone, and a purchase starts over
	AnswerBefore *time.Time `json:"answer_before"`
}

type StripeTrialAnswerArgs struct {
	SubscriptionId string `json:"subscription_id"`
	// true: subscribe and pay now
	Subscribe bool `json:"subscribe"`
	// as the question named it; required to subscribe
	AmountDue *SubscriptionPrice `json:"amount_due,omitempty"`
}

type StripeTrialAnswerResult struct {
	// subscribed | confirm | closed
	Status string `json:"status,omitempty"`
	// Stripe's page where the customer confirms the payment
	ConfirmUrl string           `json:"confirm_url,omitempty"`
	Error      *OnboardingError `json:"error,omitempty"`
}

func stripeTrialAnswerError(code string, message string) *StripeTrialAnswerResult {
	return &StripeTrialAnswerResult{Error: &OnboardingError{Code: code, Message: message}}
}

func stripeTrialAnswerStartFailed() *StripeTrialAnswerResult {
	return stripeTrialAnswerError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage)
}

func stripeTrialAnswerUnknown() *StripeTrialAnswerResult {
	return stripeTrialAnswerError(PurchaseErrorCodePaymentUnknown, stripePlanChangeUnknownMessage)
}

// ----- the refusal -----

// stripeRefuseTrialAndAsk refuses a trial for a reason that asks the customer. One
// update stamps the subscription, puts the card on it for the answer and moves its
// price to the one this card pays (subscription_stripe_trial_tier.go), so the
// question names the amount that is charged. Then the trial is canceled. sub carries
// the stamp afterwards. A step that fails is finished by the next pass.
func stripeRefuseTrialAndAsk(sub *stripe.Subscription, card *stripe.PaymentMethod, reason string) error {
	params := stripeTrialTierUpdate(sub, decideStripeTrialTier(sub.Metadata, card, true))
	if params == nil {
		params = &stripe.SubscriptionParams{Metadata: map[string]string{}}
	}
	params.Metadata[stripeMetadataCardCheck] = reason
	params.IdempotencyKey = stripe.String(stripeCardCheckRefusalKeyForReason(sub.ID, card.ID, reason))
	if sub.DefaultPaymentMethod == nil || sub.DefaultPaymentMethod.ID != card.ID {
		params.DefaultPaymentMethod = stripe.String(card.ID)
	}
	if sub.Metadata == nil {
		sub.Metadata = map[string]string{}
	}
	sub.Metadata[stripeMetadataCardCheck] = reason
	updated, err := stripeClient().Subscriptions.Update(sub.ID, params)
	if err != nil {
		var stripeErr *stripe.Error
		if errors.As(err, &stripeErr) && stripeErr.Code == stripe.ErrorCodeIdempotencyKeyInUse {
			// another call is refusing it now
			return nil
		}
		return fmt.Errorf("stamp the refused trial on subscription %s: %w", sub.ID, err)
	}
	networkIdText := sub.Metadata[stripeMetadataNetworkId]
	if networkId, err := server.ParseId(networkIdText); err == nil && reason != stripeCardCheckNoCard {
		if err := stripeTrialQuestionNotes.set(context.Background(), networkId, sub.ID, stripeTrialQuestionTime); err != nil {
			// an app that doesn't know the question is refused once more
			glog.Warningf("[stripe]trial question: could not note the question of subscription %s: %s\n", sub.ID, err)
		}
	}
	if updated == nil || updated.LastResponse == nil || updated.LastResponse.Header.Get(stripeIdempotentReplayedHeader) != "true" {
		glog.Infof(
			"[stripe]card check: no free %s trial for subscription %s of network %s (%s): the customer is asked to subscribe\n",
			stripeCardCheckFlow(sub), sub.ID, networkIdText, reason,
		)
	}
	return stripeCancelRefusedTrial(sub)
}

// ----- which network was asked -----

// Which refused trial a network was asked about.
type stripeTrialQuestionNoteStore interface {
	set(ctx context.Context, networkId server.Id, subscriptionId string, ttl time.Duration) error
	// "" for none
	get(ctx context.Context, networkId server.Id) (string, error)
	clear(ctx context.Context, networkId server.Id) error
}

// Replaceable only by tests.
var stripeTrialQuestionNotes stripeTrialQuestionNoteStore = &redisStripeTrialQuestionNotes{}

// Bounds one read or write of a note.
const stripeTrialQuestionNoteTimeout = 2 * time.Second

type redisStripeTrialQuestionNotes struct{}

func (self *redisStripeTrialQuestionNotes) key(networkId server.Id) string {
	return fmt.Sprintf("stripe-trial-question:{%s}", networkId)
}

func (self *redisStripeTrialQuestionNotes) do(ctx context.Context, callback func(ctx context.Context, r server.RedisClient)) (returnErr error) {
	noteCtx, cancel := context.WithTimeout(ctx, stripeTrialQuestionNoteTimeout)
	defer cancel()
	server.HandleError(func() {
		server.Redis(noteCtx, func(r server.RedisClient) {
			callback(noteCtx, r)
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

func (self *redisStripeTrialQuestionNotes) set(ctx context.Context, networkId server.Id, subscriptionId string, ttl time.Duration) error {
	return self.do(ctx, func(ctx context.Context, r server.RedisClient) {
		server.Raise(r.Set(ctx, self.key(networkId), subscriptionId, ttl).Err())
	})
}

func (self *redisStripeTrialQuestionNotes) get(ctx context.Context, networkId server.Id) (subscriptionId string, returnErr error) {
	returnErr = self.do(ctx, func(ctx context.Context, r server.RedisClient) {
		value, err := r.Get(ctx, self.key(networkId)).Result()
		if errors.Is(err, server.RedisNil) {
			return
		}
		server.Raise(err)
		subscriptionId = value
	})
	return
}

func (self *redisStripeTrialQuestionNotes) clear(ctx context.Context, networkId server.Id) error {
	return self.do(ctx, func(ctx context.Context, r server.RedisClient) {
		server.Raise(r.Del(ctx, self.key(networkId)).Err())
	})
}

// Whether the network was refused a trial within the last day and has not said no:
// its next purchase of the plan has no free days. False when Redis does not answer.
func stripeTrialQuestionOpen(ctx context.Context, networkId server.Id) bool {
	subscriptionId, err := stripeTrialQuestionNotes.get(ctx, networkId)
	if err != nil {
		glog.Warningf("[stripe]trial question: could not read the note of network %s: %s\n", networkId, err)
		return false
	}
	return subscriptionId != ""
}

func stripeClearTrialQuestion(ctx context.Context, networkId server.Id) {
	if err := stripeTrialQuestionNotes.clear(ctx, networkId); err != nil {
		glog.Warningf("[stripe]trial question: could not clear the note of network %s: %s\n", networkId, err)
	}
}

// ----- the refused trial -----

// stripeRefusedTrial is a trial that was refused with a question, as Stripe has it.
type stripeRefusedTrial struct {
	sub        *stripe.Subscription
	customerId string
	// the card it was refused with, or another way to pay (paysOnPage), nil once it
	// is detached
	card *stripe.PaymentMethod
	// of a way to pay that is not a card
	pages stripeTrialPayPages
	// the paid plans a yes made, in Stripe's order: the one of a declined payment
	// is over
	answers []*stripe.Subscription
	// other subscriptions of the customer that bill
	others []*stripe.Subscription
}

// stripeReadRefusedTrial reads the refused trial of a network, nil when the
// subscription is none, or another network's.
func stripeReadRefusedTrial(ctx context.Context, subscriptionId string, networkId server.Id) (*stripeRefusedTrial, error) {
	params := &stripe.SubscriptionParams{}
	params.Context = ctx
	params.AddExpand("default_payment_method")
	sub, err := stripeClient().Subscriptions.Get(subscriptionId, params)
	if err != nil {
		if stripeErrorStatus(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("read subscription %s: %w", subscriptionId, err)
	}
	if sub == nil || sub.Metadata[stripeMetadataNetworkId] != networkId.String() || !stripeTrialRefusalAsks(sub.Metadata[stripeMetadataCardCheck]) || sub.Customer == nil || sub.Customer.ID == "" {
		return nil, nil
	}
	trial := &stripeRefusedTrial{sub: sub, customerId: sub.Customer.ID}
	if card := sub.DefaultPaymentMethod; card != nil && card.ID != "" && card.Customer != nil && card.Customer.ID == trial.customerId {
		trial.card = card
	}
	if trial.paysOnPage() {
		if err := trial.readPayPages(ctx); err != nil {
			return nil, err
		}
	}
	listParams := &stripe.SubscriptionListParams{
		Customer: stripe.String(trial.customerId),
		Status:   stripe.String("all"),
	}
	listParams.Context = ctx
	iter := stripeClient().Subscriptions.List(listParams)
	for iter.Next() {
		other := iter.Subscription()
		switch {
		case other.ID == sub.ID:
		case other.Metadata[stripeMetadataRefusedTrial] == sub.ID:
			trial.answers = append(trial.answers, other)
		case !stripeSubscriptionOver(string(other.Status)):
			trial.others = append(trial.others, other)
		}
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("list the subscriptions of the customer of %s: %w", subscriptionId, err)
	}
	return trial, nil
}

// The paid plan the yes made, nil when there is none or its payment was declined.
func (self *stripeRefusedTrial) answer() *stripe.Subscription {
	for _, sub := range self.answers {
		if !stripeSubscriptionOver(string(sub.Status)) {
			return sub
		}
	}
	return nil
}

func (self *stripeRefusedTrial) answerBefore(now time.Time) time.Time {
	if 0 < self.sub.CanceledAt {
		return time.Unix(self.sub.CanceledAt, 0).UTC().Add(stripeTrialQuestionTime)
	}
	// refused just now, and not canceled yet
	return now.Add(stripeTrialQuestionTime).Truncate(time.Second)
}

// question is what the customer is asked, nil when it can't be answered with a yes
// anymore.
func (self *stripeRefusedTrial) question(now time.Time) *StripeTrialQuestion {
	answerBefore := self.answerBefore(now)
	if self.card == nil || self.sub.Metadata[stripeMetadataTrialAnswer] == stripeTrialAnswerClosed || !now.Before(answerBefore) {
		return nil
	}
	amount, currency, ok := stripeTrialFirstCharge(self.sub)
	if !ok || len(self.sub.Items.Data) != 1 {
		return nil
	}
	reason := StripeTrialQuestionReasonCard
	switch self.sub.Metadata[stripeMetadataCardCheck] {
	case stripeCardCheckAccountTrialUsed:
		reason = StripeTrialQuestionReasonAccount
	case stripeCardCheckNoCard:
		reason = StripeTrialQuestionReasonNoCard
	}
	return &StripeTrialQuestion{
		SubscriptionId: self.sub.ID,
		Reason:         reason,
		Plan:           self.sub.Metadata[stripeMetadataPlan],
		AmountDue:      stripeExactAmount(amount, currency),
		RenewPrice:     stripeExactAmount(self.sub.Items.Data[0].Price.UnitAmount, currency),
		AnswerBefore:   &answerBefore,
	}
}

// The metadata of the paid plan: the refused trial's, and which one it was.
func (self *stripeRefusedTrial) planMetadata() map[string]string {
	metadata := map[string]string{stripeMetadataRefusedTrial: self.sub.ID}
	for _, name := range []string{
		stripeMetadataNetworkId,
		stripeMetadataPlan,
		stripeMetadataPriceTier,
		stripeMetadataPriceTierEvidence,
		stripeMetadataOnboardingOffer,
	} {
		if value := self.sub.Metadata[name]; value != "" {
			metadata[name] = value
		}
	}
	return metadata
}

// The coupon of the welcome offer the refused trial was bought with, "" for none.
func (self *stripeRefusedTrial) planCouponId() (string, error) {
	if self.sub.Metadata[stripeMetadataOnboardingOffer] != "1" {
		return "", nil
	}
	couponId, err := StripeOnboardingCouponId()
	if err != nil {
		return "", fmt.Errorf("the welcome offer's coupon: %w", err)
	}
	return couponId, nil
}

// subscribe makes the paid plan on the card, once: a request sent again, or a second
// tap, gets the same one. After a declined payment the next yes is a new try.
func (self *stripeRefusedTrial) subscribe(ctx context.Context) (*stripe.Subscription, error) {
	params := &stripe.SubscriptionParams{
		Params: stripe.Params{
			Context:        ctx,
			IdempotencyKey: stripe.String(fmt.Sprintf("trial-answer-%s-%d", self.sub.ID, len(self.answers))),
		},
		Customer:             stripe.String(self.customerId),
		Items:                []*stripe.SubscriptionItemsParams{{Price: stripe.String(self.sub.Items.Data[0].Price.ID)}},
		DefaultPaymentMethod: stripe.String(self.card.ID),
		// the payment is tried now; one the bank wants confirmed leaves the
		// subscription incomplete, and Stripe's page finishes it
		PaymentBehavior: stripe.String("allow_incomplete"),
		BillingMode:     stripeClassicBillingMode(),
		PaymentSettings: &stripe.SubscriptionPaymentSettingsParams{
			SaveDefaultPaymentMethod: stripe.String(string(stripe.SubscriptionPaymentSettingsSaveDefaultPaymentMethodOnSubscription)),
		},
		Metadata: self.planMetadata(),
	}
	couponId, err := self.planCouponId()
	if err != nil {
		return nil, &stripeTrialAnswerNotSentError{err: err}
	}
	if couponId != "" {
		params.Discounts = []*stripe.SubscriptionDiscountParams{{Coupon: stripe.String(couponId)}}
	}
	return stripeOnceInFlight(ctx, func() (*stripe.Subscription, error) {
		return stripeClient().Subscriptions.New(params)
	})
}

// stripeOnceInFlight sends create, which has an idempotency key, and sends it again
// while another request with the key is in flight: a second tap waits for the first,
// and gets its answer.
func stripeOnceInFlight[R any](ctx context.Context, create func() (*R, error)) (*R, error) {
	for waitEnd := time.Now().Add(stripePlanChangeInFlightTimeout); ; {
		created, err := create()
		if err == nil {
			return created, nil
		}
		if stripeErrorStatus(err) != http.StatusConflict || waitEnd.Before(time.Now()) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(stripePlanChangeInFlightPoll):
		}
	}
}

// The plan was not asked of Stripe, so nothing was charged.
type stripeTrialAnswerNotSentError struct {
	err error
}

func (self *stripeTrialAnswerNotSentError) Error() string {
	return self.err.Error()
}

func (self *stripeTrialAnswerNotSentError) Unwrap() error {
	return self.err
}

// close closes the open page, detaches the card, unless another subscription of the
// customer charges it, and stamps the question over.
func (self *stripeRefusedTrial) close(ctx context.Context) error {
	if err := self.closePayPage(ctx); err != nil {
		return err
	}
	if self.card != nil && !self.cardServesAnother() {
		params := &stripe.PaymentMethodDetachParams{}
		params.Context = ctx
		if _, err := stripeClient().PaymentMethods.Detach(self.card.ID, params); err != nil {
			return fmt.Errorf("detach the card of the refused trial %s: %w", self.sub.ID, err)
		}
	}
	params := &stripe.SubscriptionParams{Metadata: map[string]string{stripeMetadataTrialAnswer: stripeTrialAnswerClosed}}
	params.Context = ctx
	if _, err := stripeClient().Subscriptions.Update(self.sub.ID, params); err != nil {
		return fmt.Errorf("stamp the answer on the refused trial %s: %w", self.sub.ID, err)
	}
	return nil
}

// Whether another subscription of the customer charges the card: its own, or the
// customer's default when it names none.
func (self *stripeRefusedTrial) cardServesAnother() bool {
	for _, sub := range append(append([]*stripe.Subscription{}, self.answers...), self.others...) {
		if stripeSubscriptionOver(string(sub.Status)) {
			continue
		}
		if sub.DefaultPaymentMethod == nil || sub.DefaultPaymentMethod.ID == "" || sub.DefaultPaymentMethod.ID == self.card.ID {
			return true
		}
	}
	return false
}

// ----- the report -----

// stripeVerifyWithTrialQuestion adds the question to the report of a trial that was
// refused with one. Once the customer said yes, the paid plan is the answer: the app
// whose answer was lost asks for the trial it knows.
func stripeVerifyWithTrialQuestion(
	result *VerifyStorePurchaseResult,
	err error,
	subscriptionId string,
	clientSession *session.ClientSession,
) (*VerifyStorePurchaseResult, error) {
	if err != nil || result == nil || result.Error == nil || subscriptionId == "" {
		return result, err
	}
	if result.Error.Code != PurchaseErrorCodeTrialUsed && result.Error.Code != PurchaseErrorCodeTrialNeedsCard {
		return result, nil
	}
	trial, err := stripeReadRefusedTrial(clientSession.Ctx, subscriptionId, clientSession.ByJwt.NetworkId)
	if err != nil {
		// the refusal stands, and its text says how to go on
		glog.Infof("[stripe]trial question: %s\n", err)
		return result, nil
	}
	if trial == nil {
		return result, nil
	}
	if paid := trial.answer(); paid != nil && paid.LatestInvoice != nil && paid.LatestInvoice.ID != "" {
		answered, err := verifyStripeInvoice(paid.LatestInvoice.ID, clientSession)
		return stripeVerifyNamingInvoice(answered, paid.LatestInvoice.ID), err
	}
	result.TrialQuestion = trial.question(server.NowUtc())
	return result, nil
}

// ----- the answer -----

// StripeTrialAnswer answers POST /subscription/stripe/trial-answer: with a yes it
// charges the amount the customer saw, once, however often the request comes, or opens
// the page where the customer pays it; with a no it charges nothing and lets the card
// go.
func StripeTrialAnswer(args *StripeTrialAnswerArgs, clientSession *session.ClientSession) (*StripeTrialAnswerResult, error) {
	if !stripeVerifySubscriptionIdPattern.MatchString(args.SubscriptionId) {
		return stripeTrialAnswerError(PurchaseErrorCodeInvalidRequest, "Unknown subscription."), nil
	}
	if args.Subscribe && args.AmountDue == nil {
		return stripeTrialAnswerError(PurchaseErrorCodeInvalidRequest, "amount_due is required."), nil
	}
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	trial, err := stripeReadRefusedTrial(ctx, args.SubscriptionId, networkId)
	if err != nil {
		glog.Infof("[stripe]trial question: %s\n", err)
		return stripeTrialAnswerStartFailed(), nil
	}
	if trial == nil {
		return stripeTrialAnswerError(PurchaseErrorCodeInvalidRequest, "Unknown subscription."), nil
	}
	if !args.Subscribe {
		return trial.answerNo(clientSession), nil
	}
	return trial.answerYes(args.AmountDue, clientSession), nil
}

func (self *stripeRefusedTrial) answerYes(amountDue *SubscriptionPrice, clientSession *session.ClientSession) *StripeTrialAnswerResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	paid := self.answer()
	if paid == nil || paid.Status == stripe.SubscriptionStatusIncomplete {
		if self.pages.open != nil {
			return self.sendToOpenPayPage(clientSession)
		}
	}
	if paid != nil && self.paysOnPage() {
		ended, err := self.endLeftPayment(ctx, paid)
		if err != nil {
			glog.Errorf("[stripe]trial question: %s\n", err)
			return stripeTrialAnswerUnknown()
		}
		if ended {
			paid = nil
		}
	}
	if paid == nil {
		question := self.question(server.NowUtc())
		if question == nil {
			glog.Infof("[stripe]trial question: a yes to subscription %s of network %s, whose question is over\n", self.sub.ID, networkId)
			return stripeTrialAnswerStartFailed()
		}
		if *question.AmountDue != *amountDue {
			return stripeTrialAnswerError(PurchaseErrorCodeQuoteExpired, stripePlanChangeQuoteExpiredMessage)
		}
		purchaseStart := newStripePurchaseStart(clientSession, stripePurchaseEntryTrialAnswer, &networkId, false)
		if refusal := purchaseStart.holdRefusal(ctx); refusal != nil {
			return stripeTrialAnswerError(refusal.Code, refusal.Message)
		}
		if refusal := purchaseStart.budgetRefusal(ctx, stripePurchaseStartSettingsFunc()); refusal != nil {
			return stripeTrialAnswerError(refusal.Code, refusal.Message)
		}
		// the refused trial never runs beside the plan
		if err := stripeCancelRefusedTrial(self.sub); err != nil {
			glog.Errorf("[stripe]trial question: %s\n", err)
			return stripeTrialAnswerStartFailed()
		}
		if refused := self.planRefusal(clientSession); refused != nil {
			return refused
		}
		if self.paysOnPage() {
			return self.sendToPayPage(purchaseStart, clientSession)
		}
		created, err := self.subscribe(ctx)
		if err != nil {
			var notSent *stripeTrialAnswerNotSentError
			status := stripeErrorStatus(err)
			if errors.As(err, &notSent) || 400 <= status && status < 500 && status != http.StatusConflict {
				// Stripe refused it: nothing was charged
				glog.Errorf("[stripe]trial question: subscription %s (network %s): %s\n", self.sub.ID, networkId, err)
				return stripeTrialAnswerStartFailed()
			}
			glog.Errorf("[stripe]trial question: subscription %s (network %s), not known whether it was charged: %s\n", self.sub.ID, networkId, err)
			return stripeTrialAnswerUnknown()
		}
		purchaseStart.recordOrigin(ctx, "")
		stripeTrialAnswerRecordFunc(ctx, networkId, model.AccountChangeTrail{
			Change:    model.AccountChangeStripePurchaseStarted,
			SubjectId: created.ID,
			New:       question.Plan,
		})
		paid = created
	}
	return self.settle(paid, clientSession)
}

// planRefusal is the answer for a network whose plan bills already, nil for none.
func (self *stripeRefusedTrial) planRefusal(clientSession *session.ClientSession) *StripeTrialAnswerResult {
	refusal := stripeTrialAnswerPlanRefusalFunc(clientSession, self.customerId)
	if refusal == "" {
		return nil
	}
	if read, err := stripeReadRefusedTrial(clientSession.Ctx, self.sub.ID, clientSession.ByJwt.NetworkId); err == nil && read != nil && read.answer() != nil {
		// a second tap: the first one's plan is the one that bills
		return read.settle(read.answer(), clientSession)
	}
	return stripeTrialAnswerError(PurchaseErrorCodeAlreadySubscribed, refusal)
}

// sendToOpenPayPage answers with the page an earlier yes opened. The customer may be
// paying on it now, so a plan it started is left alone.
func (self *stripeRefusedTrial) sendToOpenPayPage(clientSession *session.ClientSession) *StripeTrialAnswerResult {
	if refused := self.planRefusal(clientSession); refused != nil {
		return refused
	}
	if answer := stripeTrialPayPageAnswer(self.pages.open); answer != nil {
		return answer
	}
	return stripeTrialAnswerUnknown()
}

// sendToPayPage opens the page and answers with it. Nothing is charged by that, so a
// page Stripe doesn't make is no payment whose end isn't known.
func (self *stripeRefusedTrial) sendToPayPage(purchaseStart *stripePurchaseStart, clientSession *session.ClientSession) *StripeTrialAnswerResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	page, err := self.openPayPage(ctx, networkId)
	if err != nil {
		glog.Errorf("[stripe]trial question: no page for the refused trial %s of network %s: %s\n", self.sub.ID, networkId, err)
		return stripeTrialAnswerStartFailed()
	}
	if page.LastResponse == nil || page.LastResponse.Header.Get(stripeIdempotentReplayedHeader) != "true" {
		stripeCountTrialPayPage(self.payPageKind(), stripeTrialPayPageOpened)
	}
	// for a burst of the page's declined cards, and for the network's next purchase,
	// to find
	purchaseStart.recordOrigin(ctx, page.ID)
	stripeRecordProCheckout(ctx, networkId, page.ID)
	answer := stripeTrialPayPageAnswer(page)
	if answer == nil {
		glog.Errorf("[stripe]trial question: the page %s of the refused trial %s has no address\n", page.ID, self.sub.ID)
		return stripeTrialAnswerStartFailed()
	}
	glog.Infof("[stripe]trial question: network %s pays on the page %s after the refused trial %s\n", networkId, page.ID, self.sub.ID)
	return answer
}

// settle answers a yes by what became of the paid plan's invoice. The answer to a
// repeated request is the first one's, so the invoice is read.
func (self *stripeRefusedTrial) settle(paid *stripe.Subscription, clientSession *session.ClientSession) *StripeTrialAnswerResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	invoice, outcome, err := stripeTrialAnswerInvoice(ctx, paid)
	if err != nil {
		glog.Errorf("[stripe]trial question: subscription %s (network %s), not known whether it was charged: %s\n", paid.ID, networkId, err)
		return stripeTrialAnswerUnknown()
	}
	switch outcome {
	case stripePlanChangePaid:
		stripeClearTrialQuestion(ctx, networkId)
		if err := stripeTrialAnswerCreditFunc(&StripeEventInvoiceObject{
			Id:            invoice.ID,
			Total:         int(invoice.Total),
			Currency:      string(invoice.Currency),
			BillingReason: string(invoice.BillingReason),
		}, clientSession); err != nil {
			// invoice.paid credits it, and Stripe repeats that until it does
			glog.Infof("[stripe]trial question: invoice %s is paid and not credited yet: %s\n", invoice.ID, err)
		}
		glog.Infof("[stripe]trial question: network %s subscribed (subscription %s, invoice %s) after the refused trial %s\n", networkId, paid.ID, invoice.ID, self.sub.ID)
		return &StripeTrialAnswerResult{Status: StripeTrialAnswerStatusSubscribed}
	case stripePlanChangeConfirm:
		if confirmUrl := stripeHostedInvoiceUrlAllowed(invoice.HostedInvoiceURL); confirmUrl != "" {
			return &StripeTrialAnswerResult{Status: StripeTrialAnswerStatusConfirm, ConfirmUrl: confirmUrl}
		}
		// nowhere to confirm it
	case stripePlanChangeProcessing:
		return stripeTrialAnswerUnknown()
	}
	if invoice.BillingReason != stripeInvoiceBillingReasonSubscriptionCreate {
		// a later period's: the plan was paid for
		return &StripeTrialAnswerResult{Status: StripeTrialAnswerStatusSubscribed}
	}
	if err := stripeEndUnpaidAnswer(ctx, paid, invoice); err != nil {
		glog.Errorf("[stripe]trial question: %s\n", err)
		return stripeTrialAnswerUnknown()
	}
	glog.Infof("[stripe]trial question: the payment of network %s after the refused trial %s was declined\n", networkId, self.sub.ID)
	return stripeTrialAnswerError(PurchaseErrorCodeCardDeclined, stripePlanChangeDeclinedMessage)
}

func (self *stripeRefusedTrial) answerNo(clientSession *session.ClientSession) *StripeTrialAnswerResult {
	ctx := clientSession.Ctx
	if self.pages.open != nil {
		if err := self.closePayPage(ctx); err != nil {
			glog.Infof("[stripe]trial question: %s\n", err)
			read, readErr := stripeReadRefusedTrial(ctx, self.sub.ID, clientSession.ByJwt.NetworkId)
			if readErr != nil || read == nil || read.pages.open != nil {
				// it can still be paid on
				return stripeTrialAnswerUnknown()
			}
			// finished just now
			return read.answerNo(clientSession)
		}
	}
	paid := self.answer()
	if paid != nil && self.paysOnPage() {
		ended, err := self.endLeftPayment(ctx, paid)
		if err != nil {
			glog.Errorf("[stripe]trial question: %s\n", err)
			return stripeTrialAnswerUnknown()
		}
		if ended {
			paid = nil
		}
	}
	if paid != nil {
		invoice, outcome, err := stripeTrialAnswerInvoice(ctx, paid)
		if err != nil {
			glog.Errorf("[stripe]trial question: subscription %s: %s\n", paid.ID, err)
			return stripeTrialAnswerUnknown()
		}
		if outcome != stripePlanChangeConfirm {
			// a yes came first, and its answer was lost
			return self.settle(paid, clientSession)
		}
		if err := stripeEndUnpaidAnswer(ctx, paid, invoice); err != nil {
			glog.Errorf("[stripe]trial question: %s\n", err)
			return stripeTrialAnswerUnknown()
		}
		paid.Status = stripe.SubscriptionStatusCanceled
	}
	stripeClearTrialQuestion(ctx, clientSession.ByJwt.NetworkId)
	err := stripeCancelRefusedTrial(self.sub)
	if err == nil {
		err = self.close(ctx)
	}
	if err != nil {
		// nothing was charged, and the hourly sweep lets the card go
		glog.Warningf("[stripe]trial question: %s\n", err)
	} else {
		self.countUnpaidPayPage(stripeTrialPayPageClosed)
	}
	return &StripeTrialAnswerResult{Status: StripeTrialAnswerStatusClosed}
}

// The paid plan's latest invoice and what became of it.
func stripeTrialAnswerInvoice(ctx context.Context, paid *stripe.Subscription) (*stripe.Invoice, stripePlanChangeOutcome, error) {
	if paid.LatestInvoice == nil || paid.LatestInvoice.ID == "" {
		return nil, stripePlanChangeProcessing, fmt.Errorf("subscription %s names no invoice", paid.ID)
	}
	params := &stripe.InvoiceParams{Params: stripe.Params{Context: ctx}}
	params.AddExpand("payments.data.payment.payment_intent")
	invoice, err := stripeClient().Invoices.Get(paid.LatestInvoice.ID, params)
	if err != nil {
		return nil, stripePlanChangeProcessing, fmt.Errorf("read invoice %s: %w", paid.LatestInvoice.ID, err)
	}
	return invoice, stripePlanChangeOutcomeOf(invoice), nil
}

// Ends a paid plan whose first payment did not go through, so that nothing can take
// it later: the invoice is voided, then the subscription canceled.
func stripeEndUnpaidAnswer(ctx context.Context, paid *stripe.Subscription, invoice *stripe.Invoice) error {
	if invoice.Status != stripe.InvoiceStatusVoid {
		if _, err := stripeClient().Invoices.VoidInvoice(invoice.ID, &stripe.InvoiceVoidInvoiceParams{Params: stripe.Params{Context: ctx}}); err != nil {
			// its page can still take a payment
			return fmt.Errorf("void invoice %s of subscription %s: %w", invoice.ID, paid.ID, err)
		}
	}
	params := &stripe.SubscriptionCancelParams{}
	params.Context = ctx
	if _, err := stripeClient().Subscriptions.Cancel(paid.ID, params); err != nil {
		// Stripe ends it by itself: its only invoice is void
		glog.Infof("[stripe]trial question: could not cancel the unpaid subscription %s: %s\n", paid.ID, err)
	}
	return nil
}

// What a yes does in the database: whether a plan bills already, the trail and the
// credit. Replaceable only by hermetic tests.
var (
	stripeTrialAnswerPlanRefusalFunc = stripeNewSubscriptionRefusal
	stripeTrialAnswerRecordFunc      = model.RecordAccountChange
	stripeTrialAnswerCreditFunc      = func(invoice *StripeEventInvoiceObject, clientSession *session.ClientSession) error {
		clearSubscriptionDetailsCached(clientSession.Ctx, clientSession.ByJwt.NetworkId)
		_, err := stripeCreditInvoiceWithOnboarding(invoice, clientSession)
		return err
	}
)

// ----- the questions nobody answered -----

// How far back the sweep looks for refused trials. Three days: each is closed a day
// after its refusal, and a run that fails has two days of later ones.
const stripeTrialQuestionSweepWindow = 3 * stripeTrialQuestionTime

// What closing one question counts as against the sweep's call budget: the reads of
// the trial, of its pages and of its customer's subscriptions, the page's end, the
// detach and the stamp.
const stripeTrialQuestionCloseCalls = 6

// stripeSweepTrialQuestions lets the cards go of the questions that nobody answered
// within stripeTrialQuestionTime, found through Stripe's search: at most maxCalls
// calls to Stripe a run. It returns how many it closed, and the first error.
func stripeSweepTrialQuestions(ctx context.Context, now time.Time, maxCalls int) (closedCount int, returnErr error) {
	calls := 0
	for _, stamp := range stripeTrialAskingStamps {
		calls += 1
		if maxCalls < calls {
			return
		}
		iter := stripeClient().Subscriptions.Search(&stripe.SubscriptionSearchParams{
			SearchParams: stripe.SearchParams{
				Context: ctx,
				Query: fmt.Sprintf(
					`metadata['%s']:'%s' AND status:'%s' AND created>%d`,
					stripeMetadataCardCheck, stamp, stripe.SubscriptionStatusCanceled, now.Add(-stripeTrialQuestionSweepWindow).Unix(),
				),
				Limit:  stripe.Int64(stripeAbandonedSheetSearchPageSize),
				Single: true,
			},
		})
		for iter.Next() {
			sub := iter.Subscription()
			if sub.Metadata[stripeMetadataTrialAnswer] == stripeTrialAnswerClosed || sub.CanceledAt <= 0 || now.Before(time.Unix(sub.CanceledAt, 0).Add(stripeTrialQuestionTime)) {
				continue
			}
			networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
			if err != nil {
				continue
			}
			calls += stripeTrialQuestionCloseCalls
			if maxCalls < calls {
				return
			}
			trial, err := stripeReadRefusedTrial(ctx, sub.ID, networkId)
			if err == nil && trial != nil {
				if err = trial.close(ctx); err == nil {
					trial.countUnpaidPayPage(stripeTrialPayPageExpired)
				}
			}
			if err != nil {
				glog.Warningf("[stripe]trial question: %s\n", err)
				returnErr = errors.Join(returnErr, err)
				continue
			}
			closedCount += 1
		}
		if err := iter.Err(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("search the refused trials: %w", err))
		}
	}
	return
}
