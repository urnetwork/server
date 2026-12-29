package controller

// Stripe's refusals as every payment path may log, store and answer them. Stripe's own error prints whole, and one of a
// payment holds the payer's name, email, address and card; stripe-go also logs each refusal itself. So each call goes
// through a paymentStripeBackend, whose errors print the refusal's kind and ids alone, and which logs nothing. This file's
// init puts one behind every package function of stripe-go in this process. The payment calls made without stripe-go fail
// with a server.HttpStatusError, which prints the same.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server"
)

// Makes every Stripe call of this process answer refusals that hold nothing of the payer.
func init() {
	stripe.DefaultLeveledLogger = &stripe.LeveledLogger{Level: stripe.LevelNull}
	for _, backendType := range []stripe.SupportedBackend{stripe.APIBackend, stripe.ConnectBackend, stripe.UploadsBackend, stripe.MeterEventsBackend} {
		stripe.SetBackend(backendType, newPaymentStripeBackend(stripe.GetBackend(backendType)))
	}
}

// Stripe's refusal of a payment call: it prints its kind and its ids, by which Stripe's dashboard shows the rest. What it
// wraps is Stripe's whole error, for the code that reads it.
type paymentStripeRefusal struct{ refusal *stripe.Error }

// The kind and the ids of the refusal.
func (self *paymentStripeRefusal) Error() string { return PaymentStripeRefusalText(self.refusal) }

// Stripe's own error.
func (self *paymentStripeRefusal) Unwrap() error { return self.refusal }

// The kind of Stripe's refusal, its type, code and decline code, and the ids of its request, charge and payment.
func PaymentStripeRefusalText(refusal *stripe.Error) string {
	words := []string{
		strconv.Itoa(refusal.HTTPStatusCode), string(refusal.Type), string(refusal.Code), string(refusal.DeclineCode),
		refusal.RequestID, refusal.ChargeID,
	}
	if refusal.PaymentIntent != nil {
		words = append(words, refusal.PaymentIntent.ID)
	}
	if refusal.SetupIntent != nil {
		words = append(words, refusal.SetupIntent.ID)
	}
	return "stripe " + server.PaymentRefusalText(words...)
}

// err with Stripe's own error in it held to what a log may say of it.
func paymentStripeError(err error) error {
	var refusal *stripe.Error
	if errors.As(err, &refusal) {
		return &paymentStripeRefusal{refusal: refusal}
	}
	return err
}

// A call that failed otherwise: mostly by an answer that does not read as Stripe's. stripe-go quotes such an answer in its
// error, and it can be a payment's, so its text is left out.
var errPaymentStripeUnreadable = errors.New("stripe answered nothing that reads")

// A backend whose errors hold nothing of a payer once they are printed.
type paymentStripeBackend struct{ stripe.Backend }

// backend, its errors held to what a log may say, and without a log of its own.
func newPaymentStripeBackend(backend stripe.Backend) stripe.Backend {
	switch shared := backend.(type) {
	case *paymentStripeBackend:
		return shared
	case *stripe.BackendImplementation:
		// stripe-go logs each refusal whole: the caller logs what may be said
		silent := *shared
		silent.LeveledLogger = &stripe.LeveledLogger{Level: stripe.LevelNull}
		backend = &silent
	}
	return &paymentStripeBackend{Backend: backend}
}

// The error of one call as its caller gets it. A failure on the way to Stripe holds no answer, and stays as it is.
func (self *paymentStripeBackend) callError(method string, path string, err error) error {
	var networkErr net.Error
	if err == nil || errors.As(err, &networkErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if refusal := paymentStripeError(err); refusal != err {
		return refusal
	}
	return fmt.Errorf("%s %s: %w", method, path, errPaymentStripeUnreadable)
}

// stripe.Backend's call, its error held to what a log may say.
func (self *paymentStripeBackend) Call(method, path, key string, params stripe.ParamsContainer, v stripe.LastResponseSetter) error {
	return self.callError(method, path, self.Backend.Call(method, path, key, params, v))
}

// stripe.Backend's streaming call, its error held to what a log may say.
func (self *paymentStripeBackend) CallStreaming(method, path, key string, params stripe.ParamsContainer, v stripe.StreamingLastResponseSetter) error {
	return self.callError(method, path, self.Backend.CallStreaming(method, path, key, params, v))
}

// stripe.Backend's raw call, its error held to what a log may say.
func (self *paymentStripeBackend) CallRaw(method, path, key string, body []byte, params *stripe.Params, v stripe.LastResponseSetter) error {
	return self.callError(method, path, self.Backend.CallRaw(method, path, key, body, params, v))
}

// stripe.Backend's multipart call, its error held to what a log may say.
func (self *paymentStripeBackend) CallMultipart(method, path, key, boundary string, body *bytes.Buffer, params *stripe.Params, v stripe.LastResponseSetter) error {
	return self.callError(method, path, self.Backend.CallMultipart(method, path, key, boundary, body, params, v))
}
