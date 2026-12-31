// Provider intent: a top-level client that declares on its connection that it
// provides publicly (the H1 `X-UR-Provide-Intent: 1` header, or
// `Auth.provide_intent` on frame-authenticated transports) is judged as a
// provider instead of counted toward the network's concurrent client limit.
//
// Each client gets one qualification attempt per allowance. An attempt starts
// with a grace in which the client is exempt from the limit. The grace closes
// only once at least one egress probe has been attempted, so a broken probe
// system extends it rather than failing providers. One failed probe does not
// fail a trial either (ProviderIntentSettings.ProbeMinimum): a good
// provider fails a single probe often enough, and one the prober reaches late
// has had no other, so its grace is extended for the next. The first pass
// qualifies. A turn the probe itself
// missed (providerUrlProbeMissClasses: its run never started, nothing could
// be measured on the local path, its ingest failed, or a run guard held it
// back) is no attempt, so a probe fault on one prober host neither closes a
// grace nor fails a re-check, and never turns the limit on a provider whose
// kicks would then cost it the serving reliability floor. At the end of the
// grace the client qualifies when it is a registered public provider with a
// passing egress probe in the grace, and passes the 12 hour reliability floor
// once it has that much history. A qualified client is re-checked every probe
// refresh. A re-check that finds a failed probe and too few to fail on, as a
// trial does, is extended once (ProviderIntentSettings.RecheckExtendTimeout):
// the client stays qualified for that time, and the extended re-check, which
// keeps the first one's evidence window, passes only on a passing probe.
// A client that fails holds a normal client slot when one is free, otherwise it
// is over the limit and the connection kicks it while enforcement is on.
//
// Where the runtime control allows it (provider_failed_exempt_control.go), a
// failed client is exempt instead while it is one of the first
// providerIntentFailedExemptPerAddressGroup failed clients of its network in
// its address group (the /29 network of its IPv4 address, the /56 of its IPv6
// one); past them it takes the normal slot decision. The control names connect
// groups and a share of the address groups, and the connect group of the
// client's latest intent connection decides. Failed clients share the uplink
// and the resolvers of their site with its other providers, so the address
// group bounds what they add there, while a household's few providers that fail
// together all stay connected.
//
// A client whose trials keep failing at the DNS step waits longer before each
// next one (ProviderIntentSettings): every measured URL probe of the trial
// failed resolving its URL's name through the provider (dial_dns or
// request_dns_timeout, before any destination answered) and none passed. The
// first such trial waits the allowance, as any failed trial does, the next 24
// hours, and every later one 72 hours, spread so clients that failed together
// re-trial apart. Such a client cannot resolve names through its own resolver
// and fails every trial the same way, yet each trial claims probe turns ahead
// of the fleet for its hour: on 2026-12-13 a fleet of about fourteen thousand
// of them re-trialed together every eight hours, and each wave drove the
// probes' DNS timeouts up for every network and held back a third of the
// admitted providers for hours. A pass since the client's latest attempt, a
// trial that failed at another step, a qualification and a connection with
// another app version (the host changed) each end the run; a fixed client
// passes at its next trial, at most 72 hours away. The URL common-mode guard
// holds a DNS failure that is the platform's back as a probe miss, which is
// no attempt, so the platform's own DNS faults never back a client off. The
// run lives in the client's record, which is kept through its wait.
//
// Being turned away by the limit never counts against a client's reliability
// floor. A kicked client holds off for its back-off and has no reliability
// blocks meanwhile, which the 12 hour score counts as unreliable time: judged on
// that score, a provider held off for its allowance fails its next attempt on
// reliability, is held off again, and never qualifies while its network stays
// at the limit. The state keeps the spans in which the limit turned the client
// away (each turn-away holds it for its back-off), and the floor judges the
// score over the rest of the window. Probes and the client's own time are
// judged as before, so an untested or unreliable provider stays held.
//
// An outage of the provider's own is left out of the window in the same way, for
// a client whose last judgment before it was a pass, and once in seven days
// (provider_intent_outage.go). A client that had failed gets nothing from it.
//
// The state lives in redis under the network's peer hash tag, next to the
// connected zsets it is counted against, so one script can decide a slot
// atomically: a failed client's exemption against its address group's entries
// (providerIntentGroupKey), and its normal slot against the network's count.
// Connections refresh a presence entry while they declare intent: exemption
// needs both an exempt status and a live intent connection, so a client that
// reconnects without intent counts as a normal client again, and a failed
// client's exemption in its group ends with its last intent connection. The
// taskworker check (controller.ProviderIntentCheck) is the only writer of
// qualification outcomes and runs only while the client is present.
package model

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	mathrand "math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/qualityprobe/egresshealth"
)

// the qualification state of one intent client
type ProviderIntentStatus string

const (
	// in the qualification grace, exempt from the client limit
	ProviderIntentStatusPending ProviderIntentStatus = "pending"
	// qualified as a public provider, exempt and re-checked every refresh
	ProviderIntentStatusQualified ProviderIntentStatus = "qualified"
	// failed qualification and admitted: it holds a normal client slot, or
	// with GroupExempt one of its address group's failed exemptions
	ProviderIntentStatusNormal ProviderIntentStatus = "normal"
	// failed qualification with no normal slot free. While enforcement is on
	// the connection disconnects the client with the client limit close.
	ProviderIntentStatusOverLimit ProviderIntentStatus = "over_limit"
)

// Failed qualification within the current attempt allowance.
func (self ProviderIntentStatus) Failed() bool {
	return self == ProviderIntentStatusNormal || self == ProviderIntentStatusOverLimit
}

// How many failed clients of one network one address group keeps exempt from
// the client limit at once. Past them a failed client takes the normal slot
// decision. Two keeps a site's one or two failed clients connected and leaves
// the group room for the trials of its other clients, which are exempt in their
// grace.
const providerIntentFailedExemptPerAddressGroup = 2

// The failed providers' exemptions per address group, for the tests of other
// packages.
func Testing_ProviderIntentFailedExemptPerAddressGroup() int {
	return providerIntentFailedExemptPerAddressGroup
}

// The most entries of an address group one decision examines. A group holds
// at most providerIntentFailedExemptPerAddressGroup live entries and the
// entries of clients that left it since its last decision, which each decision
// removes as it passes them, so a decision past the limit finds the group full
// and grants nothing.
const providerIntentGroupScanLimit = 64

// The record token of a failed client exempt in its address group. Records
// lead with the token the redis scripts judge the exemption by
// (intent_exempt_until): the status, or this token for a failed client with
// GroupExempt. Its json keeps the normal status, so a release without address
// groups reads the client as failed with a normal slot and decides its slot
// again at its next connection.
const providerIntentGroupExemptToken = "failed_exempt"

// How many probes a trial or a re-check needs before it may fail for want of a
// pass, how long a re-check waits for them, and how long a client that failed
// qualification waits before it may start its next attempt. Every decision of
// one call reads one instance, which is never changed once made.
type ProviderIntentSettings struct {
	// The fewest attempted egress probes on which a trial, or a re-check of a
	// qualified provider, may fail because none passed. With fewer, a trial is
	// extended (ProviderIntentGraceExtendTimeout) until it has them, and a
	// re-check is extended once (RecheckExtendTimeout), unless a pass could not
	// qualify the client anyway: it is no public provider, or it is under the
	// reliability floor. One or less judges both on their first probe. Without
	// any probe a trial is always extended, and a re-check passes.
	ProbeMinimum int
	// How long a re-check with a failed probe, and fewer than ProbeMinimum,
	// waits for another. An eligible provider is probed about every
	// ProviderUrlProbeRenewalSpacing (24 minutes), or sooner. Must be positive.
	RecheckExtendTimeout time.Duration
	// The wait from the start of a failed attempt, or of a failed re-check, to
	// the client's next attempt: one qualification attempt per allowance. A
	// record is kept at least this long past its last write. Must be positive.
	AttemptAllowance time.Duration
	// The waits after the second, third and later trials in a row whose every
	// measured URL probe failed at the DNS step with none passing; the first
	// such trial waits AttemptAllowance, as any failed trial does. The last
	// wait repeats, so it is the cap, and it bounds how long a client whose
	// DNS was fixed waits for the trial it then passes. 24 and 72 hours are the
	// owner's steps (2026-12-13): eight hours, then a day, then three days, so
	// a fleet that cannot resolve re-trials a ninth as often as every eight
	// hours. A wait under AttemptAllowance is AttemptAllowance; empty keeps
	// every wait at AttemptAllowance.
	DnsFailureBackoffs []time.Duration
	// The largest share taken off a DNS back-off wait, by a fraction hashed
	// from the attempt's start, so clients that failed together re-trial spread
	// over the last part of their wait instead of at once, and none waits
	// longer than its step. A quarter spreads a fleet over the last 18 of its
	// 72 hours: fourteen thousand trials come about eight hundred an hour, not
	// all in one. A wait is never shortened below AttemptAllowance. Zero or
	// less keeps every wait whole; above 1 counts as 1.
	DnsFailureBackoffSpread float64
}

// Two probes before a trial or a re-check may fail for want of a pass, and half
// an hour for a re-check to get its second. The allowance of eight hours, then
// 24 and 72 hours after DNS-only trials in a row, each spread over its last
// quarter.
func DefaultProviderIntentSettings() *ProviderIntentSettings {
	return &ProviderIntentSettings{
		ProbeMinimum:            2,
		RecheckExtendTimeout:    30 * time.Minute,
		AttemptAllowance:        8 * time.Hour,
		DnsFailureBackoffs:      []time.Duration{24 * time.Hour, 72 * time.Hour},
		DnsFailureBackoffSpread: 0.25,
	}
}

// The wait after an attempt that ended a run of `dnsFailureCount` DNS-only
// trials in a row (zero for any other failure): AttemptAllowance, or from the
// second such trial on its DNS back-off step less its spread, never under
// AttemptAllowance.
func (self *ProviderIntentSettings) retryWait(dnsFailureCount int, attemptTime time.Time) time.Duration {
	if dnsFailureCount < 2 || len(self.DnsFailureBackoffs) == 0 {
		return self.AttemptAllowance
	}
	wait := self.DnsFailureBackoffs[min(dnsFailureCount-2, len(self.DnsFailureBackoffs)-1)]
	if spread := min(self.DnsFailureBackoffSpread, 1); 0 < spread {
		wait -= time.Duration(float64(wait) * spread * providerIntentDnsBackoffFraction(attemptTime))
	}
	return max(self.AttemptAllowance, wait)
}

// A fraction in [0, 1] hashed from an attempt's start, which differs between
// clients to the nanosecond: stable for the attempt, and spread over the
// clients of a fleet that failed together.
func providerIntentDnsBackoffFraction(attemptTime time.Time) float64 {
	var startBytes [8]byte
	binary.LittleEndian.PutUint64(startBytes[:], uint64(attemptTime.UnixNano()))
	hash := fnv.New64a()
	hash.Write(startBytes[:])
	return float64(hash.Sum64()%10001) / 10000
}

// 0.25 of the probe refresh: the time a new intent provider has to qualify
const providerIntentGraceTimeout = ProviderEgressProbeRefreshAge / 4

