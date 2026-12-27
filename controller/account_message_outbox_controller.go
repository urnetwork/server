// Delivery of the account message outbox (model/account_message_outbox_model.go).
//
// A state change that owes its account an email or SMS adds the message in its
// own transaction (`addAccountMessageInTx`, or the model for the messages it
// writes itself), instead of sending after the commit, where a crash between the
// commit and the send lost the message and a failed send was dropped. The
// delivery task (`DeliverAccountMessages`, every minute and right after a
// deploy) claims due messages one at a time, sends each through the message
// sender with its send timeout, and records the outcome: a failed send is due
// again after a backoff, and a message that fails `maxAttemptCount` times is
// abandoned. A claim leases the message to one attempt, so concurrent or
// repeated deliveries send a message once; only a crash between a send and its
// record sends it again, once the lease ends.
//
// Only the templates in `accountMessageTemplates` go through the outbox. Codes
// a person is waiting for (verification, password reset) are sent in their
// request, which reports a failed send.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The templates that go through the outbox, by name, each with a constructor the
// stored fields decode into.
var accountMessageTemplates = map[string]func() Template{
	(&SubscriptionEndedTemplate{}).Name(): func() Template {
		return &SubscriptionEndedTemplate{}
	},
	// a Stripe renewal that did not go through, owed with its failed-renewal
	// ledger row and withdrawn when the invoice is paid
	// (subscription_stripe_dunning.go)
	(&SubscriptionPaymentFailedTemplate{}).Name(): func() Template {
		return &SubscriptionPaymentFailedTemplate{}
	},
	(&SubscriptionDataAppliedTemplate{}).Name(): func() Template {
		return &SubscriptionDataAppliedTemplate{}
	},
	// a data code bought with a coin, owed in the credit's transaction
	// (crypto_pay_credit.go)
	(&SubscriptionTransferBalanceCodeTemplate{}).Name(): func() Template {
		return &SubscriptionTransferBalanceCodeTemplate{}
	},
	(&X402ReceiptTemplate{}).Name(): func() Template {
		return &X402ReceiptTemplate{}
	},
	// Pay with Gamma (gamma_credit.go): the receipt of each credited intent,
	// and the one notice of an automatic charge the chain skipped
	(&GammaReceiptTemplate{}).Name(): func() Template {
		return &GammaReceiptTemplate{}
	},
	(&GammaChargeSkippedTemplate{}).Name(): func() Template {
		return &GammaChargeSkippedTemplate{}
	},
	// written by the model (model.AuthPasswordSetTemplateName)
	(&AuthPasswordSetTemplate{}).Name(): func() Template {
		return &AuthPasswordSetTemplate{}
	},
	// written by the model (model.NetworkWelcomeTemplateName)
	(&NetworkWelcomeTemplate{}).Name(): func() Template {
		return &NetworkWelcomeTemplate{}
	},
	// support's notification of a network's Embed request, written by the
	// model (model.EmbedRequestTemplateName); email only
	(&EmbedRequestTemplate{}).Name(): func() Template {
		return &EmbedRequestTemplate{}
	},
	// the security notices, written by the model with the change they report
	// (model/security_notice_model.go); email only
	(&SecurityPayoutWalletChangedTemplate{}).Name(): func() Template {
		return &SecurityPayoutWalletChangedTemplate{}
	},
	(&SecuritySignInChangedTemplate{}).Name(): func() Template {
		return &SecuritySignInChangedTemplate{}
	},
	(&SecurityApiKeyChangedTemplate{}).Name(): func() Template {
		return &SecurityApiKeyChangedTemplate{}
	},
	(&SecurityAuthKeyChangedTemplate{}).Name(): func() Template {
		return &SecurityAuthKeyChangedTemplate{}
	},
	(&SecurityNetworkAuthorityChangedTemplate{}).Name(): func() Template {
		return &SecurityNetworkAuthorityChangedTemplate{}
	},
	// a start of the network's indexer enclave that no person asked for, written
	// by the model with the start (model/compute_indexer_notice_model.go); email
	// only
	(&IndexerRestartedTemplate{}).Name(): func() Template {
		return &IndexerRestartedTemplate{}
	},
	// the warning of a hosted proxy that sent to SMTP's port 25, written by
	// the model with the warning (model/network_ban_warning_model.go); email
	// only
	(&HostedProxySmtpWarningTemplate{}).Name(): func() Template {
		return &HostedProxySmtpWarningTemplate{}
	},
	(&SecurityRecoveryCodeUsedTemplate{}).Name(): func() Template {
		return &SecurityRecoveryCodeUsedTemplate{}
	},
	// the service reminders (service_reminders_controller.go)
	(&ProEndingTemplate{}).Name(): func() Template {
		return &ProEndingTemplate{}
	},
	(&TrialEndingTemplate{}).Name(): func() Template {
		return &TrialEndingTemplate{}
	},
	// a Stripe trial whose price a new card moved after its reminder went out
	// (subscription_stripe_trial_tier.go)
	(&TrialPriceChangedTemplate{}).Name(): func() Template {
		return &TrialPriceChangedTemplate{}
	},
	// the trial end confirmations (trial_mail_controller.go): Pro started,
	// the trial ended; and the dunning's notice of a failed first charge
	// after a trial, in the reader's language
	(&TrialConvertedTemplate{}).Name(): func() Template {
		return &TrialConvertedTemplate{}
	},
	(&TrialEndedTemplate{}).Name(): func() Template {
		return &TrialEndedTemplate{}
	},
	(&TrialPaymentFailedTemplate{}).Name(): func() Template {
		return &TrialPaymentFailedTemplate{}
	},
	// a gift year ends in 14 days (email only; the mail policy decides who)
	(&GiftEndingTemplate{}).Name(): func() Template {
		return &GiftEndingTemplate{}
	},
	// a paid gift order's cards (gift_delivery.go): the buyer's now, each
	// friend's on the buyer's date; each reads its order and card when sent
	(&GiftCardsBuyerTemplate{}).Name(): func() Template {
		return &GiftCardsBuyerTemplate{}
	},
	(&GiftCardFriendTemplate{}).Name(): func() Template {
		return &GiftCardFriendTemplate{}
	},
	// §21.8's notice of an abuse action or lift, owed with the action
	// (abuse_action_controller.go); email only
	(&AbuseActionNoticeTemplate{}).Name(): func() Template {
		return &AbuseActionNoticeTemplate{}
	},
	// §19.4's downgrade grace warnings, written by the model's grace pass
	// (model.RunDowngradeGracePass); email only
	(&StorageGraceWarningTemplate{}).Name(): func() Template {
		return &StorageGraceWarningTemplate{}
	},
	// when a network's files with us go after its plan's end, written by the
	// model's pass (model.RunNetworkPlanEndNotices), which reads from the
	// outbox whether each was sent; email only
	(&StoragePlanEndTemplate{}).Name(): func() Template {
		return &StoragePlanEndTemplate{}
	},
	// §20.9's mails of a Team's seats and plan (model/team_notice_model.go);
	// email only
	(&TeamSeatWaitTemplate{}).Name(): func() Template {
		return &TeamSeatWaitTemplate{}
	},
	(&TeamSeatReadyTemplate{}).Name(): func() Template {
		return &TeamSeatReadyTemplate{}
	},
	(&TeamStoreRenewalTemplate{}).Name(): func() Template {
		return &TeamStoreRenewalTemplate{}
	},
	(&TeamPlanEndedTemplate{}).Name(): func() Template {
		return &TeamPlanEndedTemplate{}
	},
}

