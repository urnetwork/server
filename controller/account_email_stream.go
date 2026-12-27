package controller

// The stream of every account email: what kind of mail it is, how a mailbox
// provider's feedback loop groups it, and whether its recipient can stop it.
//
//   - Transactional mail (sign-in and other codes, password and security
//     notices, receipts, billing and subscription notices, the welcome) is what
//     the account needs, and carries no unsubscribe: a recipient who could stop
//     sign-in codes or security notices would lock themselves out or miss an
//     attack on their account.
//   - Marketing mail (an offer) and subscribed mail (a recurring notice the
//     account did not ask for in the moment, such as the epoch earnings email)
//     always carry RFC 8058 one-click unsubscribe (email_unsubscribe.go): a
//     List-Unsubscribe header with the https link and
//     List-Unsubscribe-Post: List-Unsubscribe=One-Click, which SES's DKIM
//     signature covers, plus the same link in the footer. Such an email is never
//     sent without both: a send whose link cannot be made fails instead.
//
// Every SES email carries its stream in SES's Feedback-ID header, through the
// message tags ses:feedback-id-a (the template) and ses:feedback-id-b (the
// class). SES writes "Feedback-ID: <a>:<b>:<SES account>:AmazonSES", and
// Gmail's feedback loop reports a spam rate per identifier when one stands out.
// The identifiers name the mail only, never a recipient.
//
// Every template must have a stream here (TestEveryEmailTemplateHasAStream): an
// email without one is not sent.

import (
	"fmt"
	"regexp"

	"github.com/urnetwork/server"
)

// The class of an account email, the second Feedback-ID identifier.
type accountEmailClass string

const (
	// codes and notices that protect the account: never unsubscribable
	accountEmailClassSecurity accountEmailClass = "security"
	// receipts and notices about the network's own purchases and plans
	accountEmailClassBilling accountEmailClass = "billing"
	// one-off notices about the account (the welcome, a confirmation, the
	// hosted proxy port 25 warning)
	accountEmailClassNotice accountEmailClass = "notice"
	// the recurring earnings notice: subscribed, so unsubscribable
	accountEmailClassEarnings accountEmailClass = "earnings"
	// an offer: marketing, so unsubscribable
	accountEmailClassMarketing accountEmailClass = "marketing"
)

// The stream a recipient stops with one click. An empty stream is
// transactional mail, which cannot be stopped.
type EmailUnsubscribeStream string

const (
	// marketing: the product updates preference, the same one the settings
	// screen, the sign-up switch and Brevo's unsubscribe set
	EmailUnsubscribeStreamProductUpdates EmailUnsubscribeStream = "product_updates"
	// the epoch earnings email (epoch_earnings_email.go)
	EmailUnsubscribeStreamEpochEarnings EmailUnsubscribeStream = "epoch_earnings"
)

// One account email's stream.
type accountEmailStream struct {
	// the first Feedback-ID identifier: the template's name
	feedbackId string
	class      accountEmailClass
	// "" for transactional mail
	unsubscribe EmailUnsubscribeStream
}

// The stream of each template, by name.
var accountEmailStreams = map[string]accountEmailStream{}

// Registers the templates of one class. A name registered twice panics.
func registerAccountEmailStreams(class accountEmailClass, unsubscribe EmailUnsubscribeStream, templateNames ...string) {
	for _, templateName := range templateNames {
		if _, ok := accountEmailStreams[templateName]; ok {
			panic(fmt.Errorf("account email template %s has two streams", templateName))
		}
		accountEmailStreams[templateName] = accountEmailStream{
			feedbackId:  templateName,
			class:       class,
			unsubscribe: unsubscribe,
		}
	}
}