// a qualified provider is re-checked at each probe refresh
const providerIntentRecheckTimeout = ProviderEgressProbeRefreshAge

// How often a pending attempt is checked while it waits: in the grace until its
// probe cycle is admitted (each check renews the probe priority, which admits
// the cycle once the provider's location is ready), and after the grace until
// enough probes were attempted to judge it. Each check makes the probe cycle
// due again, so the next probe normally comes within one timeout.
const ProviderIntentGraceExtendTimeout = 15 * time.Minute

// The reliability floor applies once a client has existed this long, so the
// lookback it is judged on is fully covered by the client's own history.
const providerIntentReliabilityHistory = 12 * time.Hour

// the lookback index of the 12 hour reliability window in `ClientLookbacks`
const providerIntentReliabilityLookbackIndex = 2

// How long one turn-away by the limit holds a client off. The client holds off
// 15 minutes plus up to 5 minutes of jitter (connect ClientLimitBackoffTimeout
// and ClientLimitBackoffJitter), then dials again; 5 more minutes cover the
// redial, so the turn-aways of a client that keeps dialing join into one hold.
// A hold ends early when a connection of the client is admitted.
const providerIntentLimitHoldTimeout = 25 * time.Minute

// A hold is kept this long past its end: the 12 hour reliability window, and
// margin for a score window that ends behind the check.
const providerIntentLimitHoldRetention = providerIntentReliabilityHistory + ProviderEgressProbeRefreshAge

// The most holds a state keeps; the oldest go first. Dropping a hold only
// counts its time against the client again.
const providerIntentLimitHoldMaxCount = 32

const (
	providerIntentMutationMaxAttempts = 8
	providerIntentMutationRetryDelay  = 5 * time.Millisecond
)

// a bounded prune per mutation keeps every script call small
const providerIntentPruneLimit = 256

var providerIntentAttemptsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_intent_attempts_total",
	Help: "Provider intent qualification events by a fixed event class",
}, []string{"event"})

var providerIntentSlotDecisionsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_intent_slot_decisions_total",
	Help: "Slot decisions for intent clients that failed qualification (exempt in their address group, a normal slot, or over the limit), enforced or computed in shadow mode (shadow decisions sampled 1 in 64)",
}, []string{"decision", "mode"})

// the `decision` label values of urnetwork_provider_intent_slot_decisions_total
const (
	providerIntentSlotDecisionGroupExempt = "group_exempt"
	providerIntentSlotDecisionNormalSlot  = "normal_slot"
	providerIntentSlotDecisionOverLimit   = "over_limit"
)

// Every label value is exported from the start, so a rate is defined before
// the first event.
func init() {
	for _, event := range []string{
		providerIntentEventStarted,
		providerIntentEventQualified,
		providerIntentEventFailed,
		providerIntentEventGraceExtended,
		providerIntentEventProbeAwaited,
		providerIntentEventRecheckPassed,
		providerIntentEventRecheckExtended,
		providerIntentEventRecheckFailed,
		providerIntentEventStopped,
		providerIntentEventHoldExcused,
		providerIntentEventOutageExcused,
		providerIntentEventOutageAwaited,
		providerIntentEventFailedDns,
		providerIntentEventDnsBackedOff,
		providerIntentEventDnsBackoffPassed,
		providerIntentEventDnsBackoffAppVersion,
	} {
		providerIntentAttemptsCounter.WithLabelValues(event)
	}
	for _, decision := range []string{providerIntentSlotDecisionGroupExempt, providerIntentSlotDecisionNormalSlot, providerIntentSlotDecisionOverLimit} {
		for _, mode := range []string{"enforced", "shadow"} {
			providerIntentSlotDecisionsCounter.WithLabelValues(decision, mode)
		}
	}
	prometheus.MustRegister(providerIntentAttemptsCounter, providerIntentSlotDecisionsCounter)
}

// the `event` label values of urnetwork_provider_intent_attempts_total
const (
	providerIntentEventStarted   = "started"
	providerIntentEventQualified = "qualified"
	providerIntentEventFailed    = "failed"
	// a trial past its grace that no probe has reached: many at once are the
	// sign of a probe fault
	providerIntentEventGraceExtended = "grace_extended"
	// a trial past its grace with fewer failed probes than it may fail on, which
	// waits for the next one
	providerIntentEventProbeAwaited  = "probe_awaited"
	providerIntentEventRecheckPassed = "recheck_passed"
	// a re-check with fewer failed probes than it may fail on, which waits once
	// for the next one
	providerIntentEventRecheckExtended = "recheck_extended"
	providerIntentEventRecheckFailed   = "recheck_failed"
	providerIntentEventStopped         = "stopped"
	// a judgment passed the reliability floor that the score alone would have
	// failed, because the limit's holds were taken out of its window
	providerIntentEventHoldExcused = "hold_excused"
	// a judgment passed the reliability floor only because an outage was taken
	// out of its window: a use of the rule, or a later judgment of the same use
	// (provider_intent_outage.go)
	providerIntentEventOutageExcused = "outage_excused"
	// a trial after an outage whose checks passed waits for enough time to judge
	// the floor on
	providerIntentEventOutageAwaited = "outage_awaited"
	// a failed trial whose every measured URL probe failed at the DNS step,
	// counted as failed as well
	providerIntentEventFailedDns = "failed_dns"
	// a failed_dns trial after another in a row: the client's next attempt
	// waits longer than the allowance (ProviderIntentSettings.DnsFailureBackoffs)
	providerIntentEventDnsBackedOff = "dns_backed_off"
	// a run of DNS-only trials ended by a pass since the client's attempt
	providerIntentEventDnsBackoffPassed = "dns_backoff_passed"
	// a run of DNS-only trials ended by a connection with another app version
	providerIntentEventDnsBackoffAppVersion = "dns_backoff_app_version"
)

// While enforcement is dark a normal slot decision only feeds
// providerIntentSlotDecisionsCounter, yet deciding one walks every live member
// of the network's registries (count_clients). A reconnect wave of a large
// network then saturates the network's redis node, and every key on it stalls.
// Shadow decisions are sampled, one in providerIntentShadowSampleRate; with
// enforcement on every decision is made.
const providerIntentShadowSampleRate = 64

// Draws one shadow sample. A seam for deterministic tests.
var providerIntentShadowSampled = func() bool {
	return mathrand.IntN(providerIntentShadowSampleRate) == 0
}

// Reports whether a failed client's normal slot is decided now.
func providerIntentDecideSlotNow() bool {
	return Pro().EnforceConcurrentClients || providerIntentShadowSampled()
}

// Shadow while enforce_concurrent_clients is false: decisions are computed and
// counted, and nothing is refused or kicked.
func providerIntentEnforcementMode() string {
	if Pro().EnforceConcurrentClients {
		return "enforced"
	}
	return "shadow"
}

// The qualification state of one client. Times are UTC.
type ProviderIntentState struct {
	Status ProviderIntentStatus `json:"status"`
	// the start of the latest attempt, or the latest re-check that failed (for
	// an extended one, RecheckTime). A new attempt is allowed one allowance
	// after it, or after a DNS back-off.
	AttemptTime time.Time `json:"attempt_time"`
	// the end of the latest attempt's grace
	GraceEndTime time.Time `json:"grace_end_time"`
	// the next time the check task evaluates the state
	CheckTime time.Time `json:"check_time"`
	// When a qualified client's re-check found too few probes to fail on and was
	// extended to CheckTime; zero when no re-check is extended. The extended
	// re-check judges the window of the first one up to its own time, and is not
	// extended again. A record written by a release without it reads as none, and
	// that release drops it on its next write.
	RecheckTime time.Time `json:"recheck_time,omitzero"`
	// The spans in which the limit turned the client away, oldest first and
	// disjoint, kept while a reliability window can reach them. Every state the
	// client moves to carries them. A record written by a release without them
	// reads as none, and that release drops them on its next write.
	LimitHolds []ProviderIntentLimitHold `json:"limit_holds,omitempty"`
	// How many of the client's latest trials in a row failed at the DNS step
	// alone (every measured URL probe did, none passed): the run its next wait
	// backs off on (ProviderIntentSettings). A pass, a trial that failed at
	// another step, a qualification and a new app version end the run; a new
	// attempt carries it. A record written by a release without it reads as
	// none, and that release drops it on its next write.
	DnsFailureCount int `json:"dns_failure_count,omitempty"`
	// the app version of the client's latest intent connection that reported
	// one, empty when none did
	AppVersion string `json:"app_version,omitempty"`
	// The address group of the client's latest intent connection: the hex of
	// its client address hash (ProviderIntentAddressGroup), empty when none was
	// known. A record written by a release without it reads as none.
	AddressGroup string `json:"address_group,omitempty"`
	// The connect group (WARP_BLOCK) of the client's latest intent connection,
	// empty when it was unknown. The control allows an exemption by it
	// (ProviderFailedExemptControl.Allows).
	ConnectGroup string `json:"connect_group,omitempty"`
	// A failed client exempt from the limit as one of the first
	// providerIntentFailedExemptPerAddressGroup failed clients of its network in
	// AddressGroup. Set only by the slot decision (providerIntentApplyLua),
	// which counts the group's exemptions atomically; a connection from another
	// address group clears it.
	GroupExempt bool `json:"group_exempt,omitempty"`
	// What the failed client's latest judgment failed on, one of the
	// ProviderIntentFailCause* values, empty when it is unknown and for every
	// client that has not failed. For the provider status only: no decision
	// reads it. A record written by a release without it reads as unknown.
	FailCause string `json:"fail_cause,omitempty"`
	// The outages the client came back from, oldest first and disjoint, each noted
	// while its last judgment was a pass, and kept while a reliability window can
	// reach them. Every state the client moves to carries them. Noted is not
	// excused: see provider_intent_outage.go, also for the next three fields.
	Outages []ProviderIntentOutage `json:"outages,omitempty"`
	// The client's last judgment was a pass, for a trial that follows an outage: a
	// qualified status tells it by itself, and a failed judgment clears it. The
	// redis scripts read it from the json (providerIntentPassedBeforeMarker).
	PassedBefore bool `json:"passed_before,omitempty"`
	// the last use of the outage rule: the end of the earliest outage it took out
	// of a judgment's window. Zero for none.
	OutageExcuseTime time.Time `json:"outage_excuse_time,omitzero"`
	// Set by a write that stores the record past its expiry for its outages: from
	// then on the record is in force no more, and only its outages count.
	ExpireTime time.Time `json:"expire_time,omitzero"`
}

// Whether the client is exempt from the client limit by its record: in its
// grace, qualified, or failed and exempt in its address group. The limit
// exempts it while its intent connection is live as well
// (intent_exempt_until).
func (self *ProviderIntentState) Exempt() bool {
	switch self.Status {
	case ProviderIntentStatusPending, ProviderIntentStatusQualified:
		return true
	default:
		return self.groupExempt()
	}
}

// Whether the client failed qualification and is exempt in its address group.
func (self *ProviderIntentState) groupExempt() bool {
	return self.Status == ProviderIntentStatusNormal && self.GroupExempt
}

// A span in which connections of the client were turned away by the limit and
// the client held off for its back-off. Times are UTC.
type ProviderIntentLimitHold struct {
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
}

