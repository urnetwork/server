package controller

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/pinpointsmsvoicev2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
)

// The destination countries account texts are not sent to (owner decisions
// 2026-11-25 and 2026-12-05, after SMS pumping to them), and the countries AWS
// sends no texts to at all (2026-12-19).
//
// The account's AWS End User Messaging protect configuration (the account
// default, which every text the server sends passes) blocks these countries
// for SMS: AWS refuses a text to one of them unsent and unbilled. Before this,
// the text still passed the send caps (aws_sms_send_cap.go) on its way to AWS,
// and spent a slot of the global caps (30 texts an hour, 100 a day) that the
// refusal never gave back. So pumping to blocked countries filled the caps
// with texts that were never sent, and the caps refused real people's codes.
//
// Now a text to a country on the list is refused before the caps: it spends
// no slot and never reaches AWS. The client is told that texts cannot be sent
// to the country and to use another sign-in method
// (model.AuthVerifySendErrorCodeSmsCountryBlocked). Each refusal is counted
// (urnetwork_account_message_sms_blocked_refusals_total, source "list") and
// logged with the destination country, never the number.
//
// The list mirrors the protect configuration's SMS country rules: block or
// allow a country in both. It also names the countries AWS sends no texts to
// at all, which have no rule in the protect configuration: AWS refuses a text
// to one as DESTINATION_COUNTRY_BLOCKED, a validation error, unsent and
// unbilled. The server's AWS principal may send texts but not read the protect
// configuration, so the list is kept here rather than read from AWS. AWS's answers are the check: a text that AWS refuses as sent to a
// blocked country, one the list does not name, gives its cap slot back,
// since it was neither sent nor billed, and is answered as blocked, counted
// with source "aws" and logged with the country. Any "aws" refusal means the
// list misses a country AWS blocks; the Grafana rule
// AccountSmsBlockedCountryDrift (warp grafana/alerting/account-sms-send-cap.yml)
// warns on it. Every other AWS refusal (a throttle, an opted-out number) keeps
// its slot, as a sent text does.

// By ISO 3166-1 region code, as smsDestinationCountry names a text's country.
var accountSmsBlockedCountries = map[string]bool{
	// 2026-11-25, the first wave
	"BJ": true,
	"CF": true,
	"CI": true,
	"DZ": true,
	"MC": true,
	"MG": true,
	"TG": true,
	"TJ": true,
	// 2026-12-05, the second wave
	"AF": true,
	"AO": true,
	"AW": true,
	"HT": true,
	"KM": true,
	"TN": true,
	// 2026-12-05, the second wave's other targets (owner Question 78)
	"MM": true,
	"MZ": true,
	"SN": true,
	"TL": true,
	// 2026-12-19, countries AWS sends no texts to: AWS refused codes to them
	// as DESTINATION_COUNTRY_BLOCKED, the drift
	// AccountSmsBlockedCountryDrift warned on
	"CN": true,
	"IR": true,
}

// What a client is told about a code whose text goes to a blocked country.
const smsBlockedCountryMessage = "Text messages cannot be sent to phone numbers in this country. Please use an email address or another sign-in method instead."

// Where a refusal found the destination country blocked, as the refusal
// metric labels it.
const (
	// the list, before the send caps
	smsBlockedSourceList = "list"
	// AWS's answer, for a country the list does not name
	smsBlockedSourceAws = "aws"
)

// A text to a destination country account texts are not sent to. Waiting does
// not help, so unlike a cap refusal it is not a rate limit and has no wait.
type smsBlockedCountryRefusal struct {
	// the destination country (smsDestinationCountry)
	country string
	// smsBlockedSourceList or smsBlockedSourceAws
	source string
	// AWS's refusal, for source aws
	awsErr error
}

func (self *smsBlockedCountryRefusal) Error() string {
	return "403 " + smsBlockedCountryMessage
}

func (self *smsBlockedCountryRefusal) Unwrap() error {
	return self.awsErr
}