// Counts delivery outcomes by template and result (sent, retried, abandoned,
// lease_lost).
var accountMessageDeliveryCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "account_message",
		Name:      "outbox_deliveries_total",
		Help:      "Account message outbox delivery outcomes, by template and result",
	},
	[]string{"template", "result"},
)

// Registers the delivery metric with the default registry.
func init() {
	prometheus.MustRegister(accountMessageDeliveryCounter)
}

// The default-level reports of delivery problems: a failed send due again, a
// message given up, and a claim that outlived its lease (the message may go out
// twice).
var (
	accountMessageRetryReports     = newBoundedReport(defaultAccountMessageDeliverySettings().reportInterval)
	accountMessageAbandonReports   = newBoundedReport(defaultAccountMessageDeliverySettings().reportInterval)
	accountMessageLeaseLostReports = newBoundedReport(defaultAccountMessageDeliverySettings().reportInterval)
)

// The template's metric label: its name when it goes through the outbox, so the
// label set stays bounded.
func accountMessageTemplateLabel(templateName string) string {
	if _, ok := accountMessageTemplates[templateName]; ok {
		return templateName
	}
	return "unregistered"
}

// A message for the outbox. The key identifies the state change that owes it.
type accountMessage struct {
	key       string
	networkId *server.Id
	userAuth  string
	template  Template
	// nil is due at once; otherwise due at this time, at once when it has passed
	deliverTime *time.Time
}