func init() {
	registerAccountEmailStreams(accountEmailClassSecurity, "",
		(&AuthVerifyTemplate{}).Name(),
		(&AuthPasswordResetTemplate{}).Name(),
		(&AuthPasswordSetTemplate{}).Name(),
		(&AuthEmailChangeCodeTemplate{}).Name(),
		(&WalletDisconnectCodeTemplate{}).Name(),
		(&SecurityApiKeyChangedTemplate{}).Name(),
		(&SecurityAuthKeyChangedTemplate{}).Name(),
		(&SecurityNetworkAuthorityChangedTemplate{}).Name(),
		(&SecurityPayoutWalletChangedTemplate{}).Name(),
		(&SecurityRecoveryCodeUsedTemplate{}).Name(),
		(&SecuritySignInChangedTemplate{}).Name(),
		(&IndexerRestartedTemplate{}).Name(),
	)
	registerAccountEmailStreams(accountEmailClassBilling, "",
		(&SubscriptionTransferBalanceCodeTemplate{}).Name(),
		(&SubscriptionDataAppliedTemplate{}).Name(),
		(&X402ReceiptTemplate{}).Name(),
		(&SubscriptionEndedTemplate{}).Name(),
		(&SubscriptionPaymentFailedTemplate{}).Name(),
		(&GammaReceiptTemplate{}).Name(),
		(&ComputeNoticeTemplate{}).Name(),
		(&StorageGraceWarningTemplate{}).Name(),
		(&StoragePlanEndTemplate{}).Name(),
		(&TeamSeatWaitTemplate{}).Name(),
		(&TeamSeatReadyTemplate{}).Name(),
		(&TeamStoreRenewalTemplate{}).Name(),
		(&TeamPlanEndedTemplate{}).Name(),
		(&GammaChargeSkippedTemplate{}).Name(),
		(&GiftCardsBuyerTemplate{}).Name(),
		(&GiftCardFriendTemplate{}).Name(),
		(&ProEndingTemplate{}).Name(),
		(&TrialEndingTemplate{}).Name(),
		(&TrialConvertedTemplate{}).Name(),
		(&TrialEndedTemplate{}).Name(),
		(&TrialPaymentFailedTemplate{}).Name(),
		(&TrialPriceChangedTemplate{}).Name(),
	)
	registerAccountEmailStreams(accountEmailClassNotice, "",
		(&NetworkWelcomeTemplate{}).Name(),
		(&ProductUpdatesConfirmTemplate{}).Name(),
		(&EmbedRequestTemplate{}).Name(),
		(&ProviderUpgradeNoticeTemplate{}).Name(),
		(&AbuseActionNoticeTemplate{}).Name(),
		(&HostedProxySmtpWarningTemplate{}).Name(),
	)
	registerAccountEmailStreams(accountEmailClassEarnings, EmailUnsubscribeStreamEpochEarnings,
		(&EpochEarningsTemplate{}).Name(),
	)
	registerAccountEmailStreams(accountEmailClassMarketing, EmailUnsubscribeStreamProductUpdates,
		(&GiftEndingTemplate{}).Name(),
	)
}

// The stream of a template. An email whose template has none is not sent.
func accountEmailStreamOf(templateName string) (accountEmailStream, error) {
	stream, ok := accountEmailStreams[templateName]
	if !ok {
		return accountEmailStream{}, fmt.Errorf("account email template %s has no stream (account_email_stream.go)", templateName)
	}
	return stream, nil
}

// What SES accepts in a message tag value.
var sesMessageTagValuePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// The SES message tags that put the stream in the Feedback-ID header.
func (self accountEmailStream) feedbackIdTags() [][2]string {
	return [][2]string{
		{"ses:feedback-id-a", self.feedbackId},
		{"ses:feedback-id-b", string(self.class)},
	}
}

// The network whose admin login an email goes to, for the one-click
// unsubscribe link of a stream a recipient can stop. The epoch earnings
// sender and the account message outbox name it; an unsubscribable email
// without it is not sent.
type sendAccountEmailNetwork struct {
	networkId server.Id
}

// The send option that names the network an email goes to.
func AccountEmailNetwork(networkId server.Id) *sendAccountEmailNetwork {
	return &sendAccountEmailNetwork{networkId: networkId}
}
