// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"errors"
	"fmt"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/model"
)

// The intake count of POST /client/events (ClientEventsSend). A refusal is
// final and answered with 200 and the event in `rejected`, so a client never
// resends it and nothing outside the server sees it: the Windows app's every
// event was refused for weeks (its locale was a semicolon list of languages,
// fixed in a026477fc) and looked the same as a quiet platform. Every event a
// batch carries is counted once its fate is known, by platform, name, outcome
// and, for an event that is not stored, the reason class.
//
// The labels are closed sets whatever a client sends: a platform outside
// model.EventPlatforms and a name outside the client event schema (unknown,
// or written by the server) read "unknown", and a reason is one of the
// clientEventReason* classes, never a message. Series start at a process's
// first count of their labels: the dashboard and the alert rules read a
// series that began inside their window whole.

var onboardingClientEventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "onboarding",
	Name:      "client_events_total",
	Help:      "Client events received by POST /client/events, by platform and name (unknown outside the schema), outcome (accepted: stored; deduplicated: accepted but already stored once for the network; excluded: accepted but not stored, a welcome offer decision of a network the offer's country rule refuses; rejected: refused for good, answered in the rejected list; failed: not stored, the client resends) and reason (none, or the class of an exclusion, rejection or failure).",
}, []string{"platform", "name", "outcome", "reason"})

func init() {
	prometheus.MustRegister(onboardingClientEventsTotal)
}

// Outcomes.
const (
	clientEventOutcomeAccepted     = "accepted"
	clientEventOutcomeDeduplicated = "deduplicated"
	// accepted and not stored: the client does not resend it
	clientEventOutcomeExcluded = "excluded"
	clientEventOutcomeRejected = "rejected"
	clientEventOutcomeFailed   = "failed"
)

// Reason classes. none for a stored or deduplicated event; an exclusion is
// offer_country (the welcome offer decision of a network the offer's country
// rule refuses, welcomeOfferCountryAllowed); a rejection is one of
// missing_event through bad_session; a failure is store (the batch could not
// be stored), rate_limit (the caller's budget, a 429) or batch_size (more
// than ClientEventSettings.MaxEventsPerCall, a 400).
const (
	clientEventReasonNone          = "none"
	clientEventReasonOfferCountry  = "offer_country"
	clientEventReasonMissingEvent  = "missing_event"
	clientEventReasonUnknownName   = "unknown_name"
	clientEventReasonServerOnly    = "server_only"
	clientEventReasonBadProp       = "bad_prop"
	clientEventReasonBadPlatform   = "bad_platform"
	clientEventReasonBadAppVersion = "bad_app_version"
	clientEventReasonBadLocale     = "bad_locale"
	clientEventReasonBadSession    = "bad_session"
	clientEventReasonStore         = "store"
	clientEventReasonRateLimit     = "rate_limit"
	clientEventReasonBatchSize     = "batch_size"
)

// The label of a platform or name outside the closed sets.
const clientEventLabelUnknown = "unknown"

// One event's refusal with its reason class. Its message is what the batch
// answer lists for the event.
type clientEventRefusal struct {
	reason  string
	message string
}

func (self *clientEventRefusal) Error() string {
	return self.message
}

// A refusal of reason, with the message format formats.
func clientEventRefused(reason string, format string, args ...any) error {
	return &clientEventRefusal{reason: reason, message: fmt.Sprintf(format, args...)}
}

// Classes a schema refusal of the named event: the name is not in the
// schema, the server writes it, or (any other refusal) a prop is unknown,
// missing or ill-typed.
func clientEventSchemaRefused(name string, err error) error {
	reason := clientEventReasonBadProp
	switch spec := model.EventSpecFor(name); {
	case spec == nil:
		reason = clientEventReasonUnknownName
	case spec.ServerOnly:
		reason = clientEventReasonServerOnly
	}
	return &clientEventRefusal{reason: reason, message: err.Error()}
}

// The reason class of a refused event's error; bad_prop for an error that
// carries none.
func clientEventRefusalReason(err error) string {
	var refusal *clientEventRefusal
	if errors.As(err, &refusal) {
		return refusal.reason
	}
	return clientEventReasonBadProp
}

// The platform label of a sent platform, as normalizeClientEvent reads it.
func clientEventPlatformLabel(platform string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	for _, allowed := range model.EventPlatforms {
		if platform == allowed {
			return platform
		}
	}
	return clientEventLabelUnknown
}

// The name label of a sent name: a name the schema accepts from a client,
// else unknown.
func clientEventNameLabel(name string) string {
	if spec := model.EventSpecFor(name); spec != nil && !spec.ServerOnly {
		return name
	}
	return clientEventLabelUnknown
}

type clientEventIntakeKey struct {
	platform string
	name     string
	outcome  string
	reason   string
}

// One batch's tally. It is published once the batch's fate is known
// (record), so a batch whose store fails counts its events failed, not
// accepted. Not safe for concurrent use: one per call.
type clientEventIntake struct {
	clientEvents []*ClientEvent
	outcomeKeys  []clientEventIntakeKey
}

// A tally for the batch clientEvents.
func newClientEventIntake(clientEvents []*ClientEvent) *clientEventIntake {
	return &clientEventIntake{
		clientEvents: clientEvents,
		outcomeKeys:  make([]clientEventIntakeKey, 0, len(clientEvents)),
	}
}

// Notes the outcome of one event of the batch (nil for a missing one).
func (self *clientEventIntake) add(clientEvent *ClientEvent, outcome string, reason string) {
	key := clientEventIntakeKey{
		platform: clientEventLabelUnknown,
		name:     clientEventLabelUnknown,
		outcome:  outcome,
		reason:   reason,
	}
	if clientEvent != nil {
		key.platform = clientEventPlatformLabel(clientEvent.Platform)
		key.name = clientEventNameLabel(clientEvent.Name)
	}
	self.outcomeKeys = append(self.outcomeKeys, key)
}

// Publishes the noted outcomes.
func (self *clientEventIntake) record() {
	keyCounts := map[clientEventIntakeKey]int{}
	for _, key := range self.outcomeKeys {
		keyCounts[key] += 1
	}
	for key, count := range keyCounts {
		onboardingClientEventsTotal.WithLabelValues(key.platform, key.name, key.outcome, key.reason).Add(float64(count))
	}
}

// Publishes every event of the batch as failed for reason, whatever was
// noted: nothing of the batch was stored, and the client resends it.
func (self *clientEventIntake) recordFailed(reason string) {
	self.outcomeKeys = self.outcomeKeys[:0]
	for _, clientEvent := range self.clientEvents {
		self.add(clientEvent, clientEventOutcomeFailed, reason)
	}
	self.record()
}