// A template that reads what it renders when it is sent instead of keeping it
// in the outbox (a gift's order, codes and card PDF, so a PDF never sits in the
// stored json). A load error is a failed attempt that says nothing about the
// sender; errAccountMessageWithdrawn gives the message up at once.
type accountMessageLoader interface {
	LoadAccountMessage(ctx context.Context) error
}

// The state that owed a message no longer does (a refunded gift order): the
// delivery gives the message up instead of retrying it.
var errAccountMessageWithdrawn = errors.New("withdrawn")

// A template that acts once its message is finished: sent, or given up after
// it was decoded (a friend's gift email lets an unlinked crypto order forget
// its buyer's address). It runs after the outcome is recorded and never
// changes it; an error is logged, so the work must also be done elsewhere
// for a message given up undecoded, or a run that stopped in between.
type accountMessageFinisher interface {
	AccountMessageFinished(ctx context.Context)
}

// The model's arguments for the message. The template must go through the
// outbox.
func (self *accountMessage) args() *model.AccountMessageArgs {
	templateName := self.template.Name()
	if _, ok := accountMessageTemplates[templateName]; !ok {
		panic(fmt.Errorf("account message template %s does not go through the outbox", templateName))
	}
	templateJson, err := json.Marshal(self.template)
	if err != nil {
		panic(err)
	}
	return &model.AccountMessageArgs{
		Key:          self.key,
		NetworkId:    self.networkId,
		UserAuth:     self.userAuth,
		TemplateName: templateName,
		TemplateJson: string(templateJson),
		DeliverTime:  self.deliverTime,
	}
}

// Adds the message in the caller's transaction (`model.AddAccountMessageInTx`).
// Returns false when a message with the key exists.
func addAccountMessageInTx(ctx context.Context, tx server.PgTx, message *accountMessage) bool {
	return model.AddAccountMessageInTx(ctx, tx, message.args())
}

// Adds the messages in the caller's transaction in one round trip.
func addAccountMessagesInTx(ctx context.Context, tx server.PgTx, messages []*accountMessage) {
	argsList := []*model.AccountMessageArgs{}
	for _, message := range messages {
		argsList = append(argsList, message.args())
	}
	model.AddAccountMessagesInTx(ctx, tx, argsList)
}

// The template a stored message renders, decoded from its fields.
func decodeAccountMessageTemplate(templateName string, templateJson string) (Template, error) {
	newTemplate, ok := accountMessageTemplates[templateName]
	if !ok {
		// a newer build may know it; keep it due for that build
		return nil, fmt.Errorf("account message template %s is not registered", templateName)
	}
	template := newTemplate()
	if err := json.Unmarshal([]byte(templateJson), template); err != nil {
		return nil, fmt.Errorf("account message template %s does not decode: %w", templateName, err)
	}
	return template, nil
}

