package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Each company's refusal in its own form, holding a synthetic payer's name, email, address and card. The error a caller
// logs and stores names the codes and the ids, and nothing else of the answer, which the caller still reads whole.
func TestHttpStatusErrorPrintsTheKindOfARefusalAndNothingOfThePayer(t *testing.T) {
	for _, c := range []struct {
		company string
		header  string
		status  int
		body    string
		want    string
	}{
		{
			company: "Stripe", header: "Request-Id", status: 402,
			body: `{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline","message":"the card of Marker Payer, marker@customer.example",
				"charge":"ch_refused","payment_intent":{"id":"pi_refused","receipt_email":"marker@customer.example"},
				"payment_method":{"id":"pm_refused","billing_details":{"name":"Marker Payer","address":{"line1":"1 Marker Street"}},"card":{"last4":"4343"}}}}`,
			want: "Bad status: 402 Payment Required card_error card_declined generic_decline req_refused ch_refused pi_refused",
		},
		{
			company: "the App Store", status: 400,
			body: `{"errorCode":4000006,"errorMessage":"Marker Payer has no such transaction."}`,
			want: "Bad status: 400 Bad Request 4000006",
		},
		{
			company: "App Store Connect", status: 409,
			body: `{"errors":[{"id":"9d1f-refused","status":"409","code":"ENTITY_ERROR.ATTRIBUTE.INVALID","title":"Marker Payer","detail":"marker@customer.example"}]}`,
			want: "Bad status: 409 Conflict ENTITY_ERROR.ATTRIBUTE.INVALID 409 9d1f-refused",
		},
		{
			company: "Google Play", status: 400,
			body: `{"error":{"code":400,"message":"Marker Payer","errors":[{"message":"Marker Payer","domain":"androidpublisher","reason":"invalid"}],"status":"INVALID_ARGUMENT"}}`,
			want: "Bad status: 400 Bad Request 400 INVALID_ARGUMENT invalid",
		},
		{
			company: "Google's tokens", status: 400,
			body: `{"error":"invalid_grant","error_description":"Marker Payer"}`,
			want: "Bad status: 400 Bad Request invalid_grant",
		},
		{
			company: "Circle", header: "X-Request-Id", status: 400,
			body: `{"code":155101,"message":"Marker Payer"}`,
			want: "Bad status: 400 Bad Request 155101 req_refused",
		},
		{
			company: "Coinbase", status: 401,
			body: `{"errors":[{"id":"authentication_error","message":"Marker Payer"}]}`,
			want: "Bad status: 401 Unauthorized authentication_error",
		},
		{
			company: "an rpc provider", status: 400,
			body: `{"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"Marker Payer"}}`,
			want: "Bad status: 400 Bad Request -32602",
		},
		// a code is one word: a company that wrote a person into one is not repeated
		{company: "free text for a code", status: 400, body: `{"error":"Marker Payer","code":"marker@customer.example","reason":"1 Marker Street"}`, want: "Bad status: 400 Bad Request"},
		{company: "no answer of its API's", status: 502, body: `<html>Marker Payer</html>`, want: "Bad status: 502 Bad Gateway"},
		{company: "an answer cut short", header: "Request-Id", status: 402, body: `{"error":{"type":"card_error","message":"Marker Pay`, want: "Bad status: 402 Payment Required req_refused"},
		{company: "nothing", status: 500, want: "Bad status: 500 Internal Server Error"},
	} {
		company := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.header != "" {
				w.Header().Set(c.header, "req_refused")
			}
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		_, err := HttpGetRequireStatusOk(t.Context(), company.URL, NoCustomHeaders, ResponseJsonObject[map[string]any])
		company.Close()
		var status *HttpStatusError
		if !errors.As(err, &status) || status.StatusCode != c.status || status.ResponseBody != c.body {
			t.Fatalf("%s: the whole answer is not found in the error: %v", c.company, err)
		}
		if err.Error() != c.want {
			t.Errorf("%s: %q, want %q", c.company, err, c.want)
		}
		for _, mark := range []string{"arker", "customer.example", "4343"} {
			if strings.Contains(err.Error(), mark) {
				t.Errorf("%s: the error names the payer: %s", c.company, err)
			}
		}
	}
}