// Drops the holds that ended before the retention and keeps the newest
// providerIntentLimitHoldMaxCount. Returns nil for no holds. Never changes the
// given slice; states share their holds.
func pruneProviderIntentLimitHolds(holds []ProviderIntentLimitHold, now time.Time) []ProviderIntentLimitHold {
	retainTime := now.Add(-providerIntentLimitHoldRetention)
	var retained []ProviderIntentLimitHold
	for _, hold := range holds {
		if retainTime.Before(hold.EndTime) {
			retained = append(retained, hold)
		}
	}
	if providerIntentLimitHoldMaxCount < len(retained) {
		retained = slices.Clone(retained[len(retained)-providerIntentLimitHoldMaxCount:])
	}
	return retained
}

// The holds after the limit turns the client away at `now`: the client holds
// off for providerIntentLimitHoldTimeout, and a turn-away that overlaps or
// touches a hold continues it.
func providerIntentLimitHoldsTurnedAway(holds []ProviderIntentLimitHold, now time.Time) []ProviderIntentLimitHold {
	turnedAway := ProviderIntentLimitHold{
		StartTime: now,
		EndTime:   now.Add(providerIntentLimitHoldTimeout),
	}
	var next []ProviderIntentLimitHold
	for _, hold := range pruneProviderIntentLimitHolds(holds, now) {
		if hold.EndTime.Before(turnedAway.StartTime) || turnedAway.EndTime.Before(hold.StartTime) {
			next = append(next, hold)
			continue
		}
		if hold.StartTime.Before(turnedAway.StartTime) {
			turnedAway.StartTime = hold.StartTime
		}
		if turnedAway.EndTime.Before(hold.EndTime) {
			turnedAway.EndTime = hold.EndTime
		}
	}
	next = append(next, turnedAway)
	slices.SortFunc(next, func(a ProviderIntentLimitHold, b ProviderIntentLimitHold) int {
		return a.StartTime.Compare(b.StartTime)
	})
	return pruneProviderIntentLimitHolds(next, now)
}

// The holds once a connection of the client is admitted at `now`: no hold
// reaches past the admission, and a hold that starts at or after it (another
// service's clock) is dropped.
func providerIntentLimitHoldsAdmitted(holds []ProviderIntentLimitHold, now time.Time) []ProviderIntentLimitHold {
	var admitted []ProviderIntentLimitHold
	for _, hold := range pruneProviderIntentLimitHolds(holds, now) {
		if !hold.StartTime.Before(now) {
			continue
		}
		if now.Before(hold.EndTime) {
			hold.EndTime = now
		}
		admitted = append(admitted, hold)
	}
	return admitted
}

// The reliability blocks in [minBlockNumber, maxBlockNumber) that a hold covers
// whole. A block the client was partly let in for is not counted.
func providerIntentLimitHeldBlockCount(holds []ProviderIntentLimitHold, minBlockNumber int64, maxBlockNumber int64) (heldBlockCount int64) {
	blockMillis := int64(ReliabilityBlockDuration / time.Millisecond)
	// holds are disjoint and in order; this also guards a double count
	nextBlockNumber := minBlockNumber
	for _, hold := range holds {
		// the first block that starts in the hold, and the first that ends after it
		startBlockNumber := max(nextBlockNumber, (hold.StartTime.UnixMilli()+blockMillis-1)/blockMillis)
		endBlockNumber := min(maxBlockNumber, hold.EndTime.UnixMilli()/blockMillis)
		if startBlockNumber < endBlockNumber {
			heldBlockCount += endBlockNumber - startBlockNumber
			nextBlockNumber = endBlockNumber
		}
	}
	return
}

// When a failed client may start its next attempt: one wait after its latest
// attempt (ProviderIntentSettings.retryWait).
func (self *ProviderIntentState) retryTime(settings *ProviderIntentSettings) time.Time {
	return self.AttemptTime.Add(settings.retryWait(self.DnsFailureCount, self.AttemptTime))
}

// When the qualified client's re-check at `now` began: at `now`, or, when it is
// the extension of an earlier one, at that one.
func (self *ProviderIntentState) recheckStartTime(now time.Time) time.Time {
	if self.RecheckTime.IsZero() {
		return now
	}
	return self.RecheckTime
}

// A new attempt is allowed only for a failed client whose wait has passed.
func (self *ProviderIntentState) attemptAllowed(now time.Time, settings *ProviderIntentSettings) bool {
	return self.Status.Failed() && !now.Before(self.retryTime(settings))
}

// Records keep the status in front of the json so the redis scripts can read it
// without decoding json: the status, or providerIntentGroupExemptToken for a
// failed client exempt in its address group.
func (self *ProviderIntentState) record() string {
	stateJson, err := json.Marshal(self)
	if err != nil {
		panic(err)
	}
	token := string(self.Status)
	if self.groupExempt() {
		token = providerIntentGroupExemptToken
	}
	return fmt.Sprintf("%s %s", token, stateJson)
}

