package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// The ingest path (POST /client/events, normalizeClientEvent) stores a paywall
// impression and a purchase outcome carrying its attempt's ids. Both were
// refused: the name was unknown, and an unknown prop refuses the whole event.
func TestNormalizeClientEventStoresThePaywallImpressionAndThePurchaseAttempt(t *testing.T) {
	now := time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC)
	at := now.Add(-time.Minute)

	event, err := normalizeClientEvent(&ClientEvent{
		Name:       "paywall.shown",
		At:         &at,
		Platform:   "ios",
		AppVersion: "2026.11.30-1",
		Locale:     "en-US",
		Session:    "s_0123456789abcdef",
		Props:      map[string]any{"entry_point": "out_of_data", "offer": false},
	}, now)
	if err != nil {
		t.Fatalf("paywall.shown refused: %v", err)
	}
	connect.AssertEqual(t, "paywall.shown", event.Name)
	connect.AssertEqual(t, "out_of_data", event.Props["entry_point"])
	connect.AssertEqual(t, false, event.Props["offer"])
	connect.AssertEqual(t, at, event.At)

	event, err = normalizeClientEvent(&ClientEvent{
		Name:     "purchase.completed",
		Platform: "android",
		Session:  "s_0123456789abcdef",
		Props: map[string]any{
			"store":       "play",
			"product":     "supporter",
			"plan":        "yearly",
			"trial":       true,
			"price":       39.99,
			"currency":    "USD",
			"purchase_id": "p_0123456789abcdef",
			"store_ref":   "84cb4ae7106b1c68dfe58cbd208624ae13eae32e729175ba55c5a9b5d9f7efc1",
		},
	}, now)
	if err != nil {
		t.Fatalf("purchase.completed refused: %v", err)
	}
	connect.AssertEqual(t, "p_0123456789abcdef", event.Props["purchase_id"])
	connect.AssertEqual(t, "84cb4ae7106b1c68dfe58cbd208624ae13eae32e729175ba55c5a9b5d9f7efc1", event.Props["store_ref"])

	// a client secret is refused, and the event with it
	_, err = normalizeClientEvent(&ClientEvent{
		Name:     "purchase.completed",
		Platform: "web",
		Props: map[string]any{
			"store":       "stripe",
			"purchase_id": "p_0123456789abcdef",
			"store_ref":   "cs_test_a1B2c3D4_secret_q9W8e7R6",
		},
	}, now)
	connect.AssertEqual(t, true, err != nil)
}
