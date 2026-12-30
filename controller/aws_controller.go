package controller

import (
	htmltemplate "html/template"
	texttemplate "text/template"

	// "net/url"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/pinpointsmsvoicev2"
	"github.com/aws/aws-sdk-go/service/ses"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// this controller is for account messages only
// marketing messages are sent via a separate channel

// Tunables of the account message sender.
type accountMessageSendSettings struct {
	// Bounds every SES and SMS call when email.yml sets no send timeout. SES
	// and Pinpoint answer in well under a second; the bound only has to
	// outlast a slow network and the SDK's own retries, and keeps a hung call
	// from holding an API request or the task worker that sends.
	defaultSendTimeout time.Duration
	// The largest send timeout email.yml can set; larger values are clamped. A
	// call that needs longer will not succeed, whatever waits on a send (an
	// API request, a task) should not wait longer, and an outbox claim must
	// outlast two sends (accountMessageDeliverySettings.claimLease).
	maxSendTimeout time.Duration
	// The minimum time between two default-level reports of failed account
	// message calls.
	failureReportInterval time.Duration
}

// The production settings.
func defaultAccountMessageSendSettings() *accountMessageSendSettings {
	return &accountMessageSendSettings{
		defaultSendTimeout:    15 * time.Second,
		maxSendTimeout:        2 * time.Minute,
		failureReportInterval: 1 * time.Minute,
	}
}

type EmailConfig struct {
	// CompanySenderEmail is the From of every account email. The vault's
	// email_sender.yml, read on every send, can stand in for it and for
	// ReplyToEmail without a restart (aws_email_sender.go).
	CompanySenderEmail string `yaml:"company_sender_email"`
	// ReplyToEmail, when set, is the Reply-To of every account email. Empty
	// means replies go to the sender address, which is a monitored mailbox.
	ReplyToEmail string `yaml:"reply_to_email"`
	// ConfigurationSet names the SES configuration set that publishes send,
	// bounce, and complaint events (EMAIL1.md §5 phase A). Empty until it exists
	// in SES; the per-template message tag is attached only alongside it.
	ConfigurationSet string `yaml:"configuration_set"`
	// SendTimeoutSeconds bounds each SES email and Pinpoint SMS call: the call's
	// context and its session's http client both stop there, and a call that
	// runs out is a failed send. 0 uses the sender settings' defaultSendTimeout;
	// more than their maxSendTimeout, two minutes, is clamped to it.
	SendTimeoutSeconds int `yaml:"send_timeout_seconds"`
}

// The bound on one SES or SMS call.
func (self *EmailConfig) SendTimeout() time.Duration {
	settings := defaultAccountMessageSendSettings()
	if self.SendTimeoutSeconds <= 0 {
		return settings.defaultSendTimeout
	}
	return min(time.Duration(self.SendTimeoutSeconds)*time.Second, settings.maxSendTimeout)
}

var EnvEmailConfig = sync.OnceValue(func() *EmailConfig {
	var email EmailConfig
	server.Config.RequireSimpleResource("email.yml").UnmarshalYaml(&email)
	return &email
})

//go:embed email_templates/*
var emailTemplates embed.FS

type Template interface {
	Name() string
	Funcs(texttemplate.FuncMap)
}

// A template whose email is in a language of its own (a gift's buyer chose it
// on ur.io) names it; every other email is English. The layout's `lang` and
// `dir` follow it, right to left for Arabic.
type LanguageTemplate interface {
	Template
	// a BCP 47 tag, such as "es" or "ar"
	Language() string
}

// A template whose replies go to an address of its own (a gift's buyer, for
// the friend's email) instead of email.yml's reply-to. An empty or invalid
// address keeps the default.
type ReplyToTemplate interface {
	Template
	ReplyTo() string
}

// A file an email carries.
type EmailAttachment struct {
	// a plain file name, shown to the recipient
	Filename    string
	ContentType string
	Data        []byte
}

// A template whose email carries files. Only these emails are sent as raw MIME
// (multipart/mixed); every other email keeps SES's simple send.
type AttachmentTemplate interface {
	Template
	EmailAttachments() []*EmailAttachment
}

// The language a template renders in, and its direction.
func templateLanguage(template Template) (lang string, dir string) {
	lang = "en"
	if languageTemplate, ok := template.(LanguageTemplate); ok {
		if language := languageTemplate.Language(); language != "" {
			lang = language
		}
	}
	dir = "ltr"
	if base, _, _ := strings.Cut(lang, "-"); base == "ar" || base == "fa" || base == "he" || base == "ur" {
		dir = "rtl"
	}
	return
}

// The functions every template has (`Lang`, `Dir`, `UnsubscribeUrl`), then
// the template's own. `UnsubscribeUrl` is the one-click unsubscribe link of an
// email a recipient can stop (account_email_stream.go), and "" in every other
// email, whose layout then shows no unsubscribe line.
func TemplateFuncs(template Template) texttemplate.FuncMap {
	return templateFuncs(template, "")
}

func templateFuncs(template Template, unsubscribeUrl string) texttemplate.FuncMap {
	lang, dir := templateLanguage(template)
	askStarsAndRatings := asksForStarsAndRatings(template, lang)
	funcs := texttemplate.FuncMap{
		"Lang":               func() string { return lang },
		"Dir":                func() string { return dir },
		"UnsubscribeUrl":     func() string { return unsubscribeUrl },
		"AskStarsAndRatings": func() bool { return askStarsAndRatings },
	}
	template.Funcs(funcs)
	return funcs
}

// The payment and product emails whose footer asks the reader to star the
// product builds on GitHub and to rate the app on Google Play and the App
// Store (owner, 2026-12-15): the welcome, the provider notices and earnings,
// and the receipts and confirmations of a payment. Never the sign-in,
// security or code emails, nor an email about a failed payment or an ending
// plan, trial or gift, where the ask would read wrong. The line is English
// only until it has translations, so a localized email (the trial and gift
// mail) shows it only in English.
var starAndRatingAskTemplateNames = map[string]bool{
	"network_welcome":                    true,
	"provider_upgrade_notice":            true,
	"subscription_epoch_earnings":        true,
	"gamma_receipt":                      true,
	"x402_receipt":                       true,
	"subscription_transfer_balance_code": true,
	"subscription_data_applied":          true,
	"trial_converted":                    true,
	giftCardsBuyerTemplateName:           true,
}

// The pages the ask links: the product builds' repository and the app's
// store listings. With the Stripe invoice page, the only links in these
// emails that leave ur.io and ur.xyz.
var starAndRatingAskLinks = []string{
	"https://github.com/urnetwork/build",
	"https://play.google.com/store/apps/details?id=com.bringyour.network",
	"https://apps.apple.com/app/id6741000606?action=write-review",
}

// asksForStarsAndRatings is whether the template's footer carries the ask.
func asksForStarsAndRatings(template Template, lang string) bool {
	base, _, _ := strings.Cut(lang, "-")
	return base == "en" && starAndRatingAskTemplateNames[template.Name()]
}

type BaseTemplate struct {
}

func (self *BaseTemplate) Funcs(funcs texttemplate.FuncMap) {
	funcs["CopyrightYear"] = self.CopyrightYear
}

func (self *BaseTemplate) CopyrightYear() string {
	year, _, _ := server.NowUtc().Date()
	return fmt.Sprintf("%d", year)
}

type AuthPasswordResetTemplate struct {
	ResetCode string
	BaseTemplate
}

func (self *AuthPasswordResetTemplate) Name() string {
	return "auth_password_reset"
}

// func (self *AuthPasswordResetTemplate) Funcs(funcs texttemplate.FuncMap) {
//     self.BaseTemplate.Funcs(funcs)
//     funcs["ResetCodeUrlEncoded"] = self.ResetCodeUrlEncoded
// }

// func (self *AuthPasswordResetTemplate) ResetCodeUrlEncoded() string {
//     return url.QueryEscape(self.ResetCode)
// }

type AuthPasswordSetTemplate struct {
	// when and how the password changed; empty in a notice owed before they
	// were recorded
	model.PasswordSetNotice
	BaseTemplate
}

func (self *AuthPasswordSetTemplate) Name() string {
	return "auth_password_set"
}

type AuthVerifyTemplate struct {
	VerifyCode string
	BaseTemplate
}

func (self *AuthVerifyTemplate) Name() string {
	return "auth_verify"
}

type NetworkWelcomeTemplate struct {
	BaseTemplate
}

func (self *NetworkWelcomeTemplate) Name() string {
	return "network_welcome"
}

// ProviderUpgradeNoticeTemplate is an email-only draft for an admin of a
// network with behaviorally confirmed provider compatibility failures. No
// sender is wired to this template until recipient selection is reviewed.
type ProviderUpgradeNoticeTemplate struct {
	NetworkName string
	BaseTemplate
}

func (self *ProviderUpgradeNoticeTemplate) Name() string {
	return "provider_upgrade_notice"
}

type SubscriptionTransferBalanceCodeTemplate struct {
	Secret           string
	BalanceByteCount model.ByteCount
	BaseTemplate
}

func (self *SubscriptionTransferBalanceCodeTemplate) Name() string {
	return "subscription_transfer_balance_code"
}

func (self *SubscriptionTransferBalanceCodeTemplate) Funcs(funcs texttemplate.FuncMap) {
	self.BaseTemplate.Funcs(funcs)
	funcs["Balance"] = self.Balance
}

func (self *SubscriptionTransferBalanceCodeTemplate) Balance() string {
	return model.ByteCountHumanReadable(self.BalanceByteCount)
}

// SubscriptionDataAppliedTemplate is the buy-data email when the purchase was made
// FOR a named network and the data has already been applied there: no code to
// redeem, just what landed where. The code is included for the customer's records.
type SubscriptionDataAppliedTemplate struct {
	Secret           string
	BalanceByteCount model.ByteCount
	NetworkName      string
	BaseTemplate
}

func (self *SubscriptionDataAppliedTemplate) Name() string {
	return "subscription_data_applied"
}

func (self *SubscriptionDataAppliedTemplate) Funcs(funcs texttemplate.FuncMap) {
	self.BaseTemplate.Funcs(funcs)
	funcs["Balance"] = self.Balance
}

func (self *SubscriptionDataAppliedTemplate) Balance() string {
	return model.ByteCountHumanReadable(self.BalanceByteCount)
}

// X402ReceiptTemplate is the receipt for a purchase an agent paid for inline over
// x402. Sent only when the caller supplied an email -- see x402_controller.go.
type X402ReceiptTemplate struct {
	Description      string
	PriceUsd         float64
	Asset            string
	Network          string
	Transaction      string
	Pro              bool
	BalanceByteCount model.ByteCount
	BaseTemplate
}

func (self *X402ReceiptTemplate) Name() string {
	return "x402_receipt"
}

func (self *X402ReceiptTemplate) Funcs(funcs texttemplate.FuncMap) {
	self.BaseTemplate.Funcs(funcs)
	funcs["Price"] = self.Price
	funcs["Balance"] = self.Balance
}

func (self *X402ReceiptTemplate) Price() string {
	return fmt.Sprintf("$%.2f", self.PriceUsd)
}

// Balance is empty for a Pro-month purchase with no separate data line, so the
// template can omit the row entirely.
func (self *X402ReceiptTemplate) Balance() string {
	if self.BalanceByteCount <= 0 {
		return ""
	}
	return model.ByteCountHumanReadable(self.BalanceByteCount)
}

// The notice that a Google Play subscription ended without renewing
// (PlaySubscriptionRenewalPost): a UR Pro subscription, or a data plan.
type SubscriptionEndedTemplate struct {
	// the subscription was a data plan, a product that credits data only and
	// never Pro. Added after the notice was first sent: a notice written
	// before it reads as UR Pro, as it did then.
	DataOnly bool
	// the network is a Founder (model.HasNetworkFounderInTx), so the plan
	// reads UR Pro (Founder). A notice written before it reads as UR Pro.
	Founder bool `json:",omitempty"`
	BaseTemplate
}

func (self *SubscriptionEndedTemplate) Name() string {
	return "subscription_ended"
}

func (self *SubscriptionEndedTemplate) PlanName() string {
	return emailPlanName(self.Founder)
}

// emailPlanName names the Pro plan in an email: "UR Pro", or "UR Pro
// (Founder)" for a Founder (model/network_founder_model.go).
func emailPlanName(founder bool) string {
	if founder {
		return "UR " + model.PlanLabelProFounder
	}
	return "UR " + model.PlanLabelPro
}

// The notice that a UR Pro renewal billed through Stripe did not go through
// (subscription_stripe_dunning.go): the first when the renewal first fails, the
// final when Stripe's retries are about to run out. It links the invoice's
// Stripe-hosted page, where another card pays it at once, and ur.io's Manage
// Subscription, whose "Update payment method" opens Stripe's billing portal. The
// hosted link is sent only when it is on Stripe's invoice domain
// (stripeHostedInvoiceUrlAllowed); otherwise the email offers the update alone.
// A payment that waits on the customer's bank (3D Secure) asks the customer to
// confirm it instead: the hosted page runs the bank's check, and Manage
// Subscription links the same page when the email cannot.
// A Team's renewal is of the Team's subscription, and its notice, which goes to
// the Team's Owners and Billing admins (QD-1219), names the Team and tells the
// reader to switch to it before updating the payment method, since Manage
// Subscription opens the billing of the network the reader is signed in to
// (QD-1223, named at delivery).
type SubscriptionPaymentFailedTemplate struct {
	// the final notice rather than the first
	Final bool
	// the payment waits on the customer to confirm it with their bank (3D
	// Secure) rather than having been declined. Added after the other fields:
	// a notice written before it reads as declined.
	ActionRequired bool
	// the invoice's Stripe-hosted payment page, or ""
	HostedInvoiceUrl string
	// the amount due in the currency's minor unit, and its ISO code
	AmountDue int64
	Currency  string
	// Stripe's next automatic attempt; nil when it will not retry again
	NextAttemptTime *time.Time
	// the network is a Founder (model.HasNetworkFounderInTx), so the plan
	// reads UR Pro (Founder). A notice written before it reads as UR Pro.
	Founder bool `json:",omitempty"`
	BaseTemplate
	billingMailNetwork
}

func (self *SubscriptionPaymentFailedTemplate) Name() string {
	return "subscription_payment_failed"
}

func (self *SubscriptionPaymentFailedTemplate) PlanName() string {
	return emailPlanName(self.Founder)
}

// The page where the customer updates the payment method: ur.io's Manage
// Subscription, which opens a billing portal session made for the signed-in
// network. A portal session link expires in minutes, so emails never carry one.
func (self *SubscriptionPaymentFailedTemplate) UpdatePaymentUrl() string {
	return StripeUpdatePaymentMethodUrl
}

// The amount due as the templates print it: "$40.00" in US dollars, "40.00 EUR"
// in another currency with cents, and "4000 JPY" in one without.
func (self *SubscriptionPaymentFailedTemplate) Amount() string {
	return stripeFormatAmount(self.AmountDue, self.Currency)
}

// The date of the next automatic attempt in UTC ("October 30, 2026"), or "".
func (self *SubscriptionPaymentFailedTemplate) NextAttemptDate() string {
	if self.NextAttemptTime == nil || self.NextAttemptTime.IsZero() {
		return ""
	}
	return self.NextAttemptTime.UTC().Format("January 2, 2006")
}

// fixme - we can clean this up so all public functions are in the interface
//
// The error of a failed send can carry the recipient's address or number: a
// caller that logs it, or hands it to something that logs it, such as a
// route's error, names the failure by accountMessageSendFailureKind instead
// (I-13).
type MessageSender interface {
	SendAccountMessageTemplate(userAuth string, template Template, sendOpts ...any) error
}

// The kind of a failed account message send, as a log line names it: "timeout"
// for a send that ran out of time (an error that is `context.DeadlineExceeded`),
// else "failed". SES's and Pinpoint's messages can name the recipient, so a
// line about a failed send names this kind and the ids it already has, never
// the error, as the account message outbox's lines do (I-13).
func accountMessageSendFailureKind(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "failed"
}

var messageSenderInstance MessageSender = &AWSMessageSender{}

func GetAWSMessageSender() MessageSender {
	return messageSenderInstance
}

// Used for testing
func SetMessageSender(messageSender MessageSender) {
	messageSenderInstance = messageSender
}

// The channels an account message goes out on, as the send metric labels them.
const (
	accountMessageChannelEmail = "email"
	accountMessageChannelSms   = "sms"
)

// Counts SES and SMS calls by channel and result (sent, timeout, failed).
var accountMessageSendCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "account_message",
		Name:      "sends_total",
		Help:      "SES email and Pinpoint SMS calls for account messages, by channel and result",
	},
	[]string{"channel", "result"},
)