// Returns nil for an empty record.
func parseProviderIntentRecord(record string) (*ProviderIntentState, error) {
	if record == "" {
		return nil, nil
	}
	_, stateJson, ok := strings.Cut(record, " ")
	if !ok {
		return nil, fmt.Errorf("Malformed provider intent record.")
	}
	var state ProviderIntentState
	if err := json.Unmarshal([]byte(stateJson), &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// How long the record is kept after a write: one allowance, and never less than
// the allowance of an attempt or the wait of a failed one, so a failed client
// can neither start a new attempt early nor shed a DNS back-off by staying away
// through it.
func (self *ProviderIntentState) expireTime(now time.Time, settings *ProviderIntentSettings) time.Time {
	expireTime := now.Add(settings.AttemptAllowance)
	keepTime := self.AttemptTime.Add(settings.AttemptAllowance)
	if self.Status.Failed() {
		keepTime = self.retryTime(settings)
	}
	if expireTime.Before(keepTime) {
		expireTime = keepTime
	}
	return expireTime
}

// Starts a new pending attempt at `now`. The first check runs at once so the
// provider is requested probe priority at the start of its grace.
func newProviderIntentAttempt(now time.Time) *ProviderIntentState {
	return &ProviderIntentState{
		Status:       ProviderIntentStatusPending,
		AttemptTime:  now,
		GraceEndTime: now.Add(providerIntentGraceTimeout),
		CheckTime:    now,
	}
}

// The client's next attempt at `now`: it keeps the client's holds, its outages,
// its run of DNS-only trials, its app version, its address group and its connect
// group.
func (self *ProviderIntentState) nextAttempt(now time.Time) *ProviderIntentState {
	next := newProviderIntentAttempt(now)
	next.LimitHolds = self.LimitHolds
	next.Outages = self.Outages
	next.OutageExcuseTime = self.OutageExcuseTime
	next.DnsFailureCount = self.DnsFailureCount
	next.AppVersion = self.AppVersion
	next.AddressGroup = self.AddressGroup
	next.ConnectGroup = self.ConnectGroup
	return next
}

// The state an intent connection starts with: a new attempt when the client
// has none or its wait passed, else the existing state. A new attempt keeps
// the client's holds and its run of DNS-only trials. The connection's app
// version, when it reports one, is recorded. A failed client in a run of
// DNS-only trials that connects with another app version than the one
// recorded ends its run (`versionReset`): the host changed, and may resolve
// now, so it waits only the allowance. An unknown version on either side is no
// change. The connection's address group, when known, is recorded too, and
// the slot decision judges a failed client in the recorded group. A failed
// client exempt in its group keeps that group while another intent connection
// of it is live (`present`, its presence before this connection): the
// connections of one client over IPv4 and IPv6 arrive from two groups, and the
// client holds one exemption, in the group it got it in. Otherwise a
// connection from another group moves the client there, and it leaves its
// exemption in the old one. The connect group is always the connection's.
func nextProviderIntentConnectState(
	state *ProviderIntentState,
	appVersion string,
	addressGroup string,
	connectGroup string,
	present bool,
	now time.Time,
	settings *ProviderIntentSettings,
) (next *ProviderIntentState, started bool, versionReset bool) {
	if state == nil {
		next := newProviderIntentAttempt(now)
		next.AppVersion = appVersion
		next.AddressGroup = addressGroup
		next.ConnectGroup = connectGroup
		return next, true, false
	}
	next = state
	if appVersion != "" && appVersion != state.AppVersion {
		changed := *next
		changed.AppVersion = appVersion
		if state.Status.Failed() && 0 < state.DnsFailureCount && state.AppVersion != "" {
			changed.DnsFailureCount = 0
			versionReset = true
		}
		next = &changed
	}
	if addressGroup != "" && addressGroup != state.AddressGroup && !(state.groupExempt() && present) {
		changed := *next
		changed.AddressGroup = addressGroup
		changed.GroupExempt = false
		next = &changed
	}
	if connectGroup != next.ConnectGroup {
		changed := *next
		changed.ConnectGroup = connectGroup
		next = &changed
	}
	if next.attemptAllowed(now, settings) {
		return next.nextAttempt(now), true, versionReset
	}
	return next, false, versionReset
}

// What the check task learned about one client. Probe and reliability evidence
// covers the window the check asked for.
type providerIntentEvidence struct {
	// provide mode public with provide keys registered
	PublicProvider bool
	// how many egress probes of the client completed in the window, pass or
	// fail: measured outcomes, and turns that ended other than as a probe miss
	// (providerUrlProbeMissClasses). A measured turn counts once.
	ProbeAttemptCount int
	// an egress probe of the client passed in the window
	ProbePassed bool
	// Every measured URL probe outcome of the client in the window, and at
	// least one, failed resolving its URL's name through the provider: its one
	// load ended at the DNS step (egresshealth.DnsFailureStages) before any
	// destination answered, as the URL common-mode guard's DNS failure is. A
	// turn without a measured outcome (a probe miss, or no tunnel) neither
	// makes nor breaks it.
	ProbeDnsFailureOnly bool
	// the client's creation time; zero for a missing client
	ClientCreateTime time.Time
	// the 12 hour reliability weight, nil when the client has no score
	ReliabilityWeight *float64
	// the floor the weight must reach
	ReliabilityMinimum float64
	// the score's valid blocks (its independent score), and its window
	// [min, max) in reliability blocks
	ReliabilityValidBlockCount float64
	ReliabilityMinBlockNumber  int64
	ReliabilityMaxBlockNumber  int64
	// the blocks of the score's window in which the limit held the client off
	ReliabilityHeldBlockCount int64
	// The floor failed and passes without the outages the rule leaves out
	// (judgeOutages), and the use of the rule they belong to.
	OutageExcused    bool
	OutageExcuseTime time.Time
	// the floor failed, and without the outages too few blocks are left to judge
	OutageUnjudged bool
	// with either: the end of the client's latest outage, and whether an egress
	// probe passed since
	OutageReturnTime        time.Time
	OutageReturnProbePassed bool
	// the provider's egress URL probe cycle is admitted, so the probe system
	// will claim it without further checks in the grace
	ProbeCycleReady bool
}

// The reliability floor applies only with enough history: missing history is
// neutral here, though serving holds a provider until its first completed check
// (providerReliabilityUncheckedSql). The floor judges the weight of the blocks
// in which the limit did not hold the client off; a client held off for the
// whole window has no history to judge. A floor that fails so passes when the
// outage rule excuses it.
func (self *providerIntentEvidence) reliabilityPasses(now time.Time) bool {
	if self.ClientCreateTime.IsZero() || now.Sub(self.ClientCreateTime) < providerIntentReliabilityHistory {
		return true
	}
	if self.ReliabilityWeight == nil {
		return true
	}
	weight, judged := self.unheldReliabilityWeight()
	if !judged {
		return true
	}
	return self.ReliabilityMinimum <= weight || self.OutageExcused
}

// Whether the floor passes only because the limit's holds were taken out of the
// window: the score's own weight is under the floor.
func (self *providerIntentEvidence) reliabilityHoldExcused(now time.Time) bool {
	return 0 < self.ReliabilityHeldBlockCount &&
		self.ReliabilityWeight != nil &&
		*self.ReliabilityWeight < self.ReliabilityMinimum &&
		self.reliabilityPasses(now)
}

// The 12 hour weight over the usable blocks of the score's window in which the
// limit did not hold the client off. Without holds it is the score's weight.
// `judged` is false when every usable block was held.
func (self *providerIntentEvidence) unheldReliabilityWeight() (weight float64, judged bool) {
	if self.ReliabilityHeldBlockCount <= 0 {
		return *self.ReliabilityWeight, true
	}
	// the weight is the valid blocks over the window's usable blocks (the
	// covered blocks a platform event did not take out). A zero weight
	// leaves the window's length as the bound.
	usableBlockCount := self.ReliabilityMaxBlockNumber - self.ReliabilityMinBlockNumber
	if 0 < *self.ReliabilityWeight {
		usableBlockCount = int64(math.Round(self.ReliabilityValidBlockCount / *self.ReliabilityWeight))
	}
	unheldBlockCount := usableBlockCount - self.ReliabilityHeldBlockCount
	if unheldBlockCount <= 0 {
		return 0, false
	}
	// a block counted both valid and held (a hold that began while the
	// connection was still open) cannot raise the weight past whole
	return min(1, self.ReliabilityValidBlockCount/float64(unheldBlockCount)), true
}

// The end of the grace requires a passing probe in the grace.
func (self *providerIntentEvidence) qualifies(now time.Time) bool {
	return self.PublicProvider && self.ProbePassed && self.reliabilityPasses(now)
}

// Whether a trial past its grace, or a re-check, waits for another probe: a pass
// would still qualify the client, and it has fewer probes than it may fail on.
func (self *providerIntentEvidence) needsAnotherProbe(now time.Time, settings *ProviderIntentSettings) bool {
	return self.PublicProvider &&
		!self.ProbePassed &&
		self.ProbeAttemptCount < settings.ProbeMinimum &&
		(self.reliabilityPasses(now) || self.OutageUnjudged)
}

// A re-check with no probe attempted in its window keeps the earlier judgment
// on probes, so a broken probe system does not fail qualified providers.
func (self *providerIntentEvidence) requalifies(now time.Time) bool {
	return self.PublicProvider && (self.ProbeAttemptCount == 0 || self.ProbePassed) && self.reliabilityPasses(now)
}

// What a failed client's judgment failed on. Kept coarse: which check failed
// and how is not told.
const (
	// no network check of the window passed
	ProviderIntentFailCauseNetworkChecks = "network_checks"
	// the client was not connected steadily enough
	ProviderIntentFailCauseReliability = "reliability"
)

// What a trial or a re-check that did not pass failed on, the network checks
// first. Empty for a client that provides to nobody publicly, which its
// provider status tells already.
func (self *providerIntentEvidence) failCause(now time.Time) string {
	switch {
	case !self.PublicProvider:
		return ""
	case 0 < self.ProbeAttemptCount && !self.ProbePassed:
		return ProviderIntentFailCauseNetworkChecks
	case !self.reliabilityPasses(now):
		return ProviderIntentFailCauseReliability
	default:
		return ""
	}
}

// The trial failed at the DNS step alone: every measured URL probe outcome in
// its window did, and none passed.
func (self *providerIntentEvidence) dnsFailureOnly() bool {
	return self.ProbeDnsFailureOnly && !self.ProbePassed
}

// The probe evidence window a check needs, and whether it needs evidence at all.
// An extended re-check keeps the start of the first one's window, so the failed
// probe it was extended for stays in it. A failed client in a run of DNS-only
// trials is looked at for a pass since its attempt began, which ends the run.
func providerIntentEvidenceSince(state *ProviderIntentState, now time.Time) (since time.Time, needed bool) {
	if now.Before(state.CheckTime) {
		return time.Time{}, false
	}
	switch state.Status {
	case ProviderIntentStatusPending:
		if now.Before(state.GraceEndTime) {
			return time.Time{}, false
		}
		return state.AttemptTime, true
	case ProviderIntentStatusQualified:
		return state.recheckStartTime(now).Add(-providerIntentRecheckTimeout), true
	default:
		if state.Status.Failed() && 0 < state.DnsFailureCount {
			return state.AttemptTime, true
		}
		return time.Time{}, false
	}
}

// One check of the qualification state machine. `decideSlot` means the next
// state failed and needs a slot decision (exempt in its address group, else
// normal, else over limit). Every next state keeps the client's holds, its
// outages, its app version and its address group. A failed
// trial whose every measured URL probe failed at the DNS step adds one to the
// client's run of them (ProviderIntentState.DnsFailureCount), which a new
// attempt carries; any other judgment, and a pass seen while the client
// waits, ends the run. The first look at a failed client comes one allowance
// after its attempt, as before; one in a DNS back-off is then looked at once
// per allowance until its wait ends.
func nextProviderIntentCheckState(
	state *ProviderIntentState,
	evidence *providerIntentEvidence,
	now time.Time,
	settings *ProviderIntentSettings,
) (next *ProviderIntentState, event string, decideSlot bool) {
	if now.Before(state.CheckTime) {
		return state, "", false
	}
	switch state.Status {
	case ProviderIntentStatusPending:
		if now.Before(state.GraceEndTime) {
			// in the grace: renew the probe priority until the probe cycle is
			// admitted, then wait for the end of the grace
			next := *state
			next.CheckTime = state.GraceEndTime
			if !evidence.ProbeCycleReady {
				next.CheckTime = now.Add(ProviderIntentGraceExtendTimeout)
				if state.GraceEndTime.Before(next.CheckTime) {
					next.CheckTime = state.GraceEndTime
				}
			}
			return &next, "", false
		}
		if evidence.ProbeAttemptCount == 0 || evidence.needsAnotherProbe(now, settings) {
			// the grace does not close before a probe was attempted, nor on
			// fewer failed probes than a trial may fail on
			next := *state
			next.CheckTime = now.Add(ProviderIntentGraceExtendTimeout)
			if 0 < evidence.ProbeAttemptCount {
				return &next, providerIntentEventProbeAwaited, false
			}
			return &next, providerIntentEventGraceExtended, false
		}
		if evidence.PublicProvider && evidence.ProbePassed && evidence.OutageUnjudged {
			next := *state
			next.CheckTime = now.Add(ProviderIntentGraceExtendTimeout)
			return &next, providerIntentEventOutageAwaited, false
		}
		if evidence.qualifies(now) {
			return &ProviderIntentState{
				Status:       ProviderIntentStatusQualified,
				AttemptTime:  state.AttemptTime,
				GraceEndTime: state.GraceEndTime,
				CheckTime:    now.Add(providerIntentRecheckTimeout),
				LimitHolds:   state.LimitHolds,
				AppVersion:   state.AppVersion,
				AddressGroup: state.AddressGroup,
				ConnectGroup: state.ConnectGroup,

				Outages:          state.Outages,
				OutageExcuseTime: evidence.outageExcuseTime(state),
			}, providerIntentEventQualified, false
		}
		failed := &ProviderIntentState{
			Status:       ProviderIntentStatusNormal,
			AttemptTime:  state.AttemptTime,
			GraceEndTime: state.GraceEndTime,
			CheckTime:    state.AttemptTime.Add(settings.AttemptAllowance),
			LimitHolds:   state.LimitHolds,
			AppVersion:   state.AppVersion,
			AddressGroup: state.AddressGroup,
			ConnectGroup: state.ConnectGroup,
			FailCause:    evidence.failCause(now),

			Outages:          state.Outages,
			OutageExcuseTime: state.OutageExcuseTime,
		}
		if evidence.dnsFailureOnly() {
			failed.DnsFailureCount = state.DnsFailureCount + 1
		}
		return failed, providerIntentEventFailed, true
	case ProviderIntentStatusQualified:
		if evidence.needsReturnTrial() {
			return state.returnTrial(evidence.OutageReturnTime, now), providerIntentEventStarted, false
		}
		extended := !state.RecheckTime.IsZero()
		if evidence.qualifies(now) || !extended && evidence.requalifies(now) {
			next := *state
			next.RecheckTime = time.Time{}
			next.CheckTime = now.Add(providerIntentRecheckTimeout)
			next.OutageExcuseTime = evidence.outageExcuseTime(state)
			return &next, providerIntentEventRecheckPassed, false
		}
		if !extended && evidence.needsAnotherProbe(now, settings) {
			// not failed on fewer probes than it may fail on, and only once: the
			// extended re-check passes on a passing probe alone
			next := *state
			next.RecheckTime = now
			next.CheckTime = now.Add(settings.RecheckExtendTimeout)
			return &next, providerIntentEventRecheckExtended, false
		}
		// leaving qualification counts as an attempt, so the client waits a full
		// allowance before it can try again. An extension does not lengthen the
		// wait, also for a client that left in it and came back hours later.
		attemptTime := state.recheckStartTime(now)
		return &ProviderIntentState{
			Status:       ProviderIntentStatusNormal,
			AttemptTime:  attemptTime,
			GraceEndTime: state.GraceEndTime,
			CheckTime:    attemptTime.Add(settings.AttemptAllowance),
			LimitHolds:   state.LimitHolds,
			AppVersion:   state.AppVersion,
			AddressGroup: state.AddressGroup,
			ConnectGroup: state.ConnectGroup,
			FailCause:    evidence.failCause(now),

			Outages:          state.Outages,
			OutageExcuseTime: state.OutageExcuseTime,
		}, providerIntentEventRecheckFailed, true
	default:
		next := *state
		if 0 < state.DnsFailureCount && evidence.ProbePassed {
			// a pass since the attempt: the client resolves names again
			next.DnsFailureCount = 0
		}
		if next.attemptAllowed(now, settings) {
			return next.nextAttempt(now), providerIntentEventStarted, false
		}
		next.CheckTime = next.retryTime(settings)
		if lookTime := now.Add(settings.AttemptAllowance); 0 < next.DnsFailureCount && lookTime.Before(next.CheckTime) {
			next.CheckTime = lookTime
		}
		return &next, "", false
	}
}

// all provider intent keys share the network's peer hash tag

// hash: client id bytes -> `status json` record
func providerIntentKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi", networkId)
}

// zset: client id bytes scored by the presence expiry unix milli of its
// intent connections
func providerIntentPresentKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi_present", networkId)
}

