// The count of tokens verified in full by the app that presented them, so the
// owner can count who does not swap a classical token (ECDSA or RSA) for an
// HS512 one before setting the classical stop date (PQ plan G3,
// session/TOKEN-HS512.md). A classical token past the half of its lifetime,
// expired or without an expiration, long after the keyring signs HS512, is held
// by an app that does not refresh it.
//
// A token is counted where urnetwork_auth_jwt_key_verifications_total counts
// it, when its signature is verified in full: a token the verified claims cache
// answers is not counted again, so one a process sees often counts about once
// per cache age. An expired token, or one without an expiration, is never
// cached (by_jwt_verified_cache.go) and counts on every request.
//
// Every label is a closed set whatever a client sends, and none carries an
// address, a name or an id. A process holds at most the keyring's
// appVerificationMaxSeries label sets: past them, a new one is counted under
// version and platform other.
//
// Safe for concurrent use.
package session

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// Where a token is in its lifetime when it is verified.
type AuthTokenAge string

const (
	// before the half of its lifetime: an app that refreshes renews it between
	// 40% and 50% of the lifetime
	AuthTokenAgeFresh AuthTokenAge = "fresh"
	// past the half of its lifetime and not expired: its app did not refresh it
	// at its point
	AuthTokenAgePastHalf AuthTokenAge = "past_half"
	// past its expiration, accepted while reject_expired is off
	AuthTokenAgeExpired AuthTokenAge = "expired"
	// without an expiration, minted before the claims hardening, accepted while
	// reject_missing_expiration is off
	AuthTokenAgeNoExpiry AuthTokenAge = "no_expiry"
)

// the platform label of a declared device type that is none of ours, and of
// the label sets past the limit
const (
	appVerificationPlatformUnknown = "unknown"
	appVerificationPlatformOther   = "other"
)

var authAppVerificationCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "jwt_app_verifications_total",
		Help:      "Tokens whose signature was verified in full, by signing algorithm, by age (fresh: before half its lifetime; past_half: past it, not expired; expired; no_expiry), by credential kind, and by the presenting app's version (its release day for the newest 62 days, else its month; unknown; other) and platform (android, ios, macos, windows, linux, web, cli, server, unknown); version and platform other past a process's label set limit",
	},
	[]string{"algorithm", "age", "kind", "version", "platform"},
)

func init() {
	prometheus.MustRegister(authAppVerificationCounter)
}

// The age of byJwt at now. A token with an expiration but no issue time (minted
// between the expiration's arrival and the claims hardening) is dated a full
// lifetime before its expiration.
func byJwtAge(byJwt *ByJwt, now time.Time) AuthTokenAge {
	if byJwt.ExpiresAt == nil {
		return AuthTokenAgeNoExpiry
	}
	settings := DefaultByJwtSettings()
	expireTime := byJwt.ExpiresAt.Time
	if now.After(expireTime.Add(settings.ClockLeeway)) {
		return AuthTokenAgeExpired
	}
	issueTime := expireTime.Add(-settings.Expiry)
	if byJwt.IssuedAt != nil {
		issueTime = byJwt.IssuedAt.Time
	}
	if !now.Before(issueTime.Add(expireTime.Sub(issueTime) / 2)) {
		return AuthTokenAgePastHalf
	}
	return AuthTokenAgeFresh
}

// The platform label of a declared device type (ClientInfo.DeviceType).
func appVerificationPlatformLabel(deviceType string) string {
	switch deviceType {
	case "android", "ios", "macos", "windows", "linux", "web", "cli", "server":
		return deviceType
	default:
		return appVerificationPlatformUnknown
	}
}

// Counts verifications under at most maxSeries label sets.
type byJwtAppVerificationCounts struct {
	counter   *prometheus.CounterVec
	maxSeries int

	stateLock sync.Mutex
	labelSets map[[5]string]bool
}

func newByJwtAppVerificationCounts(counter *prometheus.CounterVec, maxSeries int) *byJwtAppVerificationCounts {
	return &byJwtAppVerificationCounts{
		counter:   counter,
		maxSeries: maxSeries,
		labelSets: map[[5]string]bool{},
	}
}

// Counts one token verified in full at now.
func (self *byJwtAppVerificationCounts) count(algorithm string, age AuthTokenAge, kind AuthCredentialKind, clientInfo ClientInfo, now time.Time) {
	labelSet := [5]string{
		algorithm,
		string(age),
		string(kind),
		server.AppVersionLabel(clientInfo.AppVersion, now),
		appVerificationPlatformLabel(clientInfo.DeviceType),
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.labelSets[labelSet] && self.maxSeries <= len(self.labelSets) {
			// the folded sets are few, and always have room
			labelSet[3] = server.AppVersionLabelOther
			labelSet[4] = appVerificationPlatformOther
		}
		self.labelSets[labelSet] = true
	}()
	self.counter.WithLabelValues(labelSet[:]...).Inc()
}

type verificationClientInfoContextKey struct{}

// Returns ctx carrying where the client info of a token verified under it comes
// from, for urnetwork_auth_jwt_app_verifications_total. clientInfo is called
// only when a token is verified in full, so a caller can parse a header lazily.
// Under a ctx without it, a request's ClientSession gives the info, else it is
// unknown.
func WithVerificationClientInfo(ctx context.Context, clientInfo func() ClientInfo) context.Context {
	return context.WithValue(ctx, verificationClientInfoContextKey{}, clientInfo)
}

// The client info a token verified under ctx is counted by (see
// WithVerificationClientInfo).
func verificationClientInfo(ctx context.Context) ClientInfo {
	if clientInfo, ok := ctx.Value(verificationClientInfoContextKey{}).(func() ClientInfo); ok && clientInfo != nil {
		return clientInfo()
	}
	if clientSession, ok := ctx.Value(clientObservationContextKey{}).(*ClientSession); ok {
		return clientSession.ClientInfo
	}
	return UnknownClientInfo()
}
