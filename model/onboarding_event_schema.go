package model

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// The CLOSED client event schema (mmm/onboarding/PLAN.md "Optimization loop" §1).
//
// Every event the apps may send is listed here with the exact set of prop keys it
// may carry. The server REJECTS unknown names and unknown prop keys, and never
// stores free text except feedback.submitted.text, which the controller passes
// through the analytics redaction before it is stored. Server-written events
// (landing.clicked, app.opened, email.*, trial.*, refund, retention.*) are listed
// too, marked ServerOnly, so a client cannot forge attribution or outcome rows.

// Client event names.
const (
	EventOnboardingStepShown     = "onboarding.step.shown"
	EventOnboardingStepCompleted = "onboarding.step.completed"
	EventOnboardingStepSkipped   = "onboarding.step.skipped"
	EventOfferScreenShown        = "offer.screen.shown"
	EventOfferCardTapped         = "offer.card.tapped"
	EventOfferCtaTapped          = "offer.cta.tapped"
	EventOfferDeclined           = "offer.declined"
	EventPurchaseStarted         = "purchase.started"
	EventPurchaseCompleted       = "purchase.completed"
	EventPurchaseCancelled       = "purchase.cancelled"
	EventPurchaseFailed          = "purchase.failed"
	EventConnectFirst            = "connect.first"
	EventWidgetAdded             = "widget.added"
	EventFeedbackSubmitted       = "feedback.submitted"
	EventSignupOptoutChanged     = "signup.optout_changed"
)

// The onboarding's in-app welcome offer decision, recorded in every arm
// where the flow decides whether to show the offer
// (sdk client_events_exposure.go): the surface it is for, and whether this
// client shows it (false for the in-app offer holdout). The in-app offer
// experiments read their triggered exposure from it ("<experiment>@exposed"
// in the results rollup). Stored once per network and surface.
const EventOfferScreenEligible = "offer.screen.eligible"

// The apps' in-app re-engagement events (mmm/reengagement/PLAN.md "IN THE
// APP"; the sdk's ReengageInApp sends them). The controller stamps each with
// the reminder test's assignment (ExperimentSurfaceReengageReminder), and
// routes reengage.reason.submitted as an R2 answer.
const (
	// a connection (re)scheduled the local reminders, in either arm, at most
	// once per connection day: the clock the reminder test reads on
	EventReengageReminderScheduled = "reengage.reminder.scheduled"
	// the app opened from a reminder
	EventReengageReminderOpened = "reengage.reminder.opened"
	// the Settings switch for the reminders changed
	EventReengageReminderSettingChanged = "reengage.reminder.setting_changed"
	EventReengageWelcomeBackShown       = "reengage.welcome_back.shown"
	EventReengageWelcomeBackConnect     = "reengage.welcome_back.connect"
	EventReengageWelcomeBackDismissed   = "reengage.welcome_back.dismissed"
	// a "why did you stop" answer from the welcome-back sheet
	EventReengageReasonSubmitted      = "reengage.reason.submitted"
	EventReengageAutoConnectShown     = "reengage.auto_connect.shown"
	EventReengageAutoConnectAccepted  = "reengage.auto_connect.accepted"
	EventReengageAutoConnectDismissed = "reengage.auto_connect.dismissed"
)

// The product-updates email prompt's client events (the sdk's ReengageInApp
// ProductUpdatesPrompt*): one gentle prompt after the first good week that
// points a network with no email login to the account Settings tick and its
// email field. The opt-in itself is the consent record
// (network_product_updates_email), whose surface says "prompt".
const (
	EventProductUpdatesPromptShown     = "product_updates.prompt.shown"
	EventProductUpdatesPromptOpened    = "product_updates.prompt.opened"
	EventProductUpdatesPromptDismissed = "product_updates.prompt.dismissed"
)

// The apps' out-of-data upsell and data and plan alerts (owner 2026-12-15).
// The apps send them best-effort: a refusal never blocks the screen. They
// carry no experiment.
const (
	// the low-data banner: a free account with at most 20% of today's free
	// data left
	EventAlertDataLowShown = "alert.data_low.shown"
	// the banner of a year of Pro that does not renew on its own, from 14
	// days before its end
	EventAlertProEndingShown = "alert.pro_ending.shown"
	// the out-of-data screen: Pro for a free account (the welcome offer, else
	// the regular trial), data packs for a Pro account
	EventUpsellOutOfDataShown = "upsell.out_of_data.shown"
	// the out-of-data screen's action, tapped
	EventUpsellOutOfDataTapped = "upsell.out_of_data.tapped"
)