// Tunables of the delivery task and its runs.
type accountMessageDeliverySettings struct {
	// How often the delivery task runs when no run left due messages behind.
	deliverInterval time.Duration
	// The longest one delivery run claims messages before it leaves the rest
	// to the next run. The task may run twice as long, so the last send's
	// record fits.
	runBudget time.Duration
	// A claim's lease. It must outlast one send and its record, whose
	// recordTimeout starts after the send: it is longer than the longest send
	// email.yml allows (accountMessageSendSettings.maxSendTimeout) and
	// recordTimeout together, and than two such sends.
	claimLease time.Duration
	// The backoff after a failed send, which doubles from the base to the cap.
	retryBaseDelay time.Duration
	retryMaxDelay  time.Duration
	// A message is abandoned after this many failed attempts, about 15 hours
	// after the first with the default backoff.
	maxAttemptCount int
	// A run stops after this many failed sends in a row (an outage) and leaves
	// the rest to the next run.
	maxConsecutiveFailureCount int
	// Delivered and abandoned messages, with their recipients, are removed
	// this long after they were added. A writer's key is remembered as long.
	retention time.Duration
	// The most finished messages one run removes.
	removeLimit int
	// The minimum time between two default-level reports of each delivery
	// problem.
	reportInterval time.Duration
	// Bounds each record of an attempt's outcome, which outlives the run's
	// cancellation. It starts when the record does, after the send, so a send
	// however slow leaves the record all of it (QD-1220).
	recordTimeout time.Duration
}

// The production settings.
func defaultAccountMessageDeliverySettings() *accountMessageDeliverySettings {
	return &accountMessageDeliverySettings{
		deliverInterval:            1 * time.Minute,
		runBudget:                  5 * time.Minute,
		claimLease:                 10 * time.Minute,
		retryBaseDelay:             1 * time.Minute,
		retryMaxDelay:              1 * time.Hour,
		maxAttemptCount:            20,
		maxConsecutiveFailureCount: 3,
		retention:                  7 * 24 * time.Hour,
		removeLimit:                10000,
		reportInterval:             1 * time.Minute,
		recordTimeout:              30 * time.Second,
	}
}

// One delivery run: claims due messages one at a time, sends each and records
// the outcome, until none is due, the budget is spent, the context ends, or
// sends keep failing. Not safe for concurrent use; runs in other goroutines or
// processes coordinate through the claims.
type accountMessageDelivery struct {
	ctx      context.Context
	sender   MessageSender
	now      func() time.Time
	settings *accountMessageDeliverySettings
	// Makes each record's context from its parent and recordTimeout:
	// context.WithTimeout, which a test replaces with a clock it moves on
	// during a send, so a send held past the timeout needs no real time.
	contextWithTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)

	sentCount               int
	retryCount              int
	abandonCount            int
	consecutiveFailureCount int
}

// A run that sends with `sender` and reads time from `now`.
func newAccountMessageDelivery(
	ctx context.Context,
	sender MessageSender,
	now func() time.Time,
	settings *accountMessageDeliverySettings,
) *accountMessageDelivery {
	return &accountMessageDelivery{
		ctx:                ctx,
		sender:             sender,
		now:                now,
		settings:           settings,
		contextWithTimeout: context.WithTimeout,
	}
}

// Delivers due messages. Returns whether due messages may be left because the
// budget or the context ended the run; a run that stops after failed sends
// leaves the rest to the next interval.
func (self *accountMessageDelivery) Run() (more bool) {
	endTime := self.now().Add(self.settings.runBudget)
	for {
		select {
		case <-self.ctx.Done():
			return true
		default:
		}
		if self.settings.maxConsecutiveFailureCount <= self.consecutiveFailureCount {
			return false
		}
		now := self.now()
		if !now.Before(endTime) {
			return true
		}
		message := model.ClaimAccountMessage(self.ctx, now, self.settings.claimLease)
		if message == nil {
			return false
		}
		self.deliver(message)
	}
}

// The wait before a message's next attempt, after `attemptCount` failed ones.
func (self *accountMessageDelivery) retryDelay(attemptCount int) time.Duration {
	delay := self.settings.retryBaseDelay
	for i := 1; i < attemptCount && delay < self.settings.retryMaxDelay; i += 1 {
		delay *= 2
	}
	return min(delay, self.settings.retryMaxDelay)
}

