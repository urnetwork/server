package controller

// Team checkout's pure parts (QUOTA-M6-02): the anchor, the items a subscription is sold with and
// the check of a Stripe price against pro.yml. The route runs against a fake Stripe in
// team_checkout_controller_db_test.go.

import (
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
)

// pro.yml's Team prices (owner decision 911): $10 a month or $80 a year for the first 3 seats
// together, the same for each further one, and $3 a TiB of overage.
func testTeamPrices() model.Testing_TeamPrices {
	return model.Testing_TeamPrices{
		BaseUsd:        10,
		BaseYearUsd:    80,
		SeatUsd:        10,
		SeatYearUsd:    80,
		IncludedSeats:  3,
		TransferTibUsd: 3,
		SeatQuotas:     []string{"data", "storage", "smtp_connections_per_day", "dns_entries", "tls_endpoints"},

		StorageByteCount: 10_000_000_000,
	}
}

// The anchor is the first 00:00:00 UTC after the session's expiry, an hour after it is made:
// across a day end, a month end and a leap day, and never the expiry itself.
func TestTeamCheckoutAnchorTime(t *testing.T) {
	at := func(year int, month time.Month, day int, hour int, minute int, second int) time.Time {
		return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
	}
	sessionTimeout := DefaultTeamCheckoutSettings().SessionTimeout
	connect.AssertEqual(t, sessionTimeout, time.Hour)
	for _, c := range []struct {
		now    time.Time
		anchor time.Time
	}{
		// mid day: the next midnight
		{at(2026, 11, 10, 14, 30, 0), at(2026, 11, 11, 0, 0, 0)},
		// the expiry is the last second of the day
		{at(2026, 11, 10, 22, 59, 59), at(2026, 11, 11, 0, 0, 0)},
		// the expiry is midnight itself: the midnight after it
		{at(2026, 11, 10, 23, 0, 0), at(2026, 11, 12, 0, 0, 0)},
		// the expiry crosses the day end
		{at(2026, 11, 10, 23, 30, 0), at(2026, 11, 12, 0, 0, 0)},
		// a month end
		{at(2026, 11, 30, 10, 0, 0), at(2026, 12, 1, 0, 0, 0)},
		{at(2026, 11, 30, 23, 30, 0), at(2026, 12, 2, 0, 0, 0)},
		// a year end
		{at(2026, 12, 31, 23, 30, 0), at(2027, 1, 2, 0, 0, 0)},
		// a leap day
		{at(2028, 2, 28, 23, 30, 0), at(2028, 3, 1, 0, 0, 0)},
		{at(2028, 2, 28, 12, 0, 0), at(2028, 2, 29, 0, 0, 0)},
	} {
		expireTime := c.now.Add(sessionTimeout)
		anchor := teamCheckoutAnchorTime(expireTime)
		connect.AssertEqual(t, anchor, c.anchor)
		connect.AssertEqual(t, anchor.After(expireTime), true)
		// the first period is under a day and an hour
		connect.AssertEqual(t, anchor.Sub(c.now) <= 25*time.Hour, true)
	}
	// a session made in another zone anchors on UTC's day
	zone := time.FixedZone("east", 9*60*60)
	connect.AssertEqual(
		t,
		teamCheckoutAnchorTime(time.Date(2026, 11, 11, 3, 0, 0, 0, zone)),
		at(2026, 11, 11, 0, 0, 0),
	)
}

