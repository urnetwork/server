// Presented tokens past their expiration or without a registered claim,
// counted by where they are presented and by what the check of the token's
// client answers. The parse's own counter
// (urnetwork_auth_jwt_legacy_accepts_total) is before that check and at every
// parse, so a request that parses its token twice, or one whose client is
// gone, is in it as well.
package session

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// What makes a token old, with the auth.yml gate that decides about it. A
// token can be old in more than one way, and each is counted.
type OldTokenCondition string

const (
	// past its expiration and the clock leeway: reject_expired
	OldTokenExpired OldTokenCondition = "expired"
	// without an expiration: reject_missing_expiration
	OldTokenMissingExpiration OldTokenCondition = "missing_expiration"
	// without another registered claim: reject_missing_expiration
	OldTokenMissingClaims OldTokenCondition = "missing_claims"
)

var oldTokenConditions = [...]OldTokenCondition{OldTokenExpired, OldTokenMissingExpiration, OldTokenMissingClaims}

// Where a token is presented.
type OldTokenPlace string

const (
	// connect's front, which reads the token of a request to choose its rate
	// limit and never asks about its client
	OldTokenPlaceFront OldTokenPlace = "front"
	// a request a ClientSession authenticates, once per request
	OldTokenPlaceApi OldTokenPlace = "api"
	// the sign-in of a connection, once per connection
	OldTokenPlaceConnection OldTokenPlace = "connection"
	// /auth/verify, which serves signed-out callers and takes one whose token
	// the parse refuses as signed out; once per try, by the read that chooses
	// the try's network budget
	OldTokenPlaceVerify OldTokenPlace = "verify"
)

var oldTokenPlaces = [...]OldTokenPlace{OldTokenPlaceFront, OldTokenPlaceApi, OldTokenPlaceConnection, OldTokenPlaceVerify}

type OldTokenOutcome string

const (
	OldTokenAccepted OldTokenOutcome = "accepted"
	OldTokenRefused  OldTokenOutcome = "refused"
	// no answer about the token's client: it was not asked for, or the store
	// did not give one
	OldTokenUnchecked OldTokenOutcome = "unchecked"
)

var oldTokenOutcomes = [...]OldTokenOutcome{OldTokenAccepted, OldTokenRefused, OldTokenUnchecked}

var oldTokenCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "auth",
	Name:      "old_tokens_total",
	Help:      "Presented tokens past their expiration or without a registered claim, by condition (expired, missing_expiration, missing_claims: a token in more than one is counted in each), credential kind (network or client), place (front: read for the rate limit; api: a request's sign-in; connection: a connection's sign-in; verify: read by /auth/verify, which needs no sign-in) and outcome of the check of the token's client (accepted, refused, or unchecked: not asked or not answered)",
}, []string{"condition", "kind", "place", "outcome"})

// A lease notices that its token has expired at its next recheck.
var oldTokenConnections = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "auth",
	Name:      "old_token_connections",
	Help:      "Open connections whose token is past its expiration or without a registered claim, by condition (expired, missing_expiration, missing_claims: a connection in more than one is counted in each); a token that expires on an open connection is counted from the connection's next recheck",
}, []string{"condition"})

func init() {
	for _, condition := range oldTokenConditions {
		oldTokenConnections.WithLabelValues(string(condition))
		for _, kind := range []AuthCredentialKind{AuthCredentialNetwork, AuthCredentialClient} {
			for _, place := range oldTokenPlaces {
				for _, outcome := range oldTokenOutcomes {
					oldTokenCounter.WithLabelValues(string(condition), string(kind), string(place), string(outcome))
				}
			}
		}
	}
	prometheus.MustRegister(oldTokenCounter, oldTokenConnections)
}

// Whether byJwt, which passed the parse, is in condition at now.
func oldTokenIn(condition OldTokenCondition, byJwt *ByJwt, now time.Time) bool {
	switch condition {
	case OldTokenExpired:
		return byJwt.ExpiresAt != nil && now.After(byJwt.ExpiresAt.Time.Add(DefaultByJwtSettings().ClockLeeway))
	case OldTokenMissingExpiration:
		return byJwt.ExpiresAt == nil
	case OldTokenMissingClaims:
		return byJwtMissesClaims(byJwt)
	default:
		return false
	}
}

// Whether byJwt lacks a registered claim, its expiration aside. Together with
// a claim of a wrong value, which the parse refuses in every mode, this is what
// reject_missing_expiration refuses besides a missing expiration.
func byJwtMissesClaims(byJwt *ByJwt) bool {
	return byJwt.Issuer == "" || len(byJwt.Audience) == 0 || byJwt.Subject == "" ||
		byJwt.IssuedAt == nil || byJwt.NotBefore == nil ||
		byJwt.ID == "" || byJwt.CreateTime.IsZero()
}

// Counts a token that passed the parse, once per presentation, by the outcome
// of the check of its client. A token that is not old counts nothing.
func CountOldToken(byJwt *ByJwt, place OldTokenPlace, outcome OldTokenOutcome) {
	now := server.NowUtc()
	for _, condition := range oldTokenConditions {
		if oldTokenIn(condition, byJwt, now) {
			oldTokenCounter.WithLabelValues(string(condition), string(authCredentialKind(byJwt)), string(place), string(outcome)).Inc()
		}
	}
}

// The outcome a check of a token's client answered with err.
func oldTokenOutcome(err error) OldTokenOutcome {
	switch {
	case err == nil:
		return OldTokenAccepted
	case authorizationRejectionDefinitive(err):
		return OldTokenRefused
	default:
		return OldTokenUnchecked
	}
}

// The conditions an open connection is counted in. Its owner synchronizes it.
type oldTokenConnection struct {
	counted [len(oldTokenConditions)]bool
}

// Counts the connection in each condition its token has come into by now.
func (self *oldTokenConnection) observe(byJwt *ByJwt, now time.Time) {
	for i, condition := range oldTokenConditions {
		if !self.counted[i] && oldTokenIn(condition, byJwt, now) {
			self.counted[i] = true
			oldTokenConnections.WithLabelValues(string(condition)).Inc()
		}
	}
}

// Takes the connection out of each condition it is counted in.
func (self *oldTokenConnection) end() {
	for i, condition := range oldTokenConditions {
		if self.counted[i] {
			self.counted[i] = false
			oldTokenConnections.WithLabelValues(string(condition)).Dec()
		}
	}
}