// Sends one claimed message and records the outcome. A template that reads what
// it renders reads it first (accountMessageLoader), and a template about a
// network is given its network's name (nameAccountMessageNetwork). The record
// runs on its own context (recordContext), made after the send. A message
// claimed more often than the most attempts, each without a recorded outcome (a
// process that keeps stopping in the send), is abandoned unsent, and a withdrawn
// one (errAccountMessageWithdrawn) at once.
func (self *accountMessageDelivery) deliver(message *model.AccountMessage) {
	templateLabel := accountMessageTemplateLabel(message.TemplateName)
	// nil until decoded
	var template Template
	err := func() error {
		if self.settings.maxAttemptCount < message.AttemptCount {
			return fmt.Errorf("claimed %d times without a recorded outcome", message.AttemptCount)
		}
		decoded, err := decodeAccountMessageTemplate(message.TemplateName, message.TemplateJson)
		if err != nil {
			// says nothing about the sender
			return err
		}
		template = decoded
		if loader, ok := template.(accountMessageLoader); ok {
			// what the message renders, read now; says nothing about the sender
			if err := loader.LoadAccountMessage(self.ctx); err != nil {
				return err
			}
		}
		// a notice about a network names it as it stands now (QD-1216)
		if err := nameAccountMessageNetwork(self.ctx, message.NetworkId, template); err != nil {
			// says nothing about the sender
			return err
		}
		sendOpts := []any{}
		if message.NetworkId != nil {
			// for the one-click unsubscribe link of an email a recipient can
			// stop (account_email_stream.go)
			sendOpts = append(sendOpts, AccountEmailNetwork(*message.NetworkId))
		}
		if err := self.sender.SendAccountMessageTemplate(message.UserAuth, template, sendOpts...); err != nil {
			// failed sends in a row end the run
			self.consecutiveFailureCount += 1
			return err
		}
		self.consecutiveFailureCount = 0
		return nil
	}()

	// made after the send, so the send's time is not taken from the record's
	recordCtx, recordCancel := self.recordContext()
	defer recordCancel()
	if err == nil {
		if model.CompleteAccountMessage(recordCtx, message.MessageId, *message.ClaimId, self.now()) {
			self.sentCount += 1
			accountMessageDeliveryCounter.WithLabelValues(templateLabel, "sent").Inc()
			self.finished(template)
		} else {
			self.reportLeaseLost(message)
		}
		return
	}

	failure := "failed"
	withdrawn := errors.Is(err, errAccountMessageWithdrawn)
	if withdrawn {
		failure = "withdrawn"
	} else if errors.Is(err, context.DeadlineExceeded) {
		failure = "timeout"
	}
	now := self.now()
	if self.settings.maxAttemptCount <= message.AttemptCount || withdrawn {
		if !model.AbandonAccountMessage(recordCtx, message.MessageId, *message.ClaimId, now, err.Error()) {
			self.reportLeaseLost(message)
			return
		}
		self.abandonCount += 1
		accountMessageDeliveryCounter.WithLabelValues(templateLabel, "abandoned").Inc()
		self.finished(template)
		if suppressedCount, ok := accountMessageAbandonReports.Allow(now); ok {
			glog.Infof(
				"[outbox]abandoned account message %s (%s) after %d attempts: the last %s; %d more abandoned since the last report\n",
				message.MessageId,
				message.TemplateName,
				message.AttemptCount,
				failure,
				suppressedCount,
			)
		}
		return
	}
	deliverTime := now.Add(self.retryDelay(message.AttemptCount))
	if !model.RetryAccountMessage(recordCtx, message.MessageId, *message.ClaimId, deliverTime, err.Error()) {
		self.reportLeaseLost(message)
		return
	}
	self.retryCount += 1
	accountMessageDeliveryCounter.WithLabelValues(templateLabel, "retried").Inc()
	if suppressedCount, ok := accountMessageRetryReports.Allow(now); ok {
		glog.Infof(
			"[outbox]account message %s (%s) attempt %d %s, due again at %s; %d more retried since the last report\n",
			message.MessageId,
			message.TemplateName,
			message.AttemptCount,
			failure,
			deliverTime.Format(time.RFC3339),
			suppressedCount,
		)
	}
}