// The out-of-data screen's props: the account's plan, and what the screen
// offers (the welcome offer, the regular trial, or data).
var (
	EventUpsellPlans  = []string{"free", "pro"}
	EventUpsellOffers = []string{"welcome", "trial", "data"}
)

// ReengagementReasonValues are the R2 answers, which the welcome-back sheet
// offers too.
var ReengagementReasonValues = []string{"stopped", "slow", "not_needed", "switched", "other"}

// ReengagementAutoConnectKinds are the auto-connect settings the apps offer:
// Apple's Connect On Demand, Android's always-on VPN, and launch at sign-in on
// Windows and Linux.
var ReengagementAutoConnectKinds = []string{"on_demand", "always_on", "launch_at_startup"}

// Server-written event names (never accepted from a client).
const (
	EventLandingClicked = "landing.clicked"
	EventAppOpened      = "app.opened"
	// S2 campaign engine
	EventEmailSent         = "email.sent"
	EventEmailDelivered    = "email.delivered"
	EventEmailOpened       = "email.opened"
	EventEmailClicked      = "email.clicked"
	EventEmailBounced      = "email.bounced"
	EventEmailComplained   = "email.complained"
	EventEmailUnsubscribed = "email.unsubscribed"
	// S3 results
	EventTrialConverted = "trial.converted"
	EventTrialCancelled = "trial.cancelled"
	EventRefund         = "refund"
	EventRetentionD7    = "retention.d7"
	EventRetentionD30   = "retention.d30"
	// EventConnectDay is written by the client connection path once per
	// network per UTC day with at least one connection: the durable
	// connection history the rollup's connect_7d, retention_d7 and
	// retention_d30 read (network_client_connection rows are deleted as
	// their connections close and cannot back them).
	EventConnectDay = "connect.day"
	// EventFeedbackTapped is a one-tap answer from a campaign feedback email
	// (ur.io/f/<token>?r=n | ?why=reason), recorded when the link resolves, so
	// the answer counts even if the reader never finishes the in-app form
	// (REVIEW.md finding 14).
	EventFeedbackTapped = "feedback.tapped"
	// The sign-up cohort the readouts are stratified by (onboarding/cohort.go;
	// owner, 2026-11-15), recorded at enrollment from the sign-up request: one
	// of the two per email sign-up. The rollup reads them by name.
	EventSignupLikelyBot   = "signup.likely_bot"
	EventSignupLikelyHuman = "signup.likely_human"
	// EventOfferEmailExposed is a network's exposure to the offer email
	// experiment (surface offer.email): an offer email sent in the card
	// branch, the only one either arm differs in, carrying the experiment and
	// the arm. The rollup counts a network exposed from its first.
	EventOfferEmailExposed = "offer.email.exposed"
	// EventOfferNeverConnectedExposed is a network's exposure to the
	// never-connected offer test (surface offer.never_connected): its day 7
	// decision on path B, having never connected, carrying the experiment
	// and the arm, whatever was sent (the setup help, the offer or nothing).
	// Recorded once per network; the rollup counts a network exposed from it.
	EventOfferNeverConnectedExposed = "offer.never_connected.exposed"
	// EventOfferExtensionExposed is a network whose browser extension asked for
	// the welcome offer, for its Pro step (OnboardingOfferSurfaceExtension),
	// whatever it was answered: an offer, an old one, or none. The extension
	// sends no events, so the offer call records it, once per network, with the
	// in-app offer test's arm. The step shows the offer in every arm, so the
	// rollup counts the network in neither.
	EventOfferExtensionExposed = "offer.extension.exposed"
)

