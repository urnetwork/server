// Match invoice lines to the configured compute meter before paying for usage.
package controller

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stripe/stripe-go/v85"
	"github.com/urnetwork/server"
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

// A subscription the network used before keeps no item id: its one line at the meter's price is the block's, and a line
// of any other price is none of them.
func TestComputePaygoInvoiceOfAFormerSubscriptionIsReadByItsPrice(t *testing.T) {
	networkId := server.NewId()
	row := &sidecarmodel.ComputePaygoBilling{
		ComputePaygo: sidecarmodel.ComputePaygo{NetworkId: networkId, StripeSub: "sub_former"}, CustomerId: "cus_former", Team: true,
	}
	line := func(price string, item string, quantity string) string {
		return `{"parent":{"subscription_item_details":{"subscription":"sub_former","subscription_item":"` + item + `"}},"quantity":` + quantity +
			`,"period":{"start":10,"end":20},"pricing":{"price_details":{"price":"` + price + `"}}}`
	}
	read := func(lines string) (*sidecarmodel.ComputePaygoInvoice, error) {
		t.Helper()
		invoice := &stripe.Invoice{}
		if err := json.Unmarshal([]byte(`{"id":"in_former","customer":"cus_former","lines":{"data":[`+lines+`]}}`), invoice); err != nil {
			t.Fatal(err)
		}
		return computePaygoInvoiceLine(invoice, row, "price_compute", "invoice.paid")
	}
	got, err := read(line("price_seats", "si_seats", "5") + "," + line("price_compute", "si_blocks", "3"))
	if err != nil || got == nil || got.ItemId != "si_blocks" || got.Blocks != 3 || got.StripeSub != "sub_former" || !got.Team || got.NetworkId != networkId {
		t.Fatalf("the former subscription's blocks: %+v %v", got, err)
	}
	if got, err := read(line("price_seats", "si_seats", "5")); got != nil || err != nil {
		t.Fatalf("an invoice of seats alone: %+v %v", got, err)
	}
}
