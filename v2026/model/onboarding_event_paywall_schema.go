package model

import (
	"fmt"
	"regexp"
	"strings"
)

// The paywall impression and the purchase attempt's ids in the closed client
// event schema (onboarding_event_schema.go).
//
// paywall.shown is one event per presentation of a surface that sells Pro, on
// every platform, with where it was opened from (entry_point) and, for a Pro
// feature gate, which feature (feature). offer.screen.shown fires only while a
// welcome offer is on a surface, so the other paywalls were invisible.
//
// The purchase events carry the attempt's purchase_id, made by the sdk
// (sdk/purchase_attempt.go), on purchase.started and the one terminal event
// of the attempt, and the terminal event carries store_ref, the store's own
// id of the record, chosen so it joins the ledgers:
//
//   - apple: the StoreKit transaction id (subscription_renewal.transaction_id,
//     apple_subscription_transaction.transaction_id);
//   - play: the sha-256 of the purchase token, 64 lowercase hex
//     (subscription_renewal.purchase_token and
//     play_purchase_binding.purchase_token, hashed in the join): the token
//     itself is never stored in an event;
//   - stripe: a subscription (sub_), checkout session (cs_) or invoice (in_)
//     id. Anything holding "_secret" is refused: a client secret is a
//     credential, and the id is the part before it;
//   - the coins: none. The link between a crypto payment and its account is
//     kept 30 days (the privacy policy) and an event 400, so a crypto
//     purchase with a store_ref is refused.
//
// Both props are optional, so the apps that send neither keep working.

const EventPaywallShown = "paywall.shown"

// The entry points (paywall.shown entry_point), the same on every platform
// (the sdk's PaywallEntryPoint*).
var EventPaywallEntryPoints = []string{
	"onboarding_plan",
	"onboarding_offer",
	"get_pro",
	"out_of_data",
	"feature_gate",
	"payment_failed",
	"email_link",
	"other",
}

// The Pro features a feature gate names (paywall.shown feature; the sdk's
// PaywallFeature*).
var EventPaywallFeatures = []string{
	"client_limit",
	"proxy_protocol",
	"unique_exit",
}

// The entry point that may name a feature.
const eventPaywallFeatureGate = "feature_gate"

// a purchase attempt's id: "p_" and 16 lowercase hex digits
var eventPurchaseIdPattern = regexp.MustCompile(`^p_[0-9a-f]{16}$`)

// The bounds of a store_ref: the longest is a Stripe id, at most 255
// characters.
const eventStoreRefMaxLen = 255

// What a store_ref of each store looks like. A store missing here may carry
// none.
var eventStoreRefPatterns = map[string]*regexp.Regexp{
	// an unsigned 64-bit StoreKit transaction id
	OnboardingStoreApple: regexp.MustCompile(`^[0-9]{1,20}$`),
	// the sha-256 of a Play purchase token
	OnboardingStorePlay: regexp.MustCompile(`^[0-9a-f]{64}$`),
	// a Stripe subscription, checkout session or invoice id
	OnboardingStoreStripe: regexp.MustCompile(`^(sub|cs|in)_[A-Za-z0-9_]+$`),
}

func paywallShownProps() map[string]*EventPropSpec {
	return map[string]*EventPropSpec{
		"entry_point": propEnum(true, EventPaywallEntryPoints...),
		"feature":     propEnum(false, EventPaywallFeatures...),
		// the welcome offer is on the surface
		"offer": propBool(false),
	}
}

// A feature belongs to a feature gate.
func checkPaywallShownProps(props map[string]any) error {
	if _, ok := props["feature"]; ok && props["entry_point"] != eventPaywallFeatureGate {
		return fmt.Errorf("prop \"feature\" goes with entry_point %s only", eventPaywallFeatureGate)
	}
	return nil
}

func propPurchaseId() *EventPropSpec {
	return &EventPropSpec{Kind: EventPropToken, MaxLen: len("p_") + 16, Pattern: eventPurchaseIdPattern}
}

func propStoreRef() *EventPropSpec {
	return &EventPropSpec{Kind: EventPropToken, MaxLen: eventStoreRefMaxLen}
}

// A store_ref is the shape its store's records have, never a client secret,
// and never a coin's.
func checkPurchaseProps(props map[string]any) error {
	storeRefValue, ok := props["store_ref"]
	if !ok {
		return nil
	}
	storeRef, _ := storeRefValue.(string)
	if strings.Contains(storeRef, "_secret") {
		return fmt.Errorf("prop \"store_ref\" must not hold a client secret")
	}
	store, _ := props["store"].(string)
	pattern, ok := eventStoreRefPatterns[store]
	if !ok {
		return fmt.Errorf("prop \"store_ref\" is not sent for store %s", store)
	}
	if !pattern.MatchString(storeRef) {
		return fmt.Errorf("prop \"store_ref\" is not a record id of store %s", store)
	}
	return nil
}