// The re-engagement program's events (mmm/reengagement/PLAN.md
// "Measurement"). Their own names keep them out of the onboarding tracker and
// rollup, which read email.* and landing.clicked.
const (
	EventReengageEpisodeStarted    = "reengage.episode.started"
	EventReengageEmailSent         = "reengage.email.sent"
	EventReengageEmailDelivered    = "reengage.email.delivered"
	EventReengageEmailClicked      = "reengage.email.clicked"
	EventReengageEmailBounced      = "reengage.email.bounced"
	EventReengageEmailComplained   = "reengage.email.complained"
	EventReengageEmailUnsubscribed = "reengage.email.unsubscribed"
	// a holdout network's step at the moment it would have been mailed
	EventReengageVirtualSend    = "reengage.virtual_send"
	EventReengageLandingClicked = "reengage.landing.clicked"
	EventReengageReason         = "reengage.reason"
	EventReengageKeep           = "reengage.keep"
	EventReengageExit           = "reengage.exit"
)

// The outbound stream's answer events (QD-1482; reengagement/outbound.go),
// which outbound-answer-links writes from its routes: the answer page saves
// a one-tap answer only on a button press, and its second button asks for a
// call (PLAN.md §9; launch-plan-call-yes-route). Opening a link writes
// neither: corporate mail scanners follow every link a message holds.
const (
	// a one-tap answer saved on the network's open Team episode (reason,
	// reason_at), or changed by a later press
	EventReengageOutboundAnswerSaved = "reengage.outbound.answer_saved"
	// the reader asked for a call about Team, once a campaign
	EventReengageOutboundCallAsked = "reengage.outbound.call_asked"
)

// ReengagementFlowStepValues are the re-engagement positions events may
// carry, the outbound stream's included (onboarding.ReengagementFlowSteps).
var ReengagementFlowStepValues = []string{"r1", "r2", "r3", "n1", "f1", "w1", "t1", "tm1", "tm2", "tm3", "rl1", "rl2"}

// ReengagementStreamValues are the streams.
var ReengagementStreamValues = []string{"lapsed", "never_activated", "fix", "winback", "trial", "outbound"}

// ReengagementOutboundCampaignValues are the outbound stream's campaigns
// (reengagement.OutboundCampaigns).
var ReengagementOutboundCampaignValues = []string{"team", "relaunch"}

// ReengagementOutboundAnswerValues are team_1_launch's current and earlier answers
// (reengagement.OutboundAnswers).
var ReengagementOutboundAnswerValues = []string{"machines", "domain", "agents", "files", "security", "other", "bill", "labs"}

// ReengagementOutboundFollowUpValues are team_2_follow's six versions, one of
// which each answer picks (reengagement.OutboundFollowUp).
var ReengagementOutboundFollowUpValues = []string{"ops", "dev", "product", "general", "security", "labs"}

// ReengagementCountrySourceValues are where an episode's mail policy outcomes
// came from (reengagement.CountrySources): the onboarding row's kept outcomes
// or a purchase's country, the evidence kept with each episode.
var ReengagementCountrySourceValues = []string{"onboarding", "app_store", "play", "stripe"}

// Event platforms (the `platform` field of every client event).
var EventPlatforms = []string{"ios", "macos", "android", "web", "windows", "linux"}

// Event owners, for the seams: which stream writes the server-side event.
const (
	EventOwnerClient = "client"
	EventOwnerS1     = "s1"
	EventOwnerS2     = "s2"
	EventOwnerS3     = "s3"
)

type EventPropKind int

const (
	// a short machine token: [A-Za-z0-9_.:+-], at most MaxLen runes
	EventPropToken EventPropKind = iota
	// one of Values
	EventPropEnum
	// an integer in [Min, Max]
	EventPropInt
	// a finite number in [Min, Max]
	EventPropNumber
	EventPropBool
	// free text, at most MaxLen runes; the ONLY kind stored as prose, and only
	// after redaction
	EventPropText
)

type EventPropSpec struct {
	Kind   EventPropKind
	Values []string
	// Aliases are values a shipped client sends for one of Values (an enum),
	// stored as that value. Nil for none.
	Aliases map[string]string
	MaxLen  int
	Min     float64
	Max     float64
	// Required props must be present
	Required bool
	// a token must also match Pattern, when set
	Pattern *regexp.Regexp
}

type EventSpec struct {
	Name  string
	Props map[string]*EventPropSpec
	// ServerOnly events are written by the server and refused from clients
	ServerOnly bool
	Owner      string
	// Check, when set, refuses a combination of props that are each valid
	// (it reads the normalized props)
	Check func(props map[string]any) error
}

const (
	eventTokenMaxLen = 64
	eventTextMaxLen  = 2000
)