// A subscription is sold with the first seats together, each further one by its quantity, and, by
// the month alone, transfer overage while pro.yml prices it; no storage item even where the old
// price is still configured. A price or an id missing, for the seats asked for or for those a team
// may add later, sells nothing.
func TestStripeTeamCheckoutItems(t *testing.T) {
	defer model.Testing_SetTeamPrices(testTeamPrices())()
	config := &model.Pro().Team
	prices := StripeTeamPrices{
		SeatsMonth: "price_seats_month", SeatsYear: "price_seats_year",
		SeatMonth: "price_seat_month", SeatYear: "price_seat_year",
		TransferOverage: "price_transfer",
		// a Team of before
		Base: "price_base", Seats: "price_seats", StorageOverage: "price_storage",
	}
	sold := func(offer *stripeTeamOffer) (priceIds []string, quantities []int64) {
		t.Helper()
		items, ok := stripeTeamCheckoutItems(prices, config, offer)
		connect.AssertEqual(t, ok, true)
		for _, item := range items {
			priceIds = append(priceIds, item.priceId)
			quantities = append(quantities, item.quantity)
		}
		return
	}
	refused := func(prices StripeTeamPrices, offer *stripeTeamOffer) {
		t.Helper()
		if items, ok := stripeTeamCheckoutItems(prices, config, offer); ok {
			t.Fatalf("sold %+v", items)
		}
	}

	priceIds, quantities := sold(&stripeTeamOffer{base: true})
	connect.AssertEqual(t, priceIds, []string{"price_seats_month", "price_transfer"})
	connect.AssertEqual(t, quantities, []int64{1, 0})
	priceIds, quantities = sold(&stripeTeamOffer{base: true, seatCount: 4})
	connect.AssertEqual(t, priceIds, []string{"price_seats_month", "price_seat_month", "price_transfer"})
	connect.AssertEqual(t, quantities, []int64{1, 4, 0})
	// by the year: no metered item, so transfer stops at the pool
	priceIds, quantities = sold(&stripeTeamOffer{base: true, year: true, seatCount: 2})
	connect.AssertEqual(t, priceIds, []string{"price_seats_year", "price_seat_year"})
	connect.AssertEqual(t, quantities, []int64{1, 2})
	// a store bills the first seats: Stripe's further ones alone
	priceIds, quantities = sold(&stripeTeamOffer{year: true, seatCount: 2})
	connect.AssertEqual(t, priceIds, []string{"price_seat_year"})
	connect.AssertEqual(t, quantities, []int64{2})
	refused(prices, &stripeTeamOffer{})
	refused(prices, &stripeTeamOffer{base: true, seatCount: -1})

	// an env with no team_prices, or with those of a Team of before alone
	refused(StripeTeamPrices{}, &stripeTeamOffer{base: true})
	refused(StripeTeamPrices{Base: "price_base", Seats: "price_seats", TransferOverage: "price_transfer"}, &stripeTeamOffer{base: true})
	for _, missing := range []func(prices *StripeTeamPrices){
		func(prices *StripeTeamPrices) { prices.SeatsMonth = "" },
		func(prices *StripeTeamPrices) { prices.SeatMonth = "" },
		func(prices *StripeTeamPrices) { prices.TransferOverage = "" },
	} {
		without := prices
		missing(&without)
		refused(without, &stripeTeamOffer{base: true})
	}
	withoutYear := prices
	withoutYear.SeatYear = ""
	refused(withoutYear, &stripeTeamOffer{base: true, year: true})

	// transfer overage unpriced: withheld, so no item
	unpriced := testTeamPrices()
	unpriced.TransferTibUsd = 0
	restore := model.Testing_SetTeamPrices(unpriced)
	priceIds, _ = sold(&stripeTeamOffer{base: true})
	connect.AssertEqual(t, priceIds, []string{"price_seats_month"})
	restore()

	// a legacy storage price never adds a charge
	priced := testTeamPrices()
	priced.StorageGibMonthUsd = 0.02
	restore = model.Testing_SetTeamPrices(priced)
	priceIds, _ = sold(&stripeTeamOffer{base: true})
	connect.AssertEqual(t, priceIds, []string{"price_seats_month", "price_transfer"})
	restore()

	// no price for the term sells nothing
	for _, without := range []func(prices *model.Testing_TeamPrices){
		func(prices *model.Testing_TeamPrices) { prices.BaseUsd = 0 },
		func(prices *model.Testing_TeamPrices) { prices.SeatUsd = 0 },
	} {
		noPrice := testTeamPrices()
		without(&noPrice)
		restore = model.Testing_SetTeamPrices(noPrice)
		refused(prices, &stripeTeamOffer{base: true})
		sold(&stripeTeamOffer{base: true, year: true})
		restore()
	}
}