// zset: client id bytes scored by the record expiry unix milli
func providerIntentExpireKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi_expire", networkId)
}

// zset: client id bytes of the failed clients exempt in one address group of
// the network (ProviderIntentState.GroupExempt), scored by their record expiry
// unix milli. An entry counts only while its member's record is group exempt
// in this group with a live exemption (count_group_exempt), so an entry left
// by a client that moved on is removed by the next decision that passes it.
// `addressGroup` is the group's hex; an unknown group names a key no client is
// ever recorded in.
func providerIntentGroupKey(networkId server.Id, addressGroup string) string {
	return fmt.Sprintf("{np_%s}pi_group_%s", networkId, addressGroup)
}

// The keys of the scripts, in their KEYS order.
func providerIntentKeys(networkId server.Id) []string {
	return []string{
		providerIntentKey(networkId),
		providerIntentPresentKey(networkId),
		providerIntentExpireKey(networkId),
		networkPeerConnectedKey(networkId),
		networkPeerConnectedProxyKey(networkId),
		networkPeerConnectedProviderKey(networkId),
		providerIntentExemptKey(networkId),
	}
}

// The keys of providerIntentApplyLua, in its KEYS order: the scripts' keys, the
// address group's key (providerIntentGroupKey), which a record without a group
// names too, the network's kept slots, the clients that went away and the uses
// of the outage rule.
func providerIntentApplyKeys(networkId server.Id, addressGroup string) []string {
	return append(
		providerIntentKeys(networkId),
		providerIntentGroupKey(networkId, addressGroup),
		providerIntentKeptSlotKey(networkId),
		providerIntentAwayKey(networkId),
		providerIntentOutageExcuseKey(networkId),
	)
}

// The keys of providerIntentObserveLua, in its KEYS order: the scripts' keys and
// the away entries, one of which ends with its client's presence.
func providerIntentObserveKeys(networkId server.Id) []string {
	return append(providerIntentKeys(networkId), providerIntentAwayKey(networkId))
}

// Counts the live connected top-level clients of a network, except
// `skip_member`: normal clients, and intent clients exempt from the limit (an
// exempt status, a live record and a live intent connection). Peers and
// provider installs follow the same rules, so the registry category never
// changes a count; hosted proxy clients are always normal. `live_min` is the
// decimal unix milli string of the first live expiry. The count reads the
// network's exempt index (provider_intent_exempt_index.go), a fixed handful of
// commands, and walks the registries only while the index builds, or when the
// index disagrees with its sources, which drops it for a rebuild. The third
// value is the path taken: 1 the index, 2 the walk, 3 the walk after a drop.
var providerIntentCountLua = fmt.Sprintf(`%s
local function count_clients(pi_key, present_key, expire_key, connected_key, proxy_key, provider_key, index_key, live_min, skip_member, build_limit, key_ttl_seconds)
	local path = 2
	if build_exempt_index(index_key, pi_key, present_key, expire_key, connected_key, provider_key, build_limit, key_ttl_seconds) then
		local normal_count, exempt_count = count_clients_indexed(index_key, pi_key, present_key, expire_key, connected_key, proxy_key, provider_key, live_min, skip_member)
		if normal_count then
			return normal_count, exempt_count, 1
		end
		redis.call('UNLINK', index_key)
		path = 3
	end
	local normal_count, exempt_count = count_clients_walk(pi_key, present_key, expire_key, connected_key, proxy_key, provider_key, live_min, skip_member)
	return normal_count, exempt_count, path
end
`, providerIntentExemptCountLua)

// Counts the failed clients of the network exempt in one address group,
// except `skip_member`: the group's entries whose member's record is group
// exempt (providerIntentGroupExemptToken) in this group, `group_marker` being
// the record json's address group field, with a live exemption
// (intent_exempt_until). An entry that fails any of these is removed. The
// count stops at `group_limit`, and a group with more than `scan_limit`
// entries to examine counts as full, so a decision grants nothing it has not
// counted.
var providerIntentGroupExemptCountLua = `
local function count_group_exempt(group_key, pi_key, present_key, expire_key, group_marker, live_min, skip_member, group_limit, scan_limit)
	local live_min_ms = tonumber(live_min)
	redis.call('ZREMRANGEBYSCORE', group_key, '-inf', '(' .. live_min)
	local members = redis.call('ZRANGEBYSCORE', group_key, live_min, '+inf', 'LIMIT', 0, scan_limit + 1)
	local count = 0
	for i, member in ipairs(members) do
		if group_limit <= count then
			return count
		end
		if scan_limit < i then
			return group_limit
		end
		if member ~= skip_member then
			local record = redis.call('HGET', pi_key, member)
			local exempt = record ~= false
				and string.match(record, '^(%S+)') == '` + providerIntentGroupExemptToken + `'
				and string.find(record, group_marker, 1, true) ~= nil
				and intent_exempt_until(pi_key, present_key, expire_key, member, live_min_ms) ~= false
			if exempt then
				count = count + 1
			else
				redis.call('ZREM', group_key, member)
			end
		end
	end
	return count
end
`

// Compares the client's record with the one the caller read and, when they
// match, writes the next record. An expired record compares as none. With a
// group exempt record the script first decides the client's exemption in its
// address group atomically with the group's count: the group exempt record
// when fewer than `group_limit` other failed clients of the group are exempt.
// Otherwise, with an over limit record, it decides a normal slot atomically
// with the network's count: the next record when the normal count and the slots
// kept for other failed clients (count_kept_slots), both without this client,
// are under the limit, else the over limit record. A write of a connection
// (with a presence) ends the slot kept for this client; when the client takes a
// normal slot again, it ends at the latest with the connection's presence, so
// it counts until the connection is registered. Presence is
// refreshed when asked. Expired records and presences are pruned first, a
// bounded batch per call. The client's exempt index entries and its address
// group entry follow every write: the entry is kept while the written record
// is group exempt, and removed otherwise.
// A client that had passed is noted as away when its ended presence is dropped
// (note_away), and is so no longer once a presence of it is written. A use of the
// outage rule (`outage_excuse_ms`, 0 for none) is recorded with every write.
// Returns {chosen, record, count_path, kept}: chosen 0 when the comparison
// failed (record is the current one, and there is nothing after it), 1 for the
// next record, 2 for the over limit record and 3 for the group exempt record;
// count_path is 0 without a count of the network, else count_clients' path;
// kept is 1 when a connection found a slot kept for its client.
var providerIntentApplyLua = fmt.Sprintf(`%s
%s
%s
%s
local pi_key = KEYS[1]
local present_key = KEYS[2]
local expire_key = KEYS[3]
local connected_key = KEYS[4]
local proxy_key = KEYS[5]
local provider_key = KEYS[6]
local index_key = KEYS[7]
local group_key = KEYS[8]
local kept_key = KEYS[9]
local away_key = KEYS[10]
local outage_excuse_key = KEYS[11]

local member = ARGV[1]
local expected_record = ARGV[2]
local next_record = ARGV[3]
local over_limit_record = ARGV[4]
local limit = tonumber(ARGV[5])
local now = ARGV[6]
local live_min = ARGV[7]
local record_expiry_ms = ARGV[8]
local presence_expiry_ms = ARGV[9]
local key_ttl_seconds = ARGV[10]
local prune_limit = tonumber(ARGV[11])
local build_limit = ARGV[12]
local group_exempt_record = ARGV[13]
local group_marker = ARGV[14]
local group_limit = tonumber(ARGV[15])
local group_scan_limit = tonumber(ARGV[16])
local state_ttl_seconds = ARGV[17]
local away_min = ARGV[18]
local outage_excuse_ms = ARGV[19]
local outage_excuse_min = ARGV[20]
local outage_excuse_ttl_seconds = ARGV[21]
local now_ms = tonumber(now)

local expired = redis.call('ZRANGEBYSCORE', expire_key, '-inf', now, 'LIMIT', 0, prune_limit)
for _, expired_member in ipairs(expired) do
	note_away(pi_key, present_key, away_key, expired_member, now_ms, state_ttl_seconds)
	redis.call('HDEL', pi_key, expired_member)
	redis.call('ZREM', expire_key, expired_member)
	redis.call('ZREM', present_key, expired_member)
	redis.call('ZREM', index_key, 'c' .. expired_member, 'p' .. expired_member)
end
local expired_presences = redis.call('ZRANGEBYSCORE', present_key, '-inf', now, 'LIMIT', 0, prune_limit)
for _, expired_member in ipairs(expired_presences) do
	note_away(pi_key, present_key, away_key, expired_member, now_ms, state_ttl_seconds)
	redis.call('ZREM', present_key, expired_member)
	redis.call('ZREM', index_key, 'c' .. expired_member, 'p' .. expired_member)
end
local stale_aways = redis.call('ZRANGEBYSCORE', away_key, '-inf', away_min, 'LIMIT', 0, prune_limit)
if 0 < #stale_aways then
	redis.call('ZREM', away_key, unpack(stale_aways))
end

local current_record = redis.call('HGET', pi_key, member)
if current_record then
	local current_expire = redis.call('ZSCORE', expire_key, member)
	if current_expire == false or tonumber(current_expire) <= now_ms then
		current_record = false
	end
end
if current_record == false then
	current_record = ''
end
if current_record ~= expected_record then
	return {0, current_record}
end

local chosen = 1
local record = next_record
local count_path = 0
if group_exempt_record ~= '' and count_group_exempt(group_key, pi_key, present_key, expire_key, group_marker, live_min, member, group_limit, group_scan_limit) < group_limit then
	chosen = 3
	record = group_exempt_record
elseif over_limit_record ~= '' and 0 < limit then
	local normal_count, exempt_count
	normal_count, exempt_count, count_path = count_clients(pi_key, present_key, expire_key, connected_key, proxy_key, provider_key, index_key, live_min, member, build_limit, key_ttl_seconds)
	if limit <= normal_count or limit <= normal_count + count_kept_slots(kept_key, connected_key, provider_key, live_min, member) then
		chosen = 2
		record = over_limit_record
	end
end

redis.call('HSET', pi_key, member, record)
redis.call('ZADD', expire_key, record_expiry_ms, member)
local kept = 0
if presence_expiry_ms ~= '0' then
	redis.call('ZADD', present_key, presence_expiry_ms, member)
	redis.call('ZREM', away_key, member)
	local kept_until = redis.call('ZSCORE', kept_key, member)
	if kept_until ~= false then
		if tonumber(live_min) <= tonumber(kept_until) then
			kept = 1
		end
		if kept == 1 and chosen == 1 and over_limit_record ~= '' then
			-- the slot counts on until the connection is registered
			if tonumber(presence_expiry_ms) < tonumber(kept_until) then
				redis.call('ZADD', kept_key, presence_expiry_ms, member)
			end
		else
			redis.call('ZREM', kept_key, member)
		end
	end
end
if outage_excuse_ms ~= '0' then
	redis.call('ZADD', outage_excuse_key, outage_excuse_ms, member)
	redis.call('EXPIRE', outage_excuse_key, outage_excuse_ttl_seconds)
	local ended_excuses = redis.call('ZRANGEBYSCORE', outage_excuse_key, '-inf', outage_excuse_min, 'LIMIT', 0, prune_limit)
	if 0 < #ended_excuses then
		redis.call('ZREM', outage_excuse_key, unpack(ended_excuses))
	end
end
redis.call('EXPIRE', pi_key, state_ttl_seconds)
redis.call('EXPIRE', present_key, state_ttl_seconds)
redis.call('EXPIRE', expire_key, state_ttl_seconds)
if string.match(record, '^(%%S+)') == '%s' then
	redis.call('ZADD', group_key, record_expiry_ms, member)
	redis.call('EXPIRE', group_key, key_ttl_seconds)
else
	redis.call('ZREM', group_key, member)
end
sync_exempt_index(index_key, 'c', connected_key, pi_key, present_key, expire_key, member, key_ttl_seconds)
sync_exempt_index(index_key, 'p', provider_key, pi_key, present_key, expire_key, member, key_ttl_seconds)
return {chosen, record, count_path, kept}
`, providerIntentCountLua, providerIntentGroupExemptCountLua, providerIntentKeptSlotCountLua, providerIntentAwayLua, providerIntentGroupExemptToken)