func propToken(required bool) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropToken, MaxLen: eventTokenMaxLen, Required: required}
}

func propEnum(required bool, values ...string) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropEnum, Values: values, Required: required}
}

// An enum that also takes a shipped client's names for its values (Aliases).
func propEnumWithAliases(required bool, aliases map[string]string, values ...string) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropEnum, Values: values, Aliases: aliases, Required: required}
}

func propInt(required bool, min float64, max float64) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropInt, Min: min, Max: max, Required: required}
}

func propNumber(required bool, min float64, max float64) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropNumber, Min: min, Max: max, Required: required}
}

func propBool(required bool) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropBool, Required: required}
}

func propText(maxLen int) *EventPropSpec {
	return &EventPropSpec{Kind: EventPropText, MaxLen: maxLen}
}

// The feedback.submitted sources: ur.io's landing page feedback widget
// (mmm ur.io/react src/components/FeedbackWidget.jsx), which sends the same
// feedback as the app's Support screen through the sdk's
// FeedbackViewController. An event without one came from an app's feedback
// screen. The sdk does not list the prop yet, so the site sends such an event
// to POST /client/events directly.
const EventFeedbackSourceLandingWidget = "landing_widget"

var EventFeedbackSources = []string{EventFeedbackSourceLandingWidget}

// Shared prop vocabularies.
var (
	EventPlans          = []string{PlanYearly, PlanMonthly}
	EventStores         = []string{OnboardingStoreApple, OnboardingStorePlay, OnboardingStoreStripe, OnboardingStoreSolana, OnboardingStoreZcash, OnboardingStoreMonero, OnboardingStoreBittensor, OnboardingStoreBitcoin, OnboardingStoreEthereum}
	EventOfferSurfaces  = []string{OnboardingOfferSurfaceIntroStep, OnboardingOfferSurfaceFinalScreen, OnboardingOfferSurfaceEmailLink, OnboardingOfferSurfaceAccount, OnboardingOfferSurfaceOutOfData, OnboardingOfferSurfaceExtension}
	EventDeclineControl = []string{"free_plan_link", "back", "system_dismiss"}
	EventTiers          = []string{"standard", "regional"}
	// EventDeclineControlAliases are the decline controls shipped clients send
	// for one of EventDeclineControl. The Windows and Linux apps' offer page
	// names its "Continue with the free plan" button continue_free; it is the
	// free plan link of the other apps.
	EventDeclineControlAliases = map[string]string{"continue_free": "free_plan_link"}
)

const maxElapsedMs = 7 * 24 * 60 * 60 * 1000

func stepProps() map[string]*EventPropSpec {
	return map[string]*EventPropSpec{
		"step":       propToken(true),
		"index":      propInt(false, 0, 1000),
		"elapsed_ms": propInt(false, 0, maxElapsedMs),
	}
}

// A purchase event's props. Every one carries its attempt's purchase_id, and
// a terminal one that can name the store's record carries store_ref
// (onboarding_event_paywall_schema.go).
func purchaseProps(terminal bool) map[string]*EventPropSpec {
	props := map[string]*EventPropSpec{
		"store":       propEnum(true, EventStores...),
		"product":     propToken(false),
		"plan":        propEnum(false, EventPlans...),
		"trial":       propBool(false),
		"price":       propNumber(false, 0, 100000),
		"currency":    &EventPropSpec{Kind: EventPropToken, MaxLen: 3},
		"error_class": propToken(false),
		"purchase_id": propPurchaseId(),
	}
	if terminal {
		props["store_ref"] = propStoreRef()
	}
	return props
}

func reengageEmailProps() map[string]*EventPropSpec {
	return map[string]*EventPropSpec{
		"step":       propToken(true),
		"flow_step":  propEnum(true, ReengagementFlowStepValues...),
		"variant":    propToken(false),
		"experiment": propToken(false),
		"arm":        propToken(false),
	}
}

func upsellOutOfDataProps() map[string]*EventPropSpec {
	return map[string]*EventPropSpec{
		"plan":  propEnum(true, EventUpsellPlans...),
		"offer": propEnum(true, EventUpsellOffers...),
	}
}

func emailProps() map[string]*EventPropSpec {
	return map[string]*EventPropSpec{
		"step":       propToken(true),
		"flow_step":  propEnum(false, "e1", "e2", "e3", "e4", "e5"),
		"experiment": propToken(false),
		"variant":    propToken(false),
	}
}

