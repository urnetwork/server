// Match invoice lines to the configured compute meter before paying for usage.
package controller

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stripe/stripe-go/v85"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Accept both price representations and reject a missing or unrelated price.
func TestComputePaygoInvoiceChecksTheMeterPrice(t *testing.T) {
	row := &sidecarmodel.ComputePaygoBilling{CustomerId: "cus_team", ItemId: "si_compute", StripeSub: "sub_team"}
	for _, test := range []struct {
		price string
		paid  bool
	}{
		{`"price_compute"`, true},
		{`{"id":"price_compute"}`, true},
		{`"price_storage"`, false},
		{`null`, false},
	} {
		body := `{"id":"in_plan","customer":"cus_team","lines":{"data":[{"parent":{"subscription_item_details":{"subscription":"sub_team","subscription_item":"si_compute"}},"quantity":2,"period":{"start":10,"end":20},"pricing":{"price_details":{"price":` + test.price + `}}}]}}`
		invoice := &stripe.Invoice{}
		if err := json.Unmarshal([]byte(body), invoice); err != nil {
			t.Fatal(err)
		}
		got, err := computePaygoInvoiceLine(invoice, row, "price_compute", "invoice.paid")
		if test.paid {
			if err != nil || got == nil || !got.Paid || got.Blocks != 2 {
				t.Fatalf("price %s should pay two compute blocks, got %v, %v", test.price, got, err)
			}
		} else if got != nil || !errors.Is(err, sidecarmodel.ErrComputePaygoInvoice) {
			t.Fatalf("price %s should fail invoice validation, got %v, %v", test.price, got, err)
		}
	}
}
