package routeidempotency

import (
	"strings"
	"testing"
)

// The routes whose answer may carry a payment's refund code record their
// answers without it, so a day's record of a caller's answers never holds
// the code beside the caller; every other field is kept, and an answer
// without a code is recorded as it is.
func TestRefundCodeRoutesRecordNoRefundCode(t *testing.T) {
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
		recorded := policy.RecordedBody([]byte(`{"intent_id":"synthetic-intent","refund_code":"REFUND-K7Q4-M2XD-3PLF-Z6WN-5RTB-2HJV-YC4A-QE5G","status_token":"synthetic-token"}`))
		if strings.Contains(string(recorded), "REFUND-") || strings.Contains(string(recorded), "refund_code") ||
			!strings.Contains(string(recorded), `"intent_id":"synthetic-intent"`) || !strings.Contains(string(recorded), `"status_token":"synthetic-token"`) {
			t.Fatalf("%s records %s", key, recorded)
		}
	}
	for _, body := range []string{`{"intent_id":"synthetic-intent"}`, `not json`, ``} {
		if recorded := withoutRefundCode([]byte(body)); string(recorded) != body {
			t.Fatalf("an answer without a refund code is recorded as %q, not %q", recorded, body)
		}
	}
	// a route whose answer holds no refund code keeps its answers whole
	if byRoute["POST /pay/data/checkout"].Policy().RecordedBody != nil {
		t.Fatal("the data checkout's answers are rewritten")
	}
}