// Registers the send metric with the default registry.
func init() {
	prometheus.MustRegister(accountMessageSendCounter)
}

// The default-level report of failed SES and SMS calls. A client can make the
// server send (a verification code), so a line per failed call would let an
// outage, or a client during one, fill the logs.
var accountMessageSendFailures = newBoundedReport(defaultAccountMessageSendSettings().failureReportInterval)

// Sends account messages through SES (email) and Pinpoint SMS (phone). Every
// AWS call runs under the send timeout: the call's context and its session's
// http client both stop there, so a hung endpoint fails the send instead of
// holding the caller. Each call is counted (urnetwork_account_message_sends_total)
// and failures are reported at most once per interval; a call that ran out of
// time returns an error that is `context.DeadlineExceeded`. A text to a
// blocked country (aws_sms_blocked_country.go) is refused unsent; any other
// passes the send caps (aws_sms_send_cap.go) before its call, and one they
// refuse is not sent. A failed call's error can carry the recipient's address
// or number, which SES's and Pinpoint's messages name, so the sender's own
// lines name the channel, the kind and the SDK's error code alone (I-13).
// The zero value is the production sender. Safe for concurrent use.
type AWSMessageSender struct {
	// zero uses the email config's send timeout
	sendTimeout time.Duration
	// nil reads email.yml (EnvEmailConfig); tests give their own
	emailConfig *EmailConfig
	// empty uses the AWS endpoints; tests point both services at a local server
	endpoint string
	// nil uses the default credential chain
	credentials *credentials.Credentials
	// nil uses the production send caps, kept in Redis; tests that send texts
	// without Redis pass caps of their own
	smsCaps smsSendCaps
	// nil signs unsubscribe links with the key derived from the vault's JWT
	// signing key; tests pass a key of their own
	unsubscribeSigningKey emailUnsubscribeSigningKey
	// nil checks a stream a recipient can stop in the database; tests that
	// send without a database pass a gate of their own
	unsubscribeGate emailUnsubscribeGate
}

