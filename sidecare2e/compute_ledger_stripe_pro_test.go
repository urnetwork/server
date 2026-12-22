//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Pro's own card subscription beside compute's on the Stripe fixture, for the cases where a compute plan replaces it.
package sidecare2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"slices"

	"github.com/urnetwork/server/controller"
)

// Serves the processor's API to Pro's own checkout code beside compute's. That
// code reads an invoice in the version its webhook is pinned to, with the
// subscription and its metadata expanded, so such a read is answered in that
// shape from the same invoice. Every other call goes to the processor as it is.
func (self *computeLedgerStripeFixture) openProStripe() func() {
	t := self.t
	t.Helper()
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(self.route.fake)
	proxy.Transport = self.route.local
	mux.Handle("/", proxy)
	mux.HandleFunc("GET /v1/invoices/{id}", func(writer http.ResponseWriter, request *http.Request) {
		if !slices.Contains(request.URL.Query()["expand[]"], "subscription") {
			proxy.ServeHTTP(writer, request)
			return
		}
		encoded, err := json.Marshal(self.stripe.Invoice(request.PathValue("id")))
		var invoice struct {
			Id         string `json:"id"`
			Status     string `json:"status"`
			AmountPaid int64  `json:"amount_paid"`
			Customer   string `json:"customer"`
			Parent     struct {
				SubscriptionDetails struct {
					Subscription string `json:"subscription"`
				} `json:"subscription_details"`
			} `json:"parent"`
			Lines struct {
				Data []struct {
					Period map[string]int64 `json:"period"`
				} `json:"data"`
			} `json:"lines"`
		}
		if request.Header.Get("Authorization") != "Bearer "+self.stripe.ApiKey() || err != nil || json.Unmarshal(encoded, &invoice) != nil || len(invoice.Lines.Data) == 0 {
			http.Error(writer, "no such invoice", http.StatusNotFound)
			return
		}
		subscriptionId := invoice.Parent.SubscriptionDetails.Subscription
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"id": invoice.Id, "object": "invoice", "status": invoice.Status, "amount_paid": invoice.AmountPaid,
			"customer":     map[string]any{"id": invoice.Customer, "object": "customer"},
			"subscription": map[string]any{"id": subscriptionId, "object": "subscription", "metadata": self.stripe.Subscription(subscriptionId)["metadata"]},
			"lines": map[string]any{"object": "list", "data": []any{map[string]any{
				"type": "subscription", "subscription": subscriptionId, "period": invoice.Lines.Data[0].Period,
			}}},
		})
	})
	origin := httptest.NewServer(mux)
	restore, err := controller.Testing_UseLoopbackStripeOrigin(origin.URL)
	if err != nil {
		origin.Close()
		t.Fatal(err)
	}
	return func() {
		restore()
		origin.Close()
	}
}