// The context one record of an outcome runs on, made when the record starts so
// it has the whole recordTimeout whatever the attempt took before it (QD-1220).
// It is detached from the run's cancellation (a drain, the task's max time): a
// send that went out must be recorded, or it is sent again when its lease ends.
func (self *accountMessageDelivery) recordContext() (context.Context, context.CancelFunc) {
	return self.contextWithTimeout(context.WithoutCancel(self.ctx), self.settings.recordTimeout)
}

// Lets a template act on its message's recorded outcome
// (accountMessageFinisher), within its own recordTimeout; nothing for a
// template not decoded.
func (self *accountMessageDelivery) finished(template Template) {
	finisher, ok := template.(accountMessageFinisher)
	if !ok {
		return
	}
	ctx, cancel := self.recordContext()
	defer cancel()
	server.HandleError(func() {
		finisher.AccountMessageFinished(ctx)
	})
}

// Counts and reports a claim whose lease ended before its outcome was recorded.
// Another attempt claimed the message, so it may be sent twice.
func (self *accountMessageDelivery) reportLeaseLost(message *model.AccountMessage) {
	accountMessageDeliveryCounter.WithLabelValues(accountMessageTemplateLabel(message.TemplateName), "lease_lost").Inc()
	if suppressedCount, ok := accountMessageLeaseLostReports.Allow(self.now()); ok {
		glog.Infof(
			"[outbox]account message %s (%s) attempt %d outlived its claim; %d more since the last report\n",
			message.MessageId,
			message.TemplateName,
			message.AttemptCount,
			suppressedCount,
		)
	}
}

// The delivery task takes no arguments.
type DeliverAccountMessagesArgs struct {
}

// What one delivery run did.
type DeliverAccountMessagesResult struct {
	SentCount    int `json:"sent_count"`
	RetryCount   int `json:"retry_count"`
	AbandonCount int `json:"abandon_count"`
	// due messages may be left; the next run starts at once
	More bool `json:"more"`
}

// Schedules a delivery run now. Run at startup, so a deploy delivers what the
// previous build left due.
func ScheduleDeliverAccountMessages(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleDeliverAccountMessagesAt(clientSession, tx, server.NowUtc())
}

// Schedules the next delivery run, one run at a time.
func scheduleDeliverAccountMessagesAt(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		DeliverAccountMessages,
		&DeliverAccountMessagesArgs{},
		clientSession,
		task.RunOnce("deliver_account_messages"),
		task.RunAt(runAt),
		task.MaxTime(2*defaultAccountMessageDeliverySettings().runBudget),
	)
}

// Delivers the due account messages, then removes finished ones past their
// retention.
func DeliverAccountMessages(
	_ *DeliverAccountMessagesArgs,
	clientSession *session.ClientSession,
) (*DeliverAccountMessagesResult, error) {
	settings := defaultAccountMessageDeliverySettings()
	delivery := newAccountMessageDelivery(
		clientSession.Ctx,
		GetAWSMessageSender(),
		server.NowUtc,
		settings,
	)
	more := delivery.Run()
	select {
	case <-clientSession.Ctx.Done():
		// a drain or the max time ended the run; the next run removes them
	default:
		model.RemoveFinishedAccountMessages(
			clientSession.Ctx,
			server.NowUtc().Add(-settings.retention),
			settings.removeLimit,
		)
	}
	return &DeliverAccountMessagesResult{
		SentCount:    delivery.sentCount,
		RetryCount:   delivery.retryCount,
		AbandonCount: delivery.abandonCount,
		More:         more,
	}, nil
}

// Schedules the next run: at once when this one left due messages, else after
// the interval.
func DeliverAccountMessagesPost(
	_ *DeliverAccountMessagesArgs,
	result *DeliverAccountMessagesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	runAt := server.NowUtc().Add(defaultAccountMessageDeliverySettings().deliverInterval)
	if result.More {
		runAt = server.NowUtc()
	}
	scheduleDeliverAccountMessagesAt(clientSession, tx, runAt)
	return nil
}