// A `MessageSender`: an email address gets the email, a phone number the SMS.
func (self *AWSMessageSender) SendAccountMessageTemplate(userAuth string, template Template, sendOpts ...any) error {

	normalUserAuth, userAuthType := model.NormalUserAuth(userAuth)

	switch userAuthType {
	case model.UserAuthTypeEmail:
		return self.sendEmailTemplate(normalUserAuth, template, sendOpts...)
	case model.UserAuthTypePhone:
		return self.sendSmsTemplate(normalUserAuth, template)
	default:
		return fmt.Errorf("Unknown user auth: %s", userAuthType)
	}
}

// The sender's email config: its own, or email.yml's.
func (self *AWSMessageSender) envEmailConfig() *EmailConfig {
	if self.emailConfig != nil {
		return self.emailConfig
	}
	return EnvEmailConfig()
}

// The bound on one call.
func (self *AWSMessageSender) timeout() time.Duration {
	if 0 < self.sendTimeout {
		return self.sendTimeout
	}
	return self.envEmailConfig().SendTimeout()
}

// A session for one call in the region, whose http client stops at the send
// timeout as a backstop for any request made without the call's context.
func (self *AWSMessageSender) newSession(region string, sendTimeout time.Duration) (*session.Session, error) {
	config := &aws.Config{
		Region: aws.String(region),
		HTTPClient: &http.Client{
			Timeout: sendTimeout,
		},
	}
	if self.endpoint != "" {
		config.Endpoint = aws.String(self.endpoint)
	}
	if self.credentials != nil {
		config.Credentials = self.credentials
	}
	return session.NewSession(config)
}