// The provider intent scripts run by sha: their bodies carry the exempt index
// library (several KB), which EVAL would send and hash on every call.
var (
	providerIntentApplyScript        = redis.NewScript(providerIntentApplyLua)
	providerIntentCountClientsScript = redis.NewScript(providerIntentCountClientsLua)
	providerIntentObserveScript      = redis.NewScript(providerIntentObserveLua)
)

// Returns {normal_count, exempt_count, count_path} for the network.
var providerIntentCountClientsLua = fmt.Sprintf(`%s
local normal_count, exempt_count, count_path = count_clients(KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7], ARGV[1], '', ARGV[3], ARGV[2])
return {normal_count, exempt_count, count_path}
`, providerIntentCountLua)

// Refreshes the presence of a client with a live record and returns the
// record, or false when the client has no live record. The client's exempt
// index entries follow the presence. An away entry goes with it: another
// client's write can have noted this one as away while its refreshes failed, and
// the entry would later tell of an outage that never was.
var providerIntentObserveLua = fmt.Sprintf(`%s
local pi_key = KEYS[1]
local present_key = KEYS[2]
local expire_key = KEYS[3]
local connected_key = KEYS[4]
local provider_key = KEYS[6]
local index_key = KEYS[7]
local away_key = KEYS[8]

local member = ARGV[1]
local now_ms = tonumber(ARGV[2])
local presence_expiry_ms = ARGV[3]
local key_ttl_seconds = ARGV[4]
local state_ttl_seconds = ARGV[5]

local record = redis.call('HGET', pi_key, member)
local expire = redis.call('ZSCORE', expire_key, member)
if record == false or expire == false or tonumber(expire) <= now_ms then
	return false
end
redis.call('ZADD', present_key, presence_expiry_ms, member)
redis.call('ZREM', away_key, member)
redis.call('EXPIRE', present_key, state_ttl_seconds)
sync_exempt_index(index_key, 'c', connected_key, pi_key, present_key, expire_key, member, key_ttl_seconds)
sync_exempt_index(index_key, 'p', provider_key, pi_key, present_key, expire_key, member, key_ttl_seconds)
return record
`, providerIntentExemptSyncLua)

// The outcome of one apply.
type providerIntentApplyResult struct {
	applied bool
	// the record written, or the current record when the comparison failed
	record      string
	overLimit   bool
	groupExempt bool
	// the connection found a slot kept for its client; false when a replay
	// reports the write
	keptSlotFound bool
}

// The slot decision label of an applied write that decided a slot.
func (self *providerIntentApplyResult) slotDecision() string {
	switch {
	case self.groupExempt:
		return providerIntentSlotDecisionGroupExempt
	case self.overLimit:
		return providerIntentSlotDecisionOverLimit
	default:
		return providerIntentSlotDecisionNormalSlot
	}
}

// Writes `next` if the client's record is still `expectedRecord`. With
// `decideSlot` the script decides between `next` exempt in its address group
// (when the control allows it there), `next` as a normal client and the same
// state over the limit; while enforcement is on, the over limit state records that the
// limit turns the client away at `now`. A replay of a write that already
// applied (a lost response) compares equal to one of the candidates and
// reports applied. The record is kept as long as `settings` says
// (ProviderIntentState.expireTime).
func applyProviderIntentState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	expectedRecord string,
	next *ProviderIntentState,
	decideSlot bool,
	normalLimit int,
	presenceExpireTime time.Time,
	now time.Time,
	settings *ProviderIntentSettings,
) (result providerIntentApplyResult) {
	// every write keeps only the holds a reliability window can still reach
	nextState := *next
	nextState.LimitHolds = pruneProviderIntentLimitHolds(next.LimitHolds, now)
	nextState.storeOutages(now, settings)
	groupExemptRecord := ""
	overLimitRecord := ""
	if decideSlot {
		// the exemption in the address group is decided here, never carried in
		nextState.GroupExempt = false
		if providerIntentGroupExemptAllowed(ctx, &nextState) {
			groupExemptState := nextState
			groupExemptState.GroupExempt = true
			groupExemptRecord = groupExemptState.record()
		}
		overLimitState := nextState
		overLimitState.Status = ProviderIntentStatusOverLimit
		if Pro().EnforceConcurrentClients {
			// the client's connections close with the client limit signal
			overLimitState.LimitHolds = providerIntentLimitHoldsTurnedAway(next.LimitHolds, now)
		}
		overLimitRecord = overLimitState.record()
	}
	nextRecord := nextState.record()
	server.Redis(ctx, func(r server.RedisClient) {
		values, err := providerIntentApplyScript.Run(
			ctx,
			r,
			providerIntentApplyKeys(networkId, nextState.AddressGroup),
			providerIntentApplyArgs(clientId, expectedRecord, nextRecord, overLimitRecord, groupExemptRecord, normalLimit, &nextState, presenceExpireTime, now, settings)...,
		).Slice()
		if err != nil {
			panic(err)
		}
		chosen := values[0].(int64)
		record, _ := values[1].(string)
		if 2 < len(values) {
			countPath, _ := values[2].(int64)
			countProviderIntentCountPath(countPath)
		}
		switch {
		case chosen == 1:
			result = providerIntentApplyResult{applied: true, record: record}
		case chosen == 2:
			result = providerIntentApplyResult{applied: true, record: record, overLimit: true}
		case chosen == 3:
			result = providerIntentApplyResult{applied: true, record: record, groupExempt: true}
		case record == nextRecord:
			// a replay of this write
			result = providerIntentApplyResult{applied: true, record: record}
		case overLimitRecord != "" && record == overLimitRecord:
			result = providerIntentApplyResult{applied: true, record: record, overLimit: true}
		case groupExemptRecord != "" && record == groupExemptRecord:
			result = providerIntentApplyResult{applied: true, record: record, groupExempt: true}
		default:
			result = providerIntentApplyResult{applied: false, record: record}
		}
		if 3 < len(values) {
			kept, _ := values[3].(int64)
			result.keptSlotFound = kept == 1
		}
	})
	if result.applied {
		// the session cap applies the same exemption to the client's own
		// session (session_cap.go)
		mirrorClientCapSessionExemption(ctx, networkId, clientId, false, false)
	}
	return
}

// The ARGV of providerIntentApplyLua, in its order.
func providerIntentApplyArgs(
	clientId server.Id,
	expectedRecord string,
	nextRecord string,
	overLimitRecord string,
	groupExemptRecord string,
	normalLimit int,
	next *ProviderIntentState,
	presenceExpireTime time.Time,
	now time.Time,
	settings *ProviderIntentSettings,
) []any {
	presenceExpiryMs := int64(0)
	if !presenceExpireTime.IsZero() {
		presenceExpiryMs = presenceExpireTime.UnixMilli()
	}
	outageExcuseMs := int64(0)
	if !next.OutageExcuseTime.IsZero() {
		outageExcuseMs = next.OutageExcuseTime.UnixMilli()
	}
	return []any{
		string(clientId.Bytes()),
		expectedRecord,
		nextRecord,
		overLimitRecord,
		normalLimit,
		now.UnixMilli(),
		// count only entries whose expiry is still in the future
		now.UnixMilli() + 1,
		next.keepTime(now, settings).UnixMilli(),
		presenceExpiryMs,
		int64(networkPeerKeyTtl / time.Second),
		providerIntentPruneLimit,
		providerIntentExemptBuildLimit,
		groupExemptRecord,
		providerIntentGroupMarker(next.AddressGroup),
		providerIntentFailedExemptPerAddressGroup,
		providerIntentGroupScanLimit,
		int64(providerIntentStateKeyTtl / time.Second),
		now.Add(-providerIntentOutageMaxDuration).UnixMilli(),
		outageExcuseMs,
		now.Add(-providerIntentOutageExcuseRetention).UnixMilli(),
		int64(providerIntentOutageExcuseRetention / time.Second),
	}
}

// The address group field as the record json holds it, which the group count
// finds in a record without decoding it.
func providerIntentGroupMarker(addressGroup string) string {
	marker, err := json.Marshal(map[string]string{"address_group": addressGroup})
	if err != nil {
		panic(err)
	}
	// without the braces
	return string(marker[1 : len(marker)-1])
}

// Rate-limits a conflicting retry; false when the context ended.
func waitProviderIntentMutationRetry(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(providerIntentMutationRetryDelay):
		return true
	}
}

// Reads the client's live record and its state. An expired record reads as none,
// and a record stored only for its outages has no state.
func getProviderIntentRecord(ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) (record string, state *ProviderIntentState) {
	stored := readProviderIntentStored(ctx, networkId, clientId, now)
	return stored.record, stored.state
}

// Reads a client's live provider intent state, or nil.
func GetProviderIntentState(ctx context.Context, networkId server.Id, clientId server.Id) *ProviderIntentState {
	_, state := getProviderIntentRecord(ctx, networkId, clientId, server.NowUtc())
	return state
}

// Writes a client's state as the check would,
// with a live intent connection when `presenceTimeout` is positive.
func Testing_SetProviderIntentState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	state *ProviderIntentState,
	presenceTimeout time.Duration,
) {
	now := server.NowUtc()
	record, _ := getProviderIntentRecord(ctx, networkId, clientId, now)
	presenceExpireTime := time.Time{}
	if 0 < presenceTimeout {
		presenceExpireTime = now.Add(presenceTimeout)
	}
	result := applyProviderIntentState(ctx, networkId, clientId, record, state, false, 0, presenceExpireTime, now, DefaultProviderIntentSettings())
	if !result.applied {
		panic(fmt.Errorf("Provider intent state not applied."))
	}
}

// The normal client limit of a network's plan, whether or not it is enforced:
// its Embed plan allowance when it has one, otherwise its tier's. Zero or less
// is unlimited.
func networkNormalClientLimit(ctx context.Context, networkId server.Id) int {
	return networkConcurrentClientLimit(ctx, networkId)
}

