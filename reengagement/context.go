// SPDX-License-Identifier: MPL-2.0

package reengagement

// Where each part of a network's mail context came from
// (mmm/reengagement/PLAN.md "Server" 7 and 10; controller/mail_context.go).
// The mail policy's outcomes and the price tier try the onboarding row first,
// which kept them at sign-up in place of the sign-up address's country (owner,
// 2026-12-10: "Rule outcomes only"). A network older than the onboarding
// program, or whose sign-up country was unknown, has none, so they are read
// from its purchases' country (the App Store storefront, then the Google Play
// region, then the Stripe card's billing country), and only the outcomes and
// the tier are kept. The time zone is the one the network's own apps and
// browsers last reported (its durable mail context, written on every
// auth-client, sign-up and sign-in since 2026-11-13), else the sign-up hour.
// The locale tries first what they reported, then the onboarding row's, the
// newest client event's and the purchase country's language. The platform
// falls back to the newer of the newest client event's and the device spec
// of the newest client. No source is an IP lookup made for this program.
const (
	// the network's onboarding row (networks enrolled since 2026-09-15)
	ContextSourceOnboarding = "onboarding"
	// the storefront of the network's latest App Store subscription row
	ContextSourceAppStore = "app_store"
	// the region of the network's latest Google Play subscription row
	ContextSourcePlay = "play"
	// the billing country of the network's Stripe card
	ContextSourceStripe = "stripe"
	// the network's newest client event (POST /client/events)
	ContextSourceClientEvent = "client_event"
	// the device spec of the network's newest client
	ContextSourceDevice = "device"
	// the network's mail context: the zone or languages its apps and
	// browsers last reported on auth-client, sign-up or sign-in
	ContextSourceClient = "client"
	// the purchase country's language (onboarding.CountryLanguage)
	ContextSourceCountry = "country"
	// the sign-up hour: the time of day the network was created
	// (onboarding.ActivitySendZone), for a reader whose devices reported no
	// zone
	ContextSourceSignup = "signup"
	// no source had it
	ContextSourceUnknown = "unknown"
)

// CountrySources are the sources of the mail policy's outcomes in the order
// they are tried: the onboarding row's kept outcomes, then a purchase's
// country.
var CountrySources = []string{ContextSourceOnboarding, ContextSourceAppStore, ContextSourcePlay, ContextSourceStripe}