// Counts and reports the outcome of one call. A call whose context or http
// client ran out of time returns an error that is `context.DeadlineExceeded`.
func accountMessageSendResult(sendCtx context.Context, channel string, sendTimeout time.Duration, err error) error {
	if err == nil {
		accountMessageSendCounter.WithLabelValues(channel, "sent").Inc()
		return nil
	}
	result := "failed"
	timedOut := errors.Is(sendCtx.Err(), context.DeadlineExceeded)
	if !timedOut {
		// the http client's backstop timeout surfaces as a net timeout inside
		// the SDK's error chain
		for cause := err; cause != nil; {
			var netErr net.Error
			if errors.As(cause, &netErr) && netErr.Timeout() {
				timedOut = true
				break
			}
			awsErr, ok := cause.(awserr.Error)
			if !ok {
				break
			}
			cause = awsErr.OrigErr()
		}
	}
	if timedOut {
		result = "timeout"
		err = fmt.Errorf("%s send timed out after %s: %w: %w", channel, sendTimeout, context.DeadlineExceeded, err)
	}
	accountMessageSendCounter.WithLabelValues(channel, result).Inc()
	// each line names the channel, the kind and the SDK's error code only: an
	// SES or Pinpoint message can carry the recipient's address or number, so
	// no line prints the error (I-13)
	code := "?"
	var awsErr awserr.Error
	if errors.As(err, &awsErr) {
		code = awsErr.Code()
	}
	if suppressedCount, ok := accountMessageSendFailures.Allow(time.Now()); ok {
		glog.Infof(
			"[aws]account %s send %s (%s); %d more failed sends since the last report\n",
			channel,
			result,
			code,
			suppressedCount,
		)
	}
	// every failure, where the report above is bounded
	if glog.V(1) {
		glog.Infof("[aws]account %s send %s (%s)\n", channel, result, code)
	}
	return err
}

