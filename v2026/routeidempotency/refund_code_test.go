package routeidempotency

import (
	"strings"
	"testing"
)

// The routes whose answer may carry a payment's refund code record their
// answers without it, so a day's record of a caller's answers never holds
// the code beside the caller: each code, the invoice's and its embedded
// status's, becomes "" in place, and every other byte is kept. An answer
// without a code, whatever its key order and empty fields, is recorded byte
// for byte, so its repeat is the first answer.
func TestRefundCodeRoutesRecordNoRefundCode(t *testing.T) {
	const code = "REFUND-K7Q4-M2XD-3PLF-Z6WN-5RTB-2HJV-YC4A-QE5G"
	for _, key := range []string{
		"POST /pay/crypto/intent",
		"POST /pay/data/crypto-intent",
		"POST /pay/gift/crypto-intent",
		"POST /pay/crypto/requote",
		"POST /solana/payment-intent",
		"POST /pay/data/solana-intent",
	} {
		policy := byRoute[key].Policy()
		if policy.RecordedBody == nil {
			t.Fatalf("%s records its answers with their refund codes", key)
		}
		answer := `{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"` + code +
			`","status":{"status":"pending","refund_code":"` + code + `"},"order_id":""}` + "\n"
		want := `{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"",` +
			`"status":{"status":"pending","refund_code":""},"order_id":""}` + "\n"
		if recorded := policy.RecordedBody([]byte(answer)); string(recorded) != want {
			t.Fatalf("%s records %s, want %s", key, recorded, want)
		}
	}
	for _, body := range []string{
		// an invoice made without shows_refund_code, in its own key order
		`{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"","status":{"status":"pending"},"plan":""}` + "\n",
		`{"refund_code": "" , "a":1}`,
		`{"intent_id":"synthetic-intent"}`,
		`{"note":"refund_code","list":["REFUND-K7Q4"]}`,
		`not json`,
		``,
	} {
		if recorded := withoutRefundCode([]byte(body)); string(recorded) != body {
			t.Fatalf("an answer without a refund code is recorded as %q, not %q", recorded, body)
		}
	}
	// a code after a space keeps the space
	if recorded := withoutRefundCode([]byte(`{"refund_code" : "` + code + `"}`)); string(recorded) != `{"refund_code" : ""}` {
		t.Fatalf("a spaced code is recorded as %q", recorded)
	}
	// a route whose answer holds no refund code keeps its answers whole
	if byRoute["POST /pay/data/checkout"].Policy().RecordedBody != nil {
		t.Fatal("the data checkout's answers are rewritten")
	}
}

// A number no float64 holds is still JSON, and an answer holding one is
// recorded without its codes: the scan reads each number as its text, so a
// number before the codes (1e400) does not end it with the codes kept, nor do
// those after them (-1e400, an integer of 400 digits). Each code becomes ""
// in place, and every other byte, the numbers as written among them, is kept.
func TestRefundCodeRoutesRecordNoRefundCodeBesideAnyNumber(t *testing.T) {
	const code = "REFUND-K7Q4-M2XD-3PLF-Z6WN-5RTB-2HJV-YC4A-QE5G"
	numbers := `[-1e400,1` + strings.Repeat("0", 400) + `,0.1]`
	answer := `{"intent_id":"synthetic-intent","amount":1e400,"refund_code":"` + code +
		`","status":{"status":"pending","refund_code":"` + code + `","amounts":` + numbers + `},"order_id":""}` + "\n"
	want := `{"intent_id":"synthetic-intent","amount":1e400,"refund_code":"",` +
		`"status":{"status":"pending","refund_code":"","amounts":` + numbers + `},"order_id":""}` + "\n"
	for _, key := range []string{
		"POST /pay/crypto/intent",
		"POST /pay/data/crypto-intent",
		"POST /pay/gift/crypto-intent",
		"POST /pay/crypto/requote",
		"POST /solana/payment-intent",
		"POST /pay/data/solana-intent",
	} {
		policy := byRoute[key].Policy()
		if policy.RecordedBody == nil {
			t.Fatalf("%s records its answers with their refund codes", key)
		}
		if recorded := policy.RecordedBody([]byte(answer)); string(recorded) != want {
			t.Fatalf("%s records %s, want %s", key, recorded, want)
		}
	}
}