// The outcome of an intent connection's start.
type ProviderIntentConnectResult struct {
	State *ProviderIntentState
	// a new qualification attempt started
	AttemptStarted bool
	// the check task must be scheduled now: a new attempt, or a check that is
	// overdue because the task chain stopped while the client was away
	ScheduleCheck bool
}

// Starts the provider intent of a client connection that declared intent: it
// begins a new attempt when allowed, decides the slot of a client that failed
// (exempt in its address group, else a normal slot, else over the limit), and
// refreshes the client's presence. `appVersion` is the connection's app
// version, empty when it reported none, and `addressGroup` the group of its
// client address (ProviderIntentAddressGroup), empty when unknown.
// `connectGroup` is the connect group (WARP_BLOCK) it reached, empty when
// unknown.
func ConnectProviderIntent(ctx context.Context, networkId server.Id, clientId server.Id, appVersion string, addressGroup string, connectGroup string, presenceTimeout time.Duration) ProviderIntentConnectResult {
	return connectProviderIntent(ctx, networkId, clientId, appVersion, addressGroup, connectGroup, presenceTimeout, server.NowUtc(), DefaultProviderIntentSettings())
}

// The address group of a connection's client address ("ip:port" as the
// connect transports resolve it, or an ip): the hex of the keyed hash of the address's
// network (server.ClientIpHashForAddr: the /29 of an IPv4 address, the /56 of
// an IPv6 one), the value network_client_connection records for a providing
// connection. An IPv4 address in its IPv6 form is grouped as IPv4. Empty when
// the address does not parse.
func ProviderIntentAddressGroup(clientAddress string) string {
	addrPort, err := server.ParseClientAddress(clientAddress)
	if err != nil {
		return ""
	}
	addressHash := server.ClientIpHashForAddr(addrPort.Addr().Unmap())
	return hex.EncodeToString(addressHash[:])
}

// Connects at an explicit time and with explicit settings, for deterministic
// tests.
func connectProviderIntent(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	appVersion string,
	addressGroup string,
	connectGroup string,
	presenceTimeout time.Duration,
	now time.Time,
	settings *ProviderIntentSettings,
) (result ProviderIntentConnectResult) {
	normalLimit := 0
	normalLimitLoaded := false
	for attemptIndex := 0; attemptIndex < providerIntentMutationMaxAttempts; attemptIndex += 1 {
		stored := readProviderIntentStored(ctx, networkId, clientId, now)
		record, state := stored.record, stored.state
		present := false
		if state != nil && state.groupExempt() && addressGroup != "" && addressGroup != state.AddressGroup {
			// a client exempt in another group keeps it while another intent
			// connection of it is live
			present = providerIntentPresent(ctx, networkId, clientId, now)
		}
		next, started, versionReset := nextProviderIntentConnectState(state, appVersion, addressGroup, connectGroup, present, now, settings)
		next = stored.returnState(next, presenceTimeout, now)
		decideSlot := !started && next.Status.Failed() && providerIntentDecideSlotNow()
		if decideSlot && !normalLimitLoaded {
			normalLimit = networkNormalClientLimit(ctx, networkId)
			normalLimitLoaded = true
		}
		if decideSlot {
			// a failed client decides its slot again on each connection, its
			// exemption in its address group first
			normal := *next
			normal.Status = ProviderIntentStatusNormal
			next = &normal
		}
		if next.Status != ProviderIntentStatusOverLimit || !Pro().EnforceConcurrentClients {
			// the connection is let in (a slot decision may still turn it
			// away): the limit holds the client off no longer
			admitted := *next
			admitted.LimitHolds = providerIntentLimitHoldsAdmitted(next.LimitHolds, now)
			next = &admitted
		}
		applyResult := applyProviderIntentState(
			ctx,
			networkId,
			clientId,
			record,
			next,
			decideSlot,
			normalLimit,
			now.Add(presenceTimeout),
			now,
			settings,
		)
		if !applyResult.applied {
			if !waitProviderIntentMutationRetry(ctx) {
				break
			}
			continue
		}
		appliedState, err := parseProviderIntentRecord(applyResult.record)
		server.Raise(err)
		result.State = appliedState
		result.AttemptStarted = started
		// a check due before this connection means no task is pending for it
		result.ScheduleCheck = started || !now.Before(appliedState.CheckTime)
		if started {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventStarted).Inc()
		}
		if versionReset {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventDnsBackoffAppVersion).Inc()
		}
		if decideSlot {
			countProviderIntentSlotDecision(applyResult.slotDecision())
			if applyResult.keptSlotFound {
				event := providerIntentSlotKeepEventReturned
				if applyResult.overLimit {
					event = providerIntentSlotKeepEventLost
				}
				providerIntentSlotKeepsCounter.WithLabelValues(event).Inc()
			}
		}
		return
	}
	// a client changing continuously keeps its last state for this connection
	_, result.State = getProviderIntentRecord(ctx, networkId, clientId, now)
	return
}

// Counts one slot decision in the current enforcement mode.
func countProviderIntentSlotDecision(decision string) {
	providerIntentSlotDecisionsCounter.WithLabelValues(decision, providerIntentEnforcementMode()).Inc()
}

// The most clients one read of their records asks for.
const providerIntentStateReadCount = 512

// How long one such read may take.
const providerIntentStateReadTimeout = 5 * time.Second

// The clients' states by their live records, a client without one left out. For
// the provider status, which stands without them: a read that fails names none.
func getProviderIntentStates(ctx context.Context, networkId server.Id, clientIds []server.Id) map[server.Id]*ProviderIntentState {
	states := map[server.Id]*ProviderIntentState{}
	now := server.NowUtc()
	nowMs := now.UnixMilli()
	for clientIdsPart := range slices.Chunk(clientIds, providerIntentStateReadCount) {
		members := make([]string, len(clientIdsPart))
		for i, clientId := range clientIdsPart {
			members[i] = string(clientId.Bytes())
		}
		readCtx, cancel := context.WithTimeout(ctx, providerIntentStateReadTimeout)
		err := server.RedisWithDeadline(readCtx, func(r server.RedisClient) error {
			records, err := r.HMGet(readCtx, providerIntentKey(networkId), members...).Result()
			if err != nil {
				return err
			}
			expiries, err := r.ZMScore(readCtx, providerIntentExpireKey(networkId), members...).Result()
			if err != nil {
				return err
			}
			for i, clientId := range clientIdsPart {
				// a client without a record has expiry 0
				if int64(expiries[i]) <= nowMs {
					continue
				}
				record, _ := records[i].(string)
				state, err := parseProviderIntentRecord(record)
				if err == nil && state != nil && !state.lapsed(now) {
					states[clientId] = state
				}
			}
			return nil
		}, server.OptRedisNoPreflight())
		cancel()
		if err != nil {
			return map[server.Id]*ProviderIntentState{}
		}
	}
	return states
}

// Whether the control allows the failed client an exemption in its address
// group, by the connect group and the address group its record holds. A control
// that can't be read allows none.
func providerIntentGroupExemptAllowed(ctx context.Context, state *ProviderIntentState) bool {
	if state.ConnectGroup == "" || state.AddressGroup == "" {
		return false
	}
	control, err := GetProviderFailedExemptControl(ctx)
	return err == nil && control.Allows(state.ConnectGroup, state.AddressGroup)
}

// Whether the control no longer allows an exemption the client holds. A control
// that can't be read withdraws none.
func providerIntentGroupExemptWithdrawn(ctx context.Context, state *ProviderIntentState) bool {
	if !state.groupExempt() {
		return false
	}
	control, err := GetProviderFailedExemptControl(ctx)
	return err == nil && !control.Allows(state.ConnectGroup, state.AddressGroup)
}

// Refreshes the presence of an intent connection's client and returns its live
// state, or nil when the client has no live record or the control no longer
// allows the exemption it holds (the connection then connects again, which
// decides its slot).
func ObserveProviderIntent(ctx context.Context, networkId server.Id, clientId server.Id, presenceTimeout time.Duration) *ProviderIntentState {
	return observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, server.NowUtc())
}

// Observes at an explicit time, for deterministic tests.
func observeProviderIntentAt(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	presenceTimeout time.Duration,
	now time.Time,
) (state *ProviderIntentState) {
	var record string
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := providerIntentObserveScript.Run(
			ctx,
			r,
			providerIntentObserveKeys(networkId),
			string(clientId.Bytes()),
			now.UnixMilli(),
			now.Add(presenceTimeout).UnixMilli(),
			int64(networkPeerKeyTtl/time.Second),
			int64(providerIntentStateKeyTtl/time.Second),
		).Text()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		record = value
	})
	state, err := parseProviderIntentRecord(record)
	if err != nil || state == nil || state.lapsed(now) {
		// no live record (an empty record parses as nil)
		return nil
	}
	if providerIntentGroupExemptWithdrawn(ctx, state) {
		return nil
	}
	// a presence refresh renews the session cap's record of the exemption
	// before it lapses (session_cap.go)
	mirrorClientCapSessionExemption(ctx, networkId, clientId, true, state.Exempt())
	return state
}

// Whether a client has a live intent connection.
func providerIntentPresent(ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) (present bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		expiryMs, err := r.ZScore(ctx, providerIntentPresentKey(networkId), string(clientId.Bytes())).Result()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		present = now.UnixMilli() < int64(expiryMs)
	})
	return
}

// Counts the live connected top-level clients of a network that count toward
// its concurrent client limit (normal clients, failed intent clients and hosted
// proxy clients) and, separately, the intent clients exempt from it. A fixed
// handful of redis commands once the network's exempt index is built.
func GetNetworkConnectedClientCounts(ctx context.Context, networkId server.Id) (normalCount int, providerIntentCount int) {
	return getNetworkConnectedClientCountsAt(ctx, networkId, server.NowUtc())
}

// Counts at an explicit time, for deterministic tests.
func getNetworkConnectedClientCountsAt(ctx context.Context, networkId server.Id, now time.Time) (normalCount int, providerIntentCount int) {
	server.Redis(ctx, func(r server.RedisClient) {
		values, err := providerIntentCountClientsScript.Run(
			ctx,
			r,
			providerIntentKeys(networkId),
			providerIntentCountArgs(now)...,
		).Int64Slice()
		if err != nil {
			panic(err)
		}
		normalCount = int(values[0])
		providerIntentCount = int(values[1])
		countProviderIntentCountPath(values[2])
	})
	return
}

// The ARGV of providerIntentCountClientsLua, in its order.
func providerIntentCountArgs(now time.Time) []any {
	return []any{
		// count only entries whose expiry is still in the future
		now.UnixMilli() + 1,
		int64(networkPeerKeyTtl / time.Second),
		providerIntentExemptBuildLimit,
	}
}

// Runs one check of a client's qualification, and returns when the next check
// must run, or nil when the check chain stops: the client has no live record or
// no live intent connection. A stopped chain is started again by the client's
// next intent connection.
func CheckProviderIntent(ctx context.Context, networkId server.Id, clientId server.Id) *time.Time {
	return checkProviderIntent(ctx, networkId, clientId, server.NowUtc(), DefaultProviderIntentSettings())
}