func testTeamStripePrice(item stripeTeamItem, year bool) *stripe.Price {
	price := &stripe.Price{
		Active:        true,
		Currency:      stripe.CurrencyUSD,
		BillingScheme: stripe.PriceBillingSchemePerUnit,
		Recurring: &stripe.PriceRecurring{
			Interval:      stripe.PriceRecurringIntervalMonth,
			IntervalCount: 1,
			UsageType:     stripe.PriceRecurringUsageTypeLicensed,
		},
	}
	switch item {
	case stripeTeamItemSeats, stripeTeamItemSeat:
		price.UnitAmount = 1000
		price.UnitAmountDecimal = 1000
		if year {
			price.UnitAmount = 8000
			price.UnitAmountDecimal = 8000
			price.Recurring.Interval = stripe.PriceRecurringIntervalYear
		}
	case stripeTeamItemTransferOverage:
		// $3 a TiB is 300/1024 cents a GiB
		price.UnitAmountDecimal = 0.29296875
		price.Recurring.UsageType = stripe.PriceRecurringUsageTypeMetered
		price.Recurring.Meter = "mtr_synthetic_transfer"
	}
	return price
}

// Each item's Stripe price passes at pro.yml's amount and shape, and each way it can differ is
// named: the amount, the interval, the currency, an archived price, tiers, metered seats and a
// licensed overage.
func TestStripeTeamPriceMismatch(t *testing.T) {
	defer model.Testing_SetTeamPrices(testTeamPrices())()
	config := &model.Pro().Team

	type sold struct {
		item stripeTeamItem
		year bool
	}
	items := []sold{
		{stripeTeamItemSeats, false}, {stripeTeamItemSeats, true},
		{stripeTeamItemSeat, false}, {stripeTeamItemSeat, true},
		{stripeTeamItemTransferOverage, false},
	}
	for _, sold := range items {
		connect.AssertEqual(t, stripeTeamPriceMismatch(sold.item, testTeamStripePrice(sold.item, sold.year), config, sold.year), "")
	}
	differs := func(sold sold, change func(price *stripe.Price)) {
		t.Helper()
		price := testTeamStripePrice(sold.item, sold.year)
		change(price)
		if stripeTeamPriceMismatch(sold.item, price, config, sold.year) == "" {
			t.Fatalf("a differing %s price passed", sold.item)
		}
	}
	for _, sold := range items {
		differs(sold, func(price *stripe.Price) { price.Active = false })
		differs(sold, func(price *stripe.Price) { price.Currency = stripe.CurrencyEUR })
		differs(sold, func(price *stripe.Price) { price.Recurring.IntervalCount = 3 })
		differs(sold, func(price *stripe.Price) { price.Recurring = nil })
		differs(sold, func(price *stripe.Price) { price.UnitAmountDecimal += 1 })
		differs(sold, func(price *stripe.Price) { price.BillingScheme = stripe.PriceBillingSchemeTiered })
		differs(sold, func(price *stripe.Price) {
			price.TransformQuantity = &stripe.PriceTransformQuantity{DivideBy: 1024}
		})
		differs(sold, func(price *stripe.Price) {
			// the other term's
			if price.Recurring.Interval == stripe.PriceRecurringIntervalYear {
				price.Recurring.Interval = stripe.PriceRecurringIntervalMonth
			} else {
				price.Recurring.Interval = stripe.PriceRecurringIntervalYear
			}
		})
		if stripeTeamPriceMismatch(sold.item, nil, config, sold.year) == "" {
			t.Fatal("no price passed")
		}
	}
	// a year's price is no month's, at either amount
	if stripeTeamPriceMismatch(stripeTeamItemSeats, testTeamStripePrice(stripeTeamItemSeats, true), config, false) == "" {
		t.Fatal("a year's price passed for a month")
	}
	// seats that a meter would bill, and overage that nothing would
	for _, sold := range items[:4] {
		differs(sold, func(price *stripe.Price) { price.Recurring.UsageType = stripe.PriceRecurringUsageTypeMetered })
	}
	differs(items[4], func(price *stripe.Price) { price.Recurring.UsageType = stripe.PriceRecurringUsageTypeLicensed })
	differs(items[4], func(price *stripe.Price) { price.Recurring.Meter = "" })

	// an overage pro.yml does not price is never matched by any Stripe price
	unpriced := testTeamPrices()
	unpriced.TransferTibUsd = 0
	defer model.Testing_SetTeamPrices(unpriced)()
	if stripeTeamPriceMismatch(stripeTeamItemTransferOverage, testTeamStripePrice(stripeTeamItemTransferOverage, false), config, false) == "" {
		t.Fatal("an overage price passed while pro.yml prices none")
	}
}