// Sends an account email with the production sender.
func SendAccountEmailTemplate(emailAddress string, template Template, sendOpts ...any) error {
	return (&AWSMessageSender{}).sendEmailTemplate(emailAddress, template, sendOpts...)
}

// Renders the template and sends it as one email, with the template's own
// reply-to and attachments when it has them. A template with no stream
// (account_email_stream.go) is not sent. An email a recipient can stop is not
// sent once its recipient has stopped its stream, and otherwise only with its
// one-click unsubscribe link: in the List-Unsubscribe header, with
// List-Unsubscribe-Post, and in the footer. If the link cannot be made (no
// network named, no key, no domain), the send fails rather than go without it.
func (self *AWSMessageSender) sendEmailTemplate(emailAddress string, template Template, sendOpts ...any) error {
	stream, err := accountEmailStreamOf(template.Name())
	if err != nil {
		return err
	}
	unsubscribeUrl := ""
	if stream.unsubscribe != "" {
		var networkId *server.Id
		for _, sendOpt := range sendOpts {
			if v, ok := sendOpt.(*sendAccountEmailNetwork); ok && v != nil {
				networkId = &v.networkId
			}
		}
		if networkId == nil || *networkId == (server.Id{}) {
			return fmt.Errorf("account email %s can be unsubscribed from, and its send names no network for the link", template.Name())
		}
		allowed, err := self.unsubscribeAllowed(stream.unsubscribe, *networkId, emailAddress)
		if err != nil {
			return err
		}
		if !allowed {
			// the recipient stopped the stream: nothing is sent, and the
			// caller sees a delivered message. No SES call, so the send metric
			// counts nothing (its results are the SES call's)
			glog.V(1).Infof("[aws]account email %s is not sent: its recipient unsubscribed from %s\n", template.Name(), stream.unsubscribe)
			return nil
		}
		unsubscribeUrl, err = emailUnsubscribeUrl(self.unsubscribeSigningKeyOrDefault(), stream.unsubscribe, *networkId, emailAddress)
		if err != nil {
			return fmt.Errorf("account email %s is not sent without its unsubscribe link: %w", template.Name(), err)
		}
		sendOpts = append(sendOpts, &sendAccountEmailUnsubscribe{url: unsubscribeUrl})
	}
	sendOpts = append(sendOpts, &sendAccountEmailStream{stream: stream})
	subject, bodyHtml, bodyText, err := renderEmailTemplate(template, unsubscribeUrl)
	if err != nil {
		return err
	}
	if replyToTemplate, ok := template.(ReplyToTemplate); ok {
		if replyTo := replyToTemplate.ReplyTo(); replyTo != "" {
			sendOpts = append(sendOpts, &sendAccountEmailReplyTo{replyTo: replyTo})
		}
	}
	if attachmentTemplate, ok := template.(AttachmentTemplate); ok {
		if attachments := attachmentTemplate.EmailAttachments(); 0 < len(attachments) {
			sendOpts = append(sendOpts, &sendAccountEmailAttachments{attachments: attachments})
		}
	}
	return self.sendEmail(emailAddress, template.Name(), subject, bodyHtml, bodyText, sendOpts...)
}

const emailTemplateDir = "email_templates"

// Every email is the shared shell plus one body. `_layout.html` and `_layout.txt`
// carry the header, footer, preheader slot, and dark-mode css; `<name>.html` and
// `<name>.txt` supply the `{{define}}` blocks the layout invokes (title, preheader,
// eyebrow, accent, headline, why, content). Executing the layout renders the whole
// message, so a change to the shell changes every template at once. See EMAIL1.md.
func RenderEmailTemplate(template Template) (subject string, bodyHtml string, bodyText string, returnErr error) {
	return renderEmailTemplate(template, "")
}