// Checks at an explicit time and with explicit settings, for deterministic
// tests.
func checkProviderIntent(ctx context.Context, networkId server.Id, clientId server.Id, now time.Time, settings *ProviderIntentSettings) *time.Time {
	for attemptIndex := 0; attemptIndex < providerIntentMutationMaxAttempts; attemptIndex += 1 {
		record, state := getProviderIntentRecord(ctx, networkId, clientId, now)
		if state == nil {
			// the record expired with the client away
			removeProviderIntentProbePriority(ctx, clientId)
			return nil
		}
		if !providerIntentPresent(ctx, networkId, clientId, now) {
			// cleanup: the chain runs only while the client is connected with
			// intent, and the record expires on its own
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventStopped).Inc()
			if state.Status == ProviderIntentStatusPending {
				removeProviderIntentProbePriority(ctx, clientId)
			}
			return nil
		}
		if now.Before(state.CheckTime) {
			// an early run, when a connection scheduled a check that was pending
			checkTime := state.CheckTime
			return &checkTime
		}

		evidence := &providerIntentEvidence{}
		holdExcused := false
		if since, needed := providerIntentEvidenceSince(state, now); needed {
			evidence = getProviderIntentEvidence(ctx, clientId, since, now)
			// the score's window without the time the limit held the client off
			evidence.ReliabilityHeldBlockCount = providerIntentLimitHeldBlockCount(
				state.LimitHolds,
				evidence.ReliabilityMinBlockNumber,
				evidence.ReliabilityMaxBlockNumber,
			)
			holdExcused = evidence.reliabilityHoldExcused(now)
			if !state.Status.Failed() && !evidence.reliabilityPasses(now) {
				state.judgeOutages(ctx, clientId, evidence, now)
			}
		}
		if state.Status == ProviderIntentStatusPending {
			// the grace is judged on probes: get one within the hour. A new
			// attempt of a failed client is due at once and gets it next run.
			evidence.ProbeCycleReady = setProviderIntentProbePriority(ctx, clientId, state.AttemptTime)
		}
		next, event, decideSlot := nextProviderIntentCheckState(state, evidence, now, settings)
		decideSlot = decideSlot && providerIntentDecideSlotNow()
		normalLimit := 0
		if decideSlot {
			normalLimit = networkNormalClientLimit(ctx, networkId)
		}
		applyResult := applyProviderIntentState(
			ctx,
			networkId,
			clientId,
			record,
			next,
			decideSlot,
			normalLimit,
			time.Time{},
			now,
			settings,
		)
		if !applyResult.applied {
			if !waitProviderIntentMutationRetry(ctx) {
				break
			}
			continue
		}
		if event != "" {
			providerIntentAttemptsCounter.WithLabelValues(event).Inc()
		}
		if holdExcused && (event == providerIntentEventQualified || event == providerIntentEventRecheckPassed) {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventHoldExcused).Inc()
		}
		if evidence.OutageExcused && (event == providerIntentEventQualified || event == providerIntentEventRecheckPassed) {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventOutageExcused).Inc()
		}
		if event == providerIntentEventFailed && 0 < next.DnsFailureCount {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventFailedDns).Inc()
			if settings.AttemptAllowance < settings.retryWait(next.DnsFailureCount, next.AttemptTime) {
				providerIntentAttemptsCounter.WithLabelValues(providerIntentEventDnsBackedOff).Inc()
			}
		}
		if state.Status.Failed() && 0 < state.DnsFailureCount && next.DnsFailureCount == 0 {
			providerIntentAttemptsCounter.WithLabelValues(providerIntentEventDnsBackoffPassed).Inc()
		}
		if decideSlot {
			countProviderIntentSlotDecision(applyResult.slotDecision())
		}
		if state.Status == ProviderIntentStatusPending && next.Status != ProviderIntentStatusPending {
			removeProviderIntentProbePriority(ctx, clientId)
		}
		checkTime := next.CheckTime
		return &checkTime
	}
	// a state changing continuously is checked again soon
	checkTime := now.Add(time.Minute)
	return &checkTime
}

// Reads what qualifies a provider: a registered public provide key, egress
// probes since `since`, its creation time and its 12 hour reliability score
// with the score's valid blocks and window. A completed URL turn the probe
// missed is not read as an attempt. A measured turn leaves both an outcome and a
// completed run, and a turn that measured nothing leaves a run alone, so the
// attempts are the larger of the two counts, never their sum. Whether every
// measured URL outcome failed
// at the DNS step is read back from each outcome's stored URL evidence: its
// one load's final stage is a DNS step stage and nothing answered through the
// tunnel first, the fields egresshealth.CheckResult.NoContactFailure reads (as
// GetProviderEgressHealthContactedTotal reads them). An outcome without URL
// evidence is no DNS failure.
func getProviderIntentEvidence(ctx context.Context, clientId server.Id, since time.Time, now time.Time) *providerIntentEvidence {
	evidence := &providerIntentEvidence{
		ReliabilityMinimum: providerReliabilityMinimums()[providerIntentReliabilityLookbackIndex],
	}
	server.Db(ctx, func(conn server.PgConn) {
		var clientCreateTime *time.Time
		var reliabilityValidBlockCount *float64
		var reliabilityMinBlockNumber *int64
		var reliabilityMaxBlockNumber *int64
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					EXISTS (
						SELECT 1 FROM provide_key
						WHERE client_id = $1 AND provide_mode = $2
					) AS public_provider,
					GREATEST(
						(
							SELECT COUNT(*) FROM provider_egress_health_history
							WHERE
								client_id = $1 AND
								url_probe AND
								0 < total_count AND
								$3 <= measured_at AND
								measured_at <= $4
						),
						(
							SELECT COUNT(*) FROM provider_url_probe_run
							WHERE
								client_id = $1 AND
								$3 <= claimed_at AND
								completed_at IS NOT NULL AND
								completed_at <= $4 AND
								probe_failure <> ALL($6::text[])
						)
					) AS probe_attempt_count,
					EXISTS (
						SELECT 1 FROM provider_egress_health_history
						WHERE
							client_id = $1 AND
							url_probe AND
							0 < ok_count AND
							$3 <= measured_at AND
							measured_at <= $4
					) AS probe_passed,
					EXISTS (
						SELECT 1 FROM provider_egress_health_history
						WHERE
							client_id = $1 AND
							url_probe AND
							0 < total_count AND
							$3 <= measured_at AND
							measured_at <= $4
					) AND NOT EXISTS (
						SELECT 1 FROM provider_egress_health_history
						WHERE
							client_id = $1 AND
							url_probe AND
							0 < total_count AND
							$3 <= measured_at AND
							measured_at <= $4 AND
							NOT COALESCE(
								ok_count = 0 AND
								total_count = 1 AND
								NOT tls_authentication_failure AND
								url_probe_evidence ->> 'failure_stage' = ANY($7::text[]) AND
								COALESCE(url_probe_evidence ->> 'status_code', '0') = '0' AND
								COALESCE(url_probe_evidence ->> 'redirect_count', '0') = '0' AND
								COALESCE(url_probe_evidence ->> 'first_byte_received', 'false') = 'false' AND
								COALESCE(url_probe_evidence -> 'security', 'null'::jsonb) IN ('null'::jsonb, '[]'::jsonb),
								false
							)
					) AS probe_dns_failure_only,
					(
						SELECT create_time FROM network_client
						WHERE client_id = $1
					) AS client_create_time,
					reliability.independent_reliability_weight AS reliability_weight,
					reliability.independent_reliability_score AS reliability_valid_block_count,
					reliability.min_block_number AS reliability_min_block_number,
					reliability.max_block_number AS reliability_max_block_number
				FROM (SELECT 1) AS evidence_row
				LEFT JOIN client_connection_reliability_score AS reliability ON
					reliability.client_id = $1 AND
					reliability.lookback_index = $5
			`,
			clientId,
			ProvideModePublic,
			since.UTC(),
			now.UTC(),
			providerIntentReliabilityLookbackIndex,
			providerUrlProbeMissClasses,
			egresshealth.DnsFailureStages(),
		).Scan(
			&evidence.PublicProvider,
			&evidence.ProbeAttemptCount,
			&evidence.ProbePassed,
			&evidence.ProbeDnsFailureOnly,
			&clientCreateTime,
			&evidence.ReliabilityWeight,
			&reliabilityValidBlockCount,
			&reliabilityMinBlockNumber,
			&reliabilityMaxBlockNumber,
		))
		if clientCreateTime != nil {
			evidence.ClientCreateTime = *clientCreateTime
		}
		if reliabilityValidBlockCount != nil {
			evidence.ReliabilityValidBlockCount = *reliabilityValidBlockCount
		}
		if reliabilityMinBlockNumber != nil {
			evidence.ReliabilityMinBlockNumber = *reliabilityMinBlockNumber
		}
		if reliabilityMaxBlockNumber != nil {
			evidence.ReliabilityMaxBlockNumber = *reliabilityMaxBlockNumber
		}
	})
	return evidence
}

// SQL true when a client is an intent provider in its qualification grace,
// which admits it to egress URL probes before it has reliability history. The
// caller supplies a trusted SQL expression, never request text.
func providerIntentProbePrioritySql(clientIdExpression string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1 FROM provider_intent_probe_priority AS intent_priority
		WHERE intent_priority.client_id = %s
	)`, clientIdExpression)
}

// Gives an intent provider in its grace priority for egress URL probes: it is
// admitted without reliability history, and its probe cycle is due from the
// start of its attempt, ahead of everything that became due later. The cycle is
// created or reactivated now when the provider's location is ready, else by the
// next eligibility pass. Returns whether the cycle is admitted.
func setProviderIntentProbePriority(ctx context.Context, clientId server.Id, attemptTime time.Time) (ready bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO provider_intent_probe_priority (
					client_id,
					priority_since,
					update_time
				)
				VALUES ($1, $2, $3)
				ON CONFLICT (client_id) DO UPDATE
				SET
					priority_since = $2,
					update_time = $3
			`,
			clientId,
			attemptTime.UTC(),
			server.NowUtc(),
		))
		updateProviderUrlProbeEligibilityForClient(ctx, tx, clientId)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE provider_egress_probe_cycle
				SET next_attempt_at = $2
				WHERE
					client_id = $1 AND
					$2 < next_attempt_at
			`,
			clientId,
			attemptTime.UTC(),
		))
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1 FROM provider_egress_probe_cycle
					WHERE client_id = $1 AND eligible
				)
			`,
			clientId,
		).Scan(&ready))
	})
	return
}

// A pending attempt renews its probe priority every grace extend timeout, so a
// priority this old belongs to a chain that ended without removing it, such as
// the chain of a deleted client.
const providerIntentProbePriorityRetention = 24 * time.Hour

// Drops the probe priorities no check renewed within the retention, a backstop
// for chains that ended without removing theirs.
func RemoveExpiredProviderIntentProbePriorities(ctx context.Context, now time.Time) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM provider_intent_probe_priority
				WHERE update_time < $1
			`,
			now.Add(-providerIntentProbePriorityRetention).UTC(),
		))
	})
}

// Ends a provider's probe priority when its attempt resolves or its check chain
// stops.
func removeProviderIntentProbePriority(ctx context.Context, clientId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM provider_intent_probe_priority
				WHERE client_id = $1
			`,
			clientId,
		))
	})
}