var eventSpecs = func() map[string]*EventSpec {
	specs := []*EventSpec{
		{Name: "early_access.card_shown", Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"program": propEnum(true, EarlyAccessProgramSidecar),
			"surface": propEnum(true, "install", "products", "app", "build"),
		}},
		{Name: "early_access.requested", Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"program": propEnum(true, EarlyAccessProgramSidecar),
			"surface": propEnum(true, "install", "products", "app", "build"),
		}},
		{Name: "early_access.left", Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"program": propEnum(true, EarlyAccessProgramSidecar),
			"from":    propEnum(true, "waitlist", "beta"),
		}},
		{Name: "early_access.link_tapped", Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"program":  propEnum(true, EarlyAccessProgramSidecar),
			"platform": propEnum(true, "ios", "android", "desktop"),
		}},

		{Name: EventOnboardingStepShown, Props: stepProps(), Owner: EventOwnerClient},
		{Name: EventOnboardingStepCompleted, Props: stepProps(), Owner: EventOwnerClient},
		{Name: EventOnboardingStepSkipped, Props: stepProps(), Owner: EventOwnerClient},
		{Name: EventOfferScreenShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"surface":      propEnum(true, EventOfferSurfaces...),
			"experiment":   propToken(false),
			"variant":      propToken(false),
			"tier":         propEnum(false, EventTiers...),
			"price_shown":  propNumber(false, 0, 100000),
			"currency":     &EventPropSpec{Kind: EventPropToken, MaxLen: 3},
			"expires_in_s": propInt(false, 0, 366*24*60*60),
		}},
		{Name: EventOfferScreenEligible, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			// the onboarding surface the decision is for
			"surface": propEnum(true, OnboardingOfferSurfaceIntroStep, OnboardingOfferSurfaceFinalScreen),
			// whether this client shows the offer there
			"shows": propBool(true),
			// the plan response's assignment the client decided with
			"experiment": propToken(false),
			"variant":    propToken(false),
		}},
		{Name: EventOfferCardTapped, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"plan": propEnum(true, EventPlans...),
		}},
		{Name: EventOfferCtaTapped, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"plan":  propEnum(true, EventPlans...),
			"store": propEnum(true, EventStores...),
		}},
		{Name: EventOfferDeclined, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"control":    propEnumWithAliases(true, EventDeclineControlAliases, EventDeclineControl...),
			"elapsed_ms": propInt(false, 0, maxElapsedMs),
		}},
		{Name: EventPurchaseStarted, Props: purchaseProps(false), Owner: EventOwnerClient},
		{Name: EventPurchaseCompleted, Props: purchaseProps(true), Owner: EventOwnerClient, Check: checkPurchaseProps},
		{Name: EventPurchaseCancelled, Props: purchaseProps(false), Owner: EventOwnerClient},
		{Name: EventPurchaseFailed, Props: purchaseProps(true), Owner: EventOwnerClient, Check: checkPurchaseProps},
		{Name: EventConnectFirst, Props: map[string]*EventPropSpec{}, Owner: EventOwnerClient},
		{Name: EventWidgetAdded, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"kind": propToken(true),
		}},
		{Name: EventFeedbackSubmitted, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"rating":   propInt(false, 1, 5),
			"reason":   propToken(false),
			"has_text": propBool(false),
			// the ONLY free text in the schema; redacted by the controller
			"text": propText(eventTextMaxLen),
			// where the feedback was written when not an app's feedback
			// screen (EventFeedbackSources)
			"source": propEnum(false, EventFeedbackSources...),
		}},
		{Name: EventSignupOptoutChanged, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"product_updates": propBool(true),
		}},
		// the paywall impression (onboarding_event_paywall_schema.go)
		{Name: EventPaywallShown, Owner: EventOwnerClient, Props: paywallShownProps(), Check: checkPaywallShownProps},
		{Name: EventReengageReminderScheduled, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			// the experiment and arm the device applied; absent before any plan response
			"experiment": propToken(false),
			"variant":    propToken(false),
			// the first reminder still ahead: its quiet days, and how far off it is
			"day":       propInt(true, 1, 366),
			"fire_in_s": propInt(true, 0, 366*24*60*60),
			// the notification permission and the Settings switch
			"permission": propBool(false),
			"enabled":    propBool(false),
			// the "what changed" item it would name; absent for the neutral line
			"highlight": propToken(false),
		}},
		{Name: EventReengageReminderOpened, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"day":       propInt(true, 1, 366),
			"highlight": propToken(false),
		}},
		{Name: EventReengageReminderSettingChanged, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"enabled": propBool(true),
		}},
		{Name: EventReengageWelcomeBackShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"quiet_days": propInt(false, 0, 100000),
			"highlights": propInt(false, 0, 100),
		}},
		{Name: EventReengageWelcomeBackConnect, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"quiet_days": propInt(false, 0, 100000),
		}},
		{Name: EventReengageWelcomeBackDismissed, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"quiet_days": propInt(false, 0, 100000),
		}},
		{Name: EventReengageReasonSubmitted, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"reason":  propEnum(true, ReengagementReasonValues...),
			"surface": propEnum(false, "welcome_back"),
		}},
		{Name: EventReengageAutoConnectShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"kind": propEnum(true, ReengagementAutoConnectKinds...),
		}},
		{Name: EventReengageAutoConnectAccepted, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"kind": propEnum(true, ReengagementAutoConnectKinds...),
		}},
		{Name: EventReengageAutoConnectDismissed, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"kind": propEnum(true, ReengagementAutoConnectKinds...),
		}},
		// the distinct days with a connection the device counted (7 when the
		// prompt is due)
		{Name: EventProductUpdatesPromptShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"connected_days": propInt(false, 0, 100000),
		}},
		{Name: EventProductUpdatesPromptOpened, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"connected_days": propInt(false, 0, 100000),
		}},
		{Name: EventProductUpdatesPromptDismissed, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{
			"connected_days": propInt(false, 0, 100000),
		}},
		{Name: EventAlertDataLowShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{}},
		{Name: EventAlertProEndingShown, Owner: EventOwnerClient, Props: map[string]*EventPropSpec{}},
		{Name: EventUpsellOutOfDataShown, Owner: EventOwnerClient, Props: upsellOutOfDataProps()},
		{Name: EventUpsellOutOfDataTapped, Owner: EventOwnerClient, Props: upsellOutOfDataProps()},

		// server-written
		{Name: EventLandingClicked, ServerOnly: true, Owner: EventOwnerS1, Props: map[string]*EventPropSpec{
			"step":      propToken(true),
			"flow_step": propEnum(false, "e1", "e2", "e3", "e4", "e5"),
		}},
		{Name: EventAppOpened, ServerOnly: true, Owner: EventOwnerS1, Props: map[string]*EventPropSpec{
			"step":      propToken(true),
			"flow_step": propEnum(false, "e1", "e2", "e3", "e4", "e5"),
		}},
		{Name: EventEmailSent, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailDelivered, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailOpened, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailClicked, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailBounced, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailComplained, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventEmailUnsubscribed, ServerOnly: true, Owner: EventOwnerS2, Props: emailProps()},
		{Name: EventTrialConverted, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			"store": propEnum(false, EventStores...),
			"plan":  propEnum(false, EventPlans...),
		}},
		{Name: EventTrialCancelled, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			"store": propEnum(false, EventStores...),
			"plan":  propEnum(false, EventPlans...),
		}},
		{Name: EventRefund, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			"store":  propEnum(false, EventStores...),
			"amount": propNumber(false, 0, 100000),
		}},
		{Name: EventRetentionD7, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			"connect_days": propInt(false, 0, 7),
		}},
		{Name: EventConnectDay, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{}},
		{Name: EventFeedbackTapped, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"rating":    propInt(false, 1, 5),
			"reason":    propEnum(false, "not_needed", "not_working", "trust", "other"),
			"flow_step": propEnum(false, "e1", "e2", "e3", "e4", "e5"),
		}},
		{Name: EventSignupLikelyBot, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"reason": propEnum(true, "farm_user_agent", "no_accept_language"),
		}},
		{Name: EventSignupLikelyHuman, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{}},
		{Name: EventOfferEmailExposed, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"experiment": propToken(true),
			"variant":    propToken(true),
			"flow_step":  propEnum(true, "e3", "e4", "e5"),
		}},
		{Name: EventOfferNeverConnectedExposed, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"experiment": propToken(true),
			"variant":    propToken(true),
			"flow_step":  propEnum(true, "e4"),
		}},
		{Name: EventOfferExtensionExposed, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			// whether the answer had an offer that can be redeemed
			"shows": propBool(true),
		}},
		{Name: EventReengageEpisodeStarted, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"stream":     propEnum(true, ReengagementStreamValues...),
			"experiment": propToken(false),
			"arm":        propToken(false),
			// the mail policy's outcomes the episode opened with and their
			// source, in place of the country (owner, 2026-12-10: "Rule
			// outcomes only"); an episode opened before keeps the outcomes its
			// country resolved to (server.ReplaceKeptMailCountries)
			"no_marketing":    propBool(false),
			"no_offer":        propBool(false),
			"evidence_needed": propBool(false),
			"country_source":  propEnum(false, ReengagementCountrySourceValues...),
			// an outbound episode's campaign, and for the relaunch its wave's
			// lapse band (0 under 12 months, then 12 to 24, then over 24)
			"campaign": propEnum(false, ReengagementOutboundCampaignValues...),
			"band":     propInt(false, 0, 100),
		}},
		{Name: EventReengageEmailSent, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageEmailDelivered, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageEmailClicked, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageEmailBounced, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageEmailComplained, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageEmailUnsubscribed, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageVirtualSend, ServerOnly: true, Owner: EventOwnerS2, Props: reengageEmailProps()},
		{Name: EventReengageLandingClicked, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"step":      propToken(true),
			"flow_step": propEnum(true, ReengagementFlowStepValues...),
		}},
		{Name: EventReengageReason, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"reason":    propEnum(true, ReengagementReasonValues...),
			"flow_step": propEnum(true, ReengagementFlowStepValues...),
		}},
		{Name: EventReengageKeep, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"flow_step": propEnum(true, ReengagementFlowStepValues...),
		}},
		{Name: EventReengageExit, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			"stream": propEnum(true, ReengagementStreamValues...),
			"reason": propToken(true),
		}},
		{Name: EventReengageOutboundAnswerSaved, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			// the answer the pressed button stood for, and the follow-up it picks
			"answer":    propEnum(true, ReengagementOutboundAnswerValues...),
			"follow_up": propEnum(false, ReengagementOutboundFollowUpValues...),
			// the step whose token the answer page was opened with (tm1)
			"flow_step": propEnum(true, ReengagementFlowStepValues...),
			// a press that changed an earlier answer
			"changed": propBool(false),
		}},
		{Name: EventReengageOutboundCallAsked, ServerOnly: true, Owner: EventOwnerS2, Props: map[string]*EventPropSpec{
			// the answer the reader had tapped, when one is saved
			"answer":    propEnum(false, ReengagementOutboundAnswerValues...),
			"flow_step": propEnum(true, ReengagementFlowStepValues...),
		}},
		{Name: EventRetentionD30, ServerOnly: true, Owner: EventOwnerS3, Props: map[string]*EventPropSpec{
			"connect_days": propInt(false, 0, 30),
		}},
	}
	m := map[string]*EventSpec{}
	for _, spec := range specs {
		m[spec.Name] = spec
	}
	return m
}()