// RenderEmailTemplate with the email's one-click unsubscribe link, "" for an
// email a recipient cannot stop.
func renderEmailTemplate(template Template, unsubscribeUrl string) (subject string, bodyHtml string, bodyText string, returnErr error) {
	subject, returnErr = renderEmailSubject(template)
	if returnErr != nil {
		return
	}
	bodyHtml, returnErr = renderEmailHtmlWith(template, unsubscribeUrl)
	if returnErr != nil {
		return
	}
	bodyText, returnErr = renderEmailTextWith(template, unsubscribeUrl)
	return
}

func renderEmailSubject(template Template) (string, error) {
	out, err := renderEmailTextFile(template, "subject", fmt.Sprintf("%s/%s.subject.txt", emailTemplateDir, template.Name()))
	if err != nil {
		return "", err
	}
	// a subject is one header line; a stray newline in the file would otherwise
	// become a header injection or an SES rejection
	subject := strings.TrimSpace(out)
	if subject == "" {
		return "", fmt.Errorf("email template %s: empty subject", template.Name())
	}
	if strings.ContainsAny(subject, "\r\n") {
		return "", fmt.Errorf("email template %s: subject must be a single line", template.Name())
	}
	return subject, nil
}

func renderEmailHtml(template Template) (string, error) {
	return renderEmailHtmlWith(template, "")
}

func renderEmailHtmlWith(template Template, unsubscribeUrl string) (string, error) {
	layoutTemplate, err := htmltemplate.New("_layout.html").
		Funcs(templateFuncs(template, unsubscribeUrl)).
		ParseFS(
			emailTemplates,
			fmt.Sprintf("%s/_layout.html", emailTemplateDir),
			fmt.Sprintf("%s/%s.html", emailTemplateDir, template.Name()),
		)
	if err != nil {
		return "", err
	}
	out := &strings.Builder{}
	if err := layoutTemplate.ExecuteTemplate(out, "_layout.html", template); err != nil {
		return "", err
	}
	return out.String(), nil
}

func renderEmailText(template Template) (string, error) {
	return renderEmailTextWith(template, "")
}

func renderEmailTextWith(template Template, unsubscribeUrl string) (string, error) {
	layoutTemplate, err := texttemplate.New("_layout.txt").
		Funcs(templateFuncs(template, unsubscribeUrl)).
		ParseFS(
			emailTemplates,
			fmt.Sprintf("%s/_layout.txt", emailTemplateDir),
			fmt.Sprintf("%s/%s.txt", emailTemplateDir, template.Name()),
		)
	if err != nil {
		return "", err
	}
	out := &strings.Builder{}
	if err := layoutTemplate.ExecuteTemplate(out, "_layout.txt", template); err != nil {
		return "", err
	}
	return out.String(), nil
}

// renderEmailTextFile renders one standalone text file (a subject or an SMS body)
// with no layout around it.
func renderEmailTextFile(template Template, name string, path string) (string, error) {
	contents, err := emailTemplates.ReadFile(path)
	if err != nil {
		return "", err
	}
	fileTemplate, err := texttemplate.New(name).Funcs(TemplateFuncs(template)).Parse(string(contents))
	if err != nil {
		return "", err
	}
	out := &strings.Builder{}
	if err := fileTemplate.Execute(out, template); err != nil {
		return "", err
	}
	return out.String(), nil
}

// Sends an account SMS with the production sender.
func SendAccountSms(phoneNumber string, template Template) error {
	return (&AWSMessageSender{}).sendSmsTemplate(phoneNumber, template)
}

// The account messages a phone number receives by SMS: account security only.
// AWS SMS Trust & Safety paused the account's sending in May 2026 after the
// welcome email went out as a text (AWS case 177660552500706). Every other
// account message (the welcome, earnings, payout, subscription and purchase
// notices) is email-only, so a phone-number account does not receive it.
var smsTemplateNames = map[string]bool{
	(&AuthVerifyTemplate{}).Name():        true,
	(&AuthPasswordResetTemplate{}).Name(): true,
	(&AuthPasswordSetTemplate{}).Name():   true,
}

// SmsAllowed reports whether a phone-number account receives the template by SMS.
func SmsAllowed(template Template) bool {
	return smsTemplateNames[template.Name()]
}

// Renders the template's SMS body and sends it as one text. A template that is
// not account security is not sent by SMS at all: the call returns nil without
// contacting AWS, the same as a delivered message for its callers.
func (self *AWSMessageSender) sendSmsTemplate(phoneNumber string, template Template) error {
	if !SmsAllowed(template) {
		if glog.V(1) {
			glog.Infof("[aws]account message %s is not sent by sms\n", template.Name())
		}
		return nil
	}
	bodyText, err := RenderSmsTemplate(template)
	if err != nil {
		return err
	}
	return self.sendSms(phoneNumber, template.Name(), bodyText)
}

// RenderSmsTemplate renders `<name>.sms.txt`, the short body a phone account
// receives instead of the email. A template without one (the email-only
// purchase receipts) falls back to its full plain-text email body.
func RenderSmsTemplate(template Template) (string, error) {
	path := fmt.Sprintf("%s/%s.sms.txt", emailTemplateDir, template.Name())
	if _, err := fs.Stat(emailTemplates, path); err == nil {
		out, err := renderEmailTextFile(template, "sms", path)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(out), nil
	}
	return renderEmailText(template)
}

