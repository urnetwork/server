package controller

// What an error from Stripe says in our logs and stores.
//
// stripe-go prints an error as its whole JSON. For a declined card Stripe
// answers the payment method, the payment intent or the setup intent beside the
// code, so the text holds the card's fingerprint, last four digits, expiry and
// the name on it. Nothing of a card is kept on our servers (owner, 2026-12-22):
// not in a log, an answer, a metric or the database.
//
// So the text is cut where the errors come from, not where they are printed:
// every client of stripeClientForToken answers through stripeQuietBackend, and
// what stripe-go logs itself goes through stripeQuietLogger. An error prints its
// status, its type, its codes and the ids of its request and payment
// (PaymentStripeRefusalText), which name it in Stripe's own dashboard, and none
// of Stripe's words: they can quote what the payer gave (owner, 2026-12-26). The
// objects Stripe answered with it are gone before any caller has it. Errors the
// code decides by (errors.As to *stripe.Error) work as before.

import (
	"bytes"
	"errors"
	"regexp"

	"github.com/stripe/stripe-go/v85"
)

// The ids of Stripe's payment methods, cards, sources, tokens and bank accounts,
// which the message of a refused request can name. An id is longer than the
// words of Stripe's codes (card_declined).
var stripePaymentMethodIdPattern = regexp.MustCompile(`\b(pm|card|src|tok|ba)_[A-Za-z0-9]{14,}`)

// The card a search of Stripe's asks for (subscription_stripe_trial_rule.go), as an
// error names it: in the address of the request, or quoted from the query.
var stripeSearchedCardPattern = regexp.MustCompile(`(?i)(fingerprint(?::|%3A|=)(?:\\*"|\\*'|%22|%27)*)[A-Za-z0-9]+`)

// The start of the sample of an answer that stripe-go puts in the error of an
// answer it cannot read.
var stripeBodySamplePattern = regexp.MustCompile(`(?s), body sample: '.*$`)

// stripeQuietText is a text of stripe-go without the ids of payment methods,
// without the card of a search and without the sample of an answer.
func stripeQuietText(text string) string {
	text = stripeBodySamplePattern.ReplaceAllString(text, ")")
	text = stripeSearchedCardPattern.ReplaceAllString(text, "${1}...")
	return stripePaymentMethodIdPattern.ReplaceAllString(text, "${1}_...")
}

// stripeQuietApiError is a new error with what the code may decide by of
// stripeErr: its status, type, codes and request id. An error that is not about
// a card also keeps the message and the parameter, which say what is wrong with
// the request; neither is in the text that stripeQuietError gives it.
func stripeQuietApiError(stripeErr *stripe.Error) *stripe.Error {
	quiet := &stripe.Error{
		Code:           stripeErr.Code,
		DeclineCode:    stripeErr.DeclineCode,
		HTTPStatusCode: stripeErr.HTTPStatusCode,
		RequestID:      stripeErr.RequestID,
		Type:           stripeErr.Type,
	}
	if stripeErr.Type != stripe.ErrorTypeCard {
		quiet.Msg = stripeQuietText(stripeErr.Msg)
		quiet.Param = stripeErr.Param
	}
	return quiet
}

// stripeQuietTextError is an error of stripe-go with its text made quiet: a
// refusal of Stripe's, or an error that none caused (a lost connection, an answer
// that cannot be read). It unwraps to the refusal's quiet error or to that error,
// so a caller still tells a deadline from a refusal.
type stripeQuietTextError struct {
	text string
	err  error
}

func (self *stripeQuietTextError) Error() string {
	return self.text
}

func (self *stripeQuietTextError) Unwrap() error {
	return self.err
}

// stripeQuietError is err, from stripe-go, with nothing of a payer or a card in
// its text. nil for nil.
func stripeQuietError(err error) error {
	if err == nil {
		return nil
	}
	var stripeErr *stripe.Error
	if errors.As(err, &stripeErr) {
		return &stripeQuietTextError{text: PaymentStripeRefusalText(stripeErr), err: stripeQuietApiError(stripeErr)}
	}
	text := err.Error()
	if quietText := stripeQuietText(text); quietText != text {
		return &stripeQuietTextError{text: quietText, err: err}
	}
	return err
}

// stripeQuietBackend answers what its backend answers, with quiet errors. It
// has every way a stripe-go client calls Stripe. Safe for concurrent use, as its
// backend is.
type stripeQuietBackend struct {
	backend stripe.Backend
}

func (self *stripeQuietBackend) Call(method, path, key string, params stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	return stripeQuietError(self.backend.Call(method, path, key, params, v))
}

func (self *stripeQuietBackend) CallStreaming(method, path, key string, params stripe.ParamsContainer, v stripe.StreamingLastResponseSetter) error {
	return stripeQuietError(self.backend.CallStreaming(method, path, key, params, v))
}

func (self *stripeQuietBackend) CallRaw(method, path, key string, body []byte, params *stripe.Params, v stripe.LastResponseSetter) error {
	return stripeQuietError(self.backend.CallRaw(method, path, key, body, params, v))
}

func (self *stripeQuietBackend) CallMultipart(method, path, key, boundary string, body *bytes.Buffer, params *stripe.Params, v stripe.LastResponseSetter) error {
	return stripeQuietError(self.backend.CallMultipart(method, path, key, boundary, body, params, v))
}

func (self *stripeQuietBackend) SetMaxNetworkRetries(maxNetworkRetries int64) {
	self.backend.SetMaxNetworkRetries(maxNetworkRetries)
}

// stripeQuietBackends are the backends stripe-go shares across the process,
// each with quiet errors.
func stripeQuietBackends() *stripe.Backends {
	quiet := func(backendType stripe.SupportedBackend) stripe.Backend {
		return &stripeQuietBackend{
			backend: &stripe.UsageBackend{B: stripe.GetBackend(backendType), Usage: []string{"stripe_client"}},
		}
	}
	return &stripe.Backends{
		API:         quiet(stripe.APIBackend),
		Connect:     quiet(stripe.ConnectBackend),
		Uploads:     quiet(stripe.UploadsBackend),
		MeterEvents: quiet(stripe.MeterEventsBackend),
	}
}

// stripeQuietLogger prints what stripe-go logs, with quiet errors: it logs each
// refused request before its caller has the error.
type stripeQuietLogger struct {
	logger stripe.LeveledLoggerInterface
}

func (self *stripeQuietLogger) Debugf(format string, v ...any) {
	self.logger.Debugf(format, stripeQuietLogValues(v)...)
}

func (self *stripeQuietLogger) Errorf(format string, v ...any) {
	self.logger.Errorf(format, stripeQuietLogValues(v)...)
}

func (self *stripeQuietLogger) Infof(format string, v ...any) {
	self.logger.Infof(format, stripeQuietLogValues(v)...)
}

func (self *stripeQuietLogger) Warnf(format string, v ...any) {
	self.logger.Warnf(format, stripeQuietLogValues(v)...)
}

// The values of a log line of stripe-go, the errors and texts among them quiet.
func stripeQuietLogValues(values []any) []any {
	quiet := make([]any, 0, len(values))
	for _, value := range values {
		switch value := value.(type) {
		case error:
			quiet = append(quiet, stripeQuietError(value))
		case string:
			quiet = append(quiet, stripeQuietText(value))
		default:
			quiet = append(quiet, value)
		}
	}
	return quiet
}

// The backends stripe-go makes take their logger from here, so it is set before
// the first call.
func init() {
	stripe.DefaultLeveledLogger = &stripeQuietLogger{logger: stripe.DefaultLeveledLogger}
}
