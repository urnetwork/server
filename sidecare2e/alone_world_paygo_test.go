//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_paygo_test.go -- pay as you go in the server of the journeys (alone_world_money_test.go): the card company's
// page where a person lets it bill their card, our server's look at the network's balance, and the company's bill. The
// company's fake keeps one person's meter at a time, as one app after the other walks a journey.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
)

// Our server asks for the page: from here on the company knows this person's meter.
func (self *aloneMoney) openPaygo(r *http.Request, form url.Values) {
	customer := form.Get("customer")
	if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions" || form.Get("mode") != "setup" || customer == "" {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.paygoCustomer != customer {
		self.paygoCustomer = customer
		self.stores.Stripe.OpenPaygo(customer, "", 0)
	}
}

// The person gives their card on the page. Nothing is charged there.
func (self *aloneMoney) payPaygo(declined bool) error {
	if declined {
		return errors.New("the bank refuses the card")
	}
	return self.stores.Stripe.CompletePaygo()
}

func (self *aloneMoney) controlPaygo(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// our server looks at the network's balance, as its job does for each network, and answers what became of it
	of("/paygo/look", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := sidecar.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return computeledger.ComputePaygoStep(self.compute.env, ctx, self.compute.ledger, networkId, computeledger.ComputeRegisteredPaygoStripe())
	})
	// the company bills what was added, once it comes to the amount that the person set
	of("/paygo/bill", func(_ context.Context, value func(name string) string) (string, error) {
		self.stateLock.Lock()
		customer := self.paygoCustomer
		self.stateLock.Unlock()
		if customer == "" {
			return "", errors.New("nobody lets the company bill for pay as you go")
		}
		_, _, blocks, added := self.stores.Stripe.PaygoUsage()
		if blocks < 1 || int64(added) < blocks {
			return "", errors.New("what was added doesn't come to the amount that is billed yet")
		}
		// a bill is for whole seconds, and the last credit was added in this one
		time.Sleep(1100 * time.Millisecond)
		return self.happen(false, func() (string, error) {
			bill := "in_journeys_paygo_" + customer
			return bill, self.stores.Stripe.InvoicePaygo(bill, "invoice.paid", blocks)
		})
	})
}