type SendAccountEmailSenderEmail struct {
	SenderEmail string
}

func SenderEmail(senderEmail string) *SendAccountEmailSenderEmail {
	return &SendAccountEmailSenderEmail{
		SenderEmail: senderEmail,
	}
}

// The reply-to of one email, from its template (ReplyToTemplate).
type sendAccountEmailReplyTo struct {
	replyTo string
}

// The files of one email, from its template (AttachmentTemplate).
type sendAccountEmailAttachments struct {
	attachments []*EmailAttachment
}

// The stream of one email (account_email_stream.go), for its Feedback-ID.
type sendAccountEmailStream struct {
	stream accountEmailStream
}

// The one-click unsubscribe link of one email a recipient can stop.
type sendAccountEmailUnsubscribe struct {
	url string
}

// The key unsubscribe links are signed with.
func (self *AWSMessageSender) unsubscribeSigningKeyOrDefault() emailUnsubscribeSigningKey {
	if self.unsubscribeSigningKey != nil {
		return self.unsubscribeSigningKey
	}
	return defaultEmailUnsubscribeSigningKey
}

// Whether the stream may still go to the address, read under the database
// bound. A failed read fails the send: it is never taken as consent.
func (self *AWSMessageSender) unsubscribeAllowed(stream EmailUnsubscribeStream, networkId server.Id, emailAddress string) (bool, error) {
	gate := self.unsubscribeGate
	if gate == nil {
		gate = dbEmailUnsubscribeGate{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), emailUnsubscribeDbTimeout)
	defer cancel()
	return gate.allowed(ctx, stream, networkId, emailAddress)
}

// One SES call, bounded by the send timeout: SendEmail, or SendRawEmail for an
// email that carries files or a one-click unsubscribe link (SendEmail cannot
// add headers). Every call carries the email's stream in the
// ses:feedback-id-a and ses:feedback-id-b tags (account_email_stream.go).
// https://docs.aws.amazon.com/sdk-for-go/api/aws/session/
// https://docs.aws.amazon.com/sdk-for-go/v1/developer-guide/ses-example-send-email.html
// https://docs.aws.amazon.com/ses/latest/APIReference-V2/API_SendEmail.html
// https://docs.aws.amazon.com/ses/latest/APIReference/API_SendRawEmail.html
func (self *AWSMessageSender) sendEmail(emailAddress string, templateName string, subject string, bodyHtml string, bodyText string, sendOpts ...any) error {
	awsRegion := "us-west-1"
	charSet := "UTF-8"

	emailConfig := self.envEmailConfig()
	// note any sender email domain will need to be registed as an identity in SES.
	// The vault's email_sender.yml, read now, can stand in for email.yml's
	// sender and reply-to (aws_email_sender.go).
	senderEmail, replyTo := accountEmailSender(emailConfig)
	templateReplyTo := ""
	var attachments []*EmailAttachment
	var stream *accountEmailStream
	unsubscribeUrl := ""
	for _, sendOpt := range sendOpts {
		switch v := sendOpt.(type) {
		case SendAccountEmailSenderEmail:
			senderEmail = v.SenderEmail
		case *SendAccountEmailSenderEmail:
			senderEmail = v.SenderEmail
		case *sendAccountEmailReplyTo:
			templateReplyTo = v.replyTo
		case *sendAccountEmailAttachments:
			attachments = v.attachments
		case *sendAccountEmailStream:
			stream = &v.stream
		case *sendAccountEmailUnsubscribe:
			unsubscribeUrl = v.url
		}
	}
	if address, ok := emailHeaderAddress(templateReplyTo); ok {
		replyTo = address
	}
	if stream == nil {
		// a direct send (sendEmail without a template) still gets a stream
		templateStream, err := accountEmailStreamOf(templateName)
		if err != nil {
			return err
		}
		stream = &templateStream
	}
	if stream.unsubscribe != "" && unsubscribeUrl == "" {
		// marketing and subscribed mail never goes without its link
		return fmt.Errorf("account email %s is not sent without its unsubscribe link", templateName)
	}

	// SES writes these into its Feedback-ID header, with or without a
	// configuration set
	tags := []*ses.MessageTag{}
	for _, tag := range stream.feedbackIdTags() {
		tags = append(tags, &ses.MessageTag{
			Name:  aws.String(tag[0]),
			Value: aws.String(tag[1]),
		})
	}
	configurationSet := strings.TrimSpace(emailConfig.ConfigurationSet)
	if configurationSet != "" {
		// the configuration set publishes send/bounce/complaint events, and the
		// template tag splits every metric by template (EMAIL1.md §5)
		tags = append(tags, &ses.MessageTag{
			Name:  aws.String("template"),
			Value: aws.String(templateName),
		})
	}

	var rawMessage []byte
	if 0 < len(attachments) || unsubscribeUrl != "" {
		var headers []rawEmailHeader
		if unsubscribeUrl != "" {
			// RFC 8058, in this order; SES's DKIM signature covers both
			headers = append(headers,
				rawEmailHeader{name: "List-Unsubscribe", value: "<" + unsubscribeUrl + ">"},
				rawEmailHeader{name: "List-Unsubscribe-Post", value: "List-Unsubscribe=One-Click"},
			)
		}
		var err error
		rawMessage, err = buildRawEmail(&rawEmail{
			from:        senderEmail,
			to:          emailAddress,
			replyTo:     replyTo,
			subject:     subject,
			bodyText:    bodyText,
			bodyHtml:    bodyHtml,
			attachments: attachments,
			headers:     headers,
			date:        server.NowUtc(),
		})
		if err != nil {
			// a message that cannot be written is not an SES call
			return err
		}
	}

	sendTimeout := self.timeout()
	sendCtx, sendCancel := context.WithTimeout(context.Background(), sendTimeout)
	defer sendCancel()

	awsSession, err := self.newSession(awsRegion, sendTimeout)
	if err != nil {
		return accountMessageSendResult(sendCtx, accountMessageChannelEmail, sendTimeout, err)
	}

	sesService := ses.New(awsSession)

	if rawMessage != nil {
		rawInput := &ses.SendRawEmailInput{
			Source:       aws.String(senderEmail),
			Destinations: []*string{aws.String(emailAddress)},
			RawMessage: &ses.RawMessage{
				Data: rawMessage,
			},
			Tags: tags,
		}
		if configurationSet != "" {
			rawInput.ConfigurationSetName = aws.String(configurationSet)
		}
		// the call and every SDK retry inside it stop at the send timeout
		_, err = sesService.SendRawEmailWithContext(sendCtx, rawInput)
		return accountMessageSendResult(sendCtx, accountMessageChannelEmail, sendTimeout, err)
	}

	input := &ses.SendEmailInput{
		Destination: &ses.Destination{
			CcAddresses: []*string{},
			ToAddresses: []*string{
				aws.String(emailAddress),
			},
		},
		Message: &ses.Message{
			Body: &ses.Body{
				Html: &ses.Content{
					Charset: aws.String(charSet),
					Data:    aws.String(bodyHtml),
				},
				Text: &ses.Content{
					Charset: aws.String(charSet),
					Data:    aws.String(bodyText),
				},
			},
			Subject: &ses.Content{
				Charset: aws.String(charSet),
				Data:    aws.String(subject),
			},
		},
		Source: aws.String(senderEmail),
	}
	if replyTo != "" {
		input.ReplyToAddresses = []*string{aws.String(replyTo)}
	}
	input.Tags = tags
	if configurationSet != "" {
		input.ConfigurationSetName = aws.String(configurationSet)
	}

	// the call and every SDK retry inside it stop at the send timeout
	_, err = sesService.SendEmailWithContext(sendCtx, input)
	return accountMessageSendResult(sendCtx, accountMessageChannelEmail, sendTimeout, err)
}