// EventSpecFor returns the schema entry for an event name, or nil.
func EventSpecFor(name string) *EventSpec {
	return eventSpecs[name]
}

// ClientEventNames lists the names a client may send, sorted.
func ClientEventNames() []string {
	names := []string{}
	for name, spec := range eventSpecs {
		if !spec.ServerOnly {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ServerEventNames lists the server-written names, sorted.
func ServerEventNames() []string {
	names := []string{}
	for name, spec := range eventSpecs {
		if spec.ServerOnly {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// EventValidationError is a schema refusal for one event. It is a client fault,
// reported per event in the batch response rather than failing the request.
type EventValidationError struct {
	Message string
}

func (self *EventValidationError) Error() string {
	return self.Message
}

func eventInvalid(format string, args ...any) error {
	return &EventValidationError{Message: fmt.Sprintf(format, args...)}
}

// IsEventToken reports whether a value is a short machine token: ASCII letters,
// digits and _ . : + - only, non-empty, at most maxLen runes.
func IsEventToken(value string, maxLen int) bool {
	if value == "" || maxLen < len(value) {
		return false
	}
	for _, c := range value {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '_', c == '.', c == ':', c == '+', c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidateClientEvent checks an event a CLIENT sent against the closed schema and
// returns the normalized props (ints as int64, numbers as float64, bools, tokens
// and enums as strings, text as a trimmed string). Unknown names, server-only
// names, unknown prop keys, missing required props and ill-typed values are all
// refused with an *EventValidationError.
func ValidateClientEvent(name string, props map[string]any) (map[string]any, error) {
	spec := eventSpecs[name]
	if spec == nil {
		return nil, eventInvalid("unknown event name %q", name)
	}
	if spec.ServerOnly {
		return nil, eventInvalid("event %q is written by the server", name)
	}
	return validateEventProps(spec, props)
}

// ValidateServerEvent is the same check for an event the server writes itself; it
// accepts every schema entry.
func ValidateServerEvent(name string, props map[string]any) (map[string]any, error) {
	spec := eventSpecs[name]
	if spec == nil {
		return nil, eventInvalid("unknown event name %q", name)
	}
	return validateEventProps(spec, props)
}

func validateEventProps(spec *EventSpec, props map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for key, value := range props {
		propSpec, ok := spec.Props[key]
		if !ok {
			return nil, eventInvalid("event %q: unknown prop %q", spec.Name, key)
		}
		if value == nil {
			continue
		}
		normalized, err := propSpec.normalize(value)
		if err != nil {
			return nil, eventInvalid("event %q: prop %q %s", spec.Name, key, err.Error())
		}
		out[key] = normalized
	}
	for key, propSpec := range spec.Props {
		if propSpec.Required {
			if _, ok := out[key]; !ok {
				return nil, eventInvalid("event %q: missing prop %q", spec.Name, key)
			}
		}
	}
	if spec.Check != nil {
		if err := spec.Check(out); err != nil {
			return nil, eventInvalid("event %q: %s", spec.Name, err.Error())
		}
	}
	return out, nil
}

func (self *EventPropSpec) normalize(value any) (any, error) {
	switch self.Kind {
	case EventPropToken:
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		maxLen := self.MaxLen
		if maxLen <= 0 {
			maxLen = eventTokenMaxLen
		}
		if !IsEventToken(s, maxLen) {
			return nil, fmt.Errorf("must be a token of at most %d characters", maxLen)
		}
		if self.Pattern != nil && !self.Pattern.MatchString(s) {
			return nil, fmt.Errorf("must match %s", self.Pattern.String())
		}
		return s, nil
	case EventPropEnum:
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		// a shipped client's name for an allowed value is stored as that value
		if canonical, ok := self.Aliases[s]; ok {
			s = canonical
		}
		for _, allowed := range self.Values {
			if s == allowed {
				return s, nil
			}
		}
		return nil, fmt.Errorf("must be one of %s", strings.Join(self.Values, "|"))
	case EventPropInt:
		f, ok := numberValue(value)
		if !ok || f != math.Trunc(f) {
			return nil, fmt.Errorf("must be an integer")
		}
		if f < self.Min || self.Max < f {
			return nil, fmt.Errorf("must be in [%d, %d]", int64(self.Min), int64(self.Max))
		}
		return int64(f), nil
	case EventPropNumber:
		f, ok := numberValue(value)
		if !ok {
			return nil, fmt.Errorf("must be a number")
		}
		if f < self.Min || self.Max < f {
			return nil, fmt.Errorf("must be in [%g, %g]", self.Min, self.Max)
		}
		return f, nil
	case EventPropBool:
		b, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("must be a boolean")
		}
		return b, nil
	case EventPropText:
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("must be valid utf-8")
		}
		s = strings.TrimSpace(s)
		if self.MaxLen < utf8.RuneCountInString(s) {
			return nil, fmt.Errorf("must be at most %d characters", self.MaxLen)
		}
		return s, nil
	default:
		return nil, fmt.Errorf("has no schema kind")
	}
}

func numberValue(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}

// EventTextPropKeys lists the free-text props of an event (the ones the
// controller must redact before storing); today only feedback.submitted.text.
func EventTextPropKeys(name string) []string {
	spec := eventSpecs[name]
	if spec == nil {
		return nil
	}
	keys := []string{}
	for key, propSpec := range spec.Props {
		if propSpec.Kind == EventPropText {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}
