package onboarding

// EmailTrackerWindowDays is the rolling send-cohort window exported to
// Prometheus. The detailed daily rows of onboarding_email_tracker_daily stay
// after a day leaves it.
const EmailTrackerWindowDays = 28

// EmailTrackerDeliveryCorrectionDays is how long after a send a provider's
// delivery webhook can still arrive or be corrected. It is longer than the 14
// days in which product engagement is attributed to the send (the rebuild's
// SQL in model/onboarding_email_tracker_model.go).
const EmailTrackerDeliveryCorrectionDays = 30

// EmailTrackerRebuildDays includes today. Rebuilding the preceding 30 send
// days as well ensures a correction arriving just inside the 30-day boundary
// can still replace its send-day aggregate; this is intentionally wider than
// the 28-day Prometheus projection.
const EmailTrackerRebuildDays = EmailTrackerDeliveryCorrectionDays + 1

// Email tracker outcomes are a closed metric-label vocabulary. Adding an
// outcome requires its database count, exporter and dashboard panel together.
const (
	EmailOutcomeSent                 = "sent"
	EmailOutcomeDelivered            = "delivered"
	EmailOutcomeOpened               = "opened"
	EmailOutcomeClicked              = "clicked"
	EmailOutcomeLandingClicked       = "landing_clicked"
	EmailOutcomeAppOpened            = "app_opened"
	EmailOutcomeConnected            = "connected"
	EmailOutcomeWidgetAdded          = "widget_added"
	EmailOutcomeFeedbackSubmitted    = "feedback_submitted"
	EmailOutcomeProStarted           = "pro_started"
	EmailOutcomeEngaged              = "engaged"
	EmailOutcomeBounced              = "bounced"
	EmailOutcomeUnsubscribed         = "unsubscribed"
	EmailOutcomeComplained           = "complained"
	EmailOutcomeAttributionAmbiguous = "attribution_ambiguous"
)

var emailTrackerOutcomes = []string{
	EmailOutcomeSent,
	EmailOutcomeDelivered,
	EmailOutcomeOpened,
	EmailOutcomeClicked,
	EmailOutcomeLandingClicked,
	EmailOutcomeAppOpened,
	EmailOutcomeConnected,
	EmailOutcomeWidgetAdded,
	EmailOutcomeFeedbackSubmitted,
	EmailOutcomeProStarted,
	EmailOutcomeEngaged,
	EmailOutcomeBounced,
	EmailOutcomeUnsubscribed,
	EmailOutcomeComplained,
	EmailOutcomeAttributionAmbiguous,
}

func EmailTrackerOutcomes() []string {
	return append([]string(nil), emailTrackerOutcomes...)
}
