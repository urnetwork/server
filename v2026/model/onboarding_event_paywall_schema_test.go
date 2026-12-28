package model

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// paywall.shown is the impression of every surface that sells Pro, with where
// it was opened from. The schema refused the name, so no app could send one,
// and outside the welcome offer every paywall view was invisible.
func TestValidateClientEventAcceptsThePaywallImpression(t *testing.T) {
	entryPoints := []string{
		"onboarding_plan",
		"onboarding_offer",
		"get_pro",
		"out_of_data",
		"feature_gate",
		"payment_failed",
		"email_link",
		"other",
	}
	for _, entryPoint := range entryPoints {
		props, err := ValidateClientEvent("paywall.shown", map[string]any{"entry_point": entryPoint, "offer": true})
		if err != nil {
			t.Errorf("entry point %s: refused: %v", entryPoint, err)
			continue
		}
		connect.AssertEqual(t, entryPoint, props["entry_point"])
		connect.AssertEqual(t, true, props["offer"])
	}
	for _, feature := range []string{"client_limit", "proxy_protocol", "unique_exit"} {
		props, err := ValidateClientEvent("paywall.shown", map[string]any{"entry_point": "feature_gate", "feature": feature, "offer": false})
		if err != nil {
			t.Errorf("feature %s: refused: %v", feature, err)
			continue
		}
		connect.AssertEqual(t, feature, props["feature"])
	}
	// offer is optional
	_, err := ValidateClientEvent("paywall.shown", map[string]any{"entry_point": "email_link"})
	connect.AssertEqual(t, nil, err)

	refused := func(props map[string]any, fragment string) {
		t.Helper()
		_, err := ValidateClientEvent("paywall.shown", props)
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Errorf("%v: expected a refusal with %q, got %v", props, fragment, err)
		}
	}
	refused(map[string]any{"offer": true}, "missing prop \"entry_point\"")
	refused(map[string]any{"entry_point": "popup"}, "one of")
	refused(map[string]any{"entry_point": "feature_gate", "feature": "teleport"}, "one of")
	refused(map[string]any{"entry_point": "get_pro", "feature": "client_limit"}, "feature_gate only")
	refused(map[string]any{"entry_point": "get_pro", "offer": "yes"}, "boolean")
	refused(map[string]any{"entry_point": "get_pro", "surface": "account"}, "unknown prop")
}

// A purchase event carries its attempt's purchase_id, and a terminal one the
// store's id of the record (store_ref), so a start is matched to its outcome
// and the outcome to the ledger. The schema refused both props, and the server
// refuses a whole event for one unknown prop.
func TestValidateClientEventAcceptsThePurchaseAttemptIds(t *testing.T) {
	const purchaseId = "p_0123456789abcdef"
	accepted := []struct {
		name  string
		props map[string]any
	}{
		{name: "purchase.started", props: map[string]any{"store": "play", "plan": "yearly", "trial": true, "purchase_id": purchaseId}},
		{name: "purchase.cancelled", props: map[string]any{"store": "play", "purchase_id": purchaseId}},
		{name: "purchase.completed", props: map[string]any{"store": "apple", "purchase_id": purchaseId, "store_ref": "2000000123456789"}},
		{name: "purchase.completed", props: map[string]any{"store": "play", "purchase_id": purchaseId, "store_ref": "84cb4ae7106b1c68dfe58cbd208624ae13eae32e729175ba55c5a9b5d9f7efc1"}},
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "purchase_id": purchaseId, "store_ref": "sub_1Q2w3E4r5T6y7U8i"}},
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "purchase_id": purchaseId, "store_ref": "cs_test_" + strings.Repeat("a1B2", 15)}},
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "purchase_id": purchaseId, "store_ref": "in_1Q2w3E4r5T6y7U8i"}},
		{name: "purchase.completed", props: map[string]any{"store": "zcash", "purchase_id": purchaseId}},
		{name: "purchase.failed", props: map[string]any{"store": "stripe", "purchase_id": purchaseId, "store_ref": "sub_1Q2w3E4r5T6y7U8i", "error_class": "incorrect_cvc"}},
		{name: "purchase.failed", props: map[string]any{"store": "play", "purchase_id": purchaseId, "error_class": "abandoned"}},
		// a client that sends neither keeps working
		{name: "purchase.completed", props: map[string]any{"store": "apple", "plan": "monthly", "trial": false}},
	}
	for _, c := range accepted {
		props, err := ValidateClientEvent(c.name, c.props)
		if err != nil {
			t.Errorf("%s %v: refused: %v", c.name, c.props, err)
			continue
		}
		for key, value := range c.props {
			connect.AssertEqual(t, value, props[key])
		}
	}

	refused := []struct {
		name     string
		props    map[string]any
		fragment string
	}{
		{name: "purchase.started", props: map[string]any{"store": "play", "purchase_id": "p_0123456789ABCDEF"}, fragment: "must match"},
		{name: "purchase.started", props: map[string]any{"store": "play", "purchase_id": "p_0123"}, fragment: "must match"},
		{name: "purchase.started", props: map[string]any{"store": "play", "purchase_id": "0123456789abcdef01"}, fragment: "must match"},
		// a store reference is a terminal event's
		{name: "purchase.started", props: map[string]any{"store": "stripe", "store_ref": "sub_1Q2w3E4r5T6y7U8i"}, fragment: "unknown prop"},
		{name: "purchase.cancelled", props: map[string]any{"store": "stripe", "store_ref": "sub_1Q2w3E4r5T6y7U8i"}, fragment: "unknown prop"},
		// never a client secret
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "store_ref": "cs_test_a1B2c3D4_secret_q9W8e7R6"}, fragment: "client secret"},
		{name: "purchase.failed", props: map[string]any{"store": "stripe", "store_ref": "pi_3Q2w3E4r5T6y7U8i_secret_q9W8e7R6"}, fragment: "client secret"},
		// never a coin's
		{name: "purchase.completed", props: map[string]any{"store": "solana", "store_ref": "sub_1Q2w3E4r5T6y7U8i"}, fragment: "not sent for store solana"},
		// the shape of the store's records
		{name: "purchase.completed", props: map[string]any{"store": "apple", "store_ref": "1000000.5"}, fragment: "not a record id of store apple"},
		{name: "purchase.completed", props: map[string]any{"store": "play", "store_ref": "synthetic.play.token-AO-J1Ozexample0001"}, fragment: "not a record id of store play"},
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "store_ref": "pi_3Q2w3E4r5T6y7U8i"}, fragment: "not a record id of store stripe"},
		{name: "purchase.completed", props: map[string]any{"store": "stripe", "store_ref": "sub_" + strings.Repeat("x", 252)}, fragment: "token of at most 255"},
	}
	for _, c := range refused {
		_, err := ValidateClientEvent(c.name, c.props)
		if err == nil || !strings.Contains(err.Error(), c.fragment) {
			t.Errorf("%s %v: expected a refusal with %q, got %v", c.name, c.props, c.fragment, err)
		}
	}
}