// One Pinpoint SMS SendTextMessage call, bounded by the send timeout, for a text
// to a country that is not blocked (aws_sms_blocked_country.go) that the send
// caps admit (aws_sms_send_cap.go). A text to a blocked country is refused
// first, spending no cap; a text the caps refuse, a rate limit, is not sent.
// Neither contacts AWS. A text that reaches AWS keeps its cap slot whatever
// the answer, except a refusal as blocked, which gives the slot back.
// https://docs.aws.amazon.com/sdk-for-go/api/service/pinpointsmsvoicev2/
// https://docs.aws.amazon.com/pinpoint/latest/apireference_smsvoicev2/API_SendTextMessage.html
func (self *AWSMessageSender) sendSms(phoneNumber string, templateName string, bodyText string) error {
	awsRegion := "us-east-1"

	sendTimeout := self.timeout()
	sendCtx, sendCancel := context.WithTimeout(context.Background(), sendTimeout)
	defer sendCancel()

	// before the caps, so texts to blocked countries never fill them
	country := smsDestinationCountry(phoneNumber)
	if accountSmsBlockedCountries[country] {
		return refuseListedBlockedCountrySms(templateName, country)
	}

	// the caps count the text before AWS is asked to send it, so a burst of
	// texts stops at the caps whatever numbers it goes to
	slot, err := self.admitSms(sendCtx, phoneNumber, templateName)
	if err != nil {
		return err
	}

	awsSession, err := self.newSession(awsRegion, sendTimeout)
	if err != nil {
		return accountMessageSendResult(sendCtx, accountMessageChannelSms, sendTimeout, err)
	}

	// pinpoint requires +CCXXXXXXX format with no spaces and no dashes
	smsStrip := regexp.MustCompile("[\\-\\s]+")
	strippedPhoneNumber := smsStrip.ReplaceAllString(phoneNumber, "")

	smsService := pinpointsmsvoicev2.New(awsSession)

	input := &pinpointsmsvoicev2.SendTextMessageInput{
		DestinationPhoneNumber: aws.String(strippedPhoneNumber),
		MessageBody:            aws.String(bodyText),
		MessageType:            aws.String(pinpointsmsvoicev2.MessageTypeTransactional),
	}

	// the call and every SDK retry inside it stop at the send timeout
	_, err = smsService.SendTextMessageWithContext(sendCtx, input)
	err = accountMessageSendResult(sendCtx, accountMessageChannelSms, sendTimeout, err)
	if reason := awsSmsBlockedCountryReason(err); reason != "" {
		// a country AWS blocks that the list does not name
		return self.refuseAwsBlockedCountrySms(slot, templateName, country, reason, err)
	}
	return err
}