// Counts the account texts refused unsent because their destination country is
// blocked, by where the block was found.
var smsBlockedRefusalCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "account_message",
		Name:      "sms_blocked_refusals_total",
		Help:      "Account texts refused unsent because their destination country is blocked, by source: list (the server's list, before the send caps) or aws (AWS refused a country the list does not name; its cap slot was given back)",
	},
	[]string{"source"},
)

// Registers the refusal metric with every source at zero, so a first refusal
// is an increase.
func init() {
	prometheus.MustRegister(smsBlockedRefusalCounter)
	for _, source := range []string{smsBlockedSourceList, smsBlockedSourceAws} {
		smsBlockedRefusalCounter.WithLabelValues(source)
	}
}

// Refuses a text of the template to a country on the list, before the caps:
// counted, and logged with the country and never the number.
func refuseListedBlockedCountrySms(templateName string, country string) error {
	smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceList).Inc()
	glog.Infof(
		"[aws]account sms %s to %s refused: the destination country is blocked for texts\n",
		templateName,
		country,
	)
	return &smsBlockedCountryRefusal{
		country: country,
		source:  smsBlockedSourceList,
	}
}

// The reason in an AWS refusal of a text to a blocked destination country, or
// "" for any other answer. The protect configuration's block is a conflict;
// the validation reason is a destination country the account cannot send to.
// Neither sends nor bills the text.
func awsSmsBlockedCountryReason(err error) string {
	var conflict *pinpointsmsvoicev2.ConflictException
	if errors.As(err, &conflict) {
		if reason := aws.StringValue(conflict.Reason); reason == pinpointsmsvoicev2.ConflictExceptionReasonDestinationCountryBlockedByProtectConfiguration {
			return reason
		}
	}
	var validation *pinpointsmsvoicev2.ValidationException
	if errors.As(err, &validation) {
		if reason := aws.StringValue(validation.Reason); reason == pinpointsmsvoicev2.ValidationExceptionReasonDestinationCountryBlocked {
			return reason
		}
	}
	return ""
}

// The default-level report of cap slots that could not be given back.
var smsSendCapGiveBackFailures = newBoundedReport(defaultAccountMessageSendSettings().failureReportInterval)

// Answers a text AWS refused as sent to a blocked country that the list does
// not name: its cap slot is given back, within the send timeout, since the
// text was neither sent nor billed, and the refusal is counted and logged with
// the country. A slot that cannot be given back stays spent, as it did before
// slots were given back, and is reported at most once an interval.
func (self *AWSMessageSender) refuseAwsBlockedCountrySms(
	slot smsSendCapSlot,
	templateName string,
	country string,
	reason string,
	awsErr error,
) error {
	if slot != nil {
		giveBackCtx, giveBackCancel := context.WithTimeout(context.Background(), self.timeout())
		defer giveBackCancel()
		if err := slot.giveBack(giveBackCtx); err != nil {
			if suppressedCount, ok := smsSendCapGiveBackFailures.Allow(time.Now()); ok {
				glog.Infof(
					"[aws]account sms %s to %s: the send caps did not get its slot back: %s; %d more since the last report\n",
					templateName,
					country,
					err,
					suppressedCount,
				)
			}
		}
	}
	smsBlockedRefusalCounter.WithLabelValues(smsBlockedSourceAws).Inc()
	glog.Infof(
		"[aws]account sms %s to %s refused by AWS as blocked (%s), a country the server's blocked list does not name; its send cap slot was given back\n",
		templateName,
		country,
		reason,
	)
	return &smsBlockedCountryRefusal{
		country: country,
		source:  smsBlockedSourceAws,
		awsErr:  awsErr,
	}
}

// The verify send result error of a code whose text was refused unsent before
// AWS sent it: a blocked destination country with the message to use another
// sign-in method and no wait, or a cap refusal (smsSendCapVerifySendError).
// Nil for any other send error.
func smsSendRefusalVerifySendError(sendErr error) *AuthVerifySendError {
	var blocked *smsBlockedCountryRefusal
	if errors.As(sendErr, &blocked) {
		return &AuthVerifySendError{
			Code:    model.AuthVerifySendErrorCodeSmsCountryBlocked,
			Message: smsBlockedCountryMessage,
		}
	}
	return smsSendCapVerifySendError(sendErr)
}
