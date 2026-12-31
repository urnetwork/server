package model

// Why each of a network's own provider clients is or is not offered to
// clients (GET /network/provider-status).
//
// The status is the decision FindProviders2 draws from: the common gates, the
// egress decision and the ranking UpdateClientScores publishes, computed for
// the network's providers with the bulk filter scoped to their client ids. The
// fleet-wide filter never runs for a status; the URL-success rule is the one
// UpdateClientScores published, its kill switch, floor, Online URL ratio and
// country verdicts included, so the status says what the export did whatever
// this host's provider.yml says. Ranking numbers are shown with what they
// mean; the anti-abuse signals (ARIN risk and non-quality, the URL security
// quarantine, the legacy dark verdict) are one generic reason and one generic
// code, and their values never leave this file. One table
// (providerStatusOutcomes) turns every internal cause into the reason and code
// a provider sees.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The first reason a provider is not offered, in the order the selection
// applies its rules. A provider that passes them all is "none".
const (
	ProviderStatusReasonNotProviding = "not_providing"
	// not connected because the client limit closed the connection of a
	// provider that failed its checks
	ProviderStatusReasonClientLimit          = "client_limit"
	ProviderStatusReasonNotConnected         = "not_connected"
	ProviderStatusReasonLocationInvalid      = "location_invalid"
	ProviderStatusReasonNetworkOnly          = "network_only"
	ProviderStatusReasonReliabilityWarmingUp = "reliability_warming_up"
	ProviderStatusReasonReliabilityLow       = "reliability_low"
	// every anti-abuse signal, never which
	ProviderStatusReasonNotEligible = "not_eligible"
	// the device's pings rule out the country it is listed in and name no
	// other (provider_country_verdict.go). Apps that predate it show its
	// reason_text.
	ProviderStatusReasonCountryUnconfirmed = "country_unconfirmed"
	// the URL-success rule: measured repeatedly without carrying one URL
	ProviderStatusReasonEgressNoSuccess = "egress_no_success"
	ProviderStatusReasonEgressUnprobed  = "egress_unprobed"
	// the native URL-run minimums (egress_native_min_runs.go): the URL checks
	// pass, but too few have run, or over too short a time, to admit the
	// provider to Quality or Speed yet. The census counts it as unprobed.
	// Apps that predate it show its reason_text.
	ProviderStatusReasonEgressWarmingUp = "egress_warming_up"
	ProviderStatusReasonEgressFailing   = "egress_failing"
	// the Online URL ratio, while it is on: measured repeatedly with a
	// success, but with too few
	ProviderStatusReasonEgressLowSuccess = "egress_low_success"
	// the probe has not shown end-to-end post-quantum encryption with
	// resizable transfer windows, so no lookup answers the provider
	// (FindProviders2ForLookup)
	ProviderStatusReasonNotModern        = "not_modern"
	ProviderStatusReasonSpeedTestMissing = "speed_test_missing"
	ProviderStatusReasonSlow             = "slow"
	ProviderStatusReasonNone             = "none"
)

// The reasons in the order they apply.
var ProviderStatusReasons = []string{
	ProviderStatusReasonNotProviding,
	ProviderStatusReasonClientLimit,
	ProviderStatusReasonNotConnected,
	ProviderStatusReasonLocationInvalid,
	ProviderStatusReasonNetworkOnly,
	ProviderStatusReasonReliabilityWarmingUp,
	ProviderStatusReasonReliabilityLow,
	ProviderStatusReasonNotEligible,
	ProviderStatusReasonCountryUnconfirmed,
	ProviderStatusReasonEgressNoSuccess,
	ProviderStatusReasonEgressLowSuccess,
	ProviderStatusReasonEgressUnprobed,
	ProviderStatusReasonEgressWarmingUp,
	ProviderStatusReasonEgressFailing,
	ProviderStatusReasonNotModern,
	ProviderStatusReasonSpeedTestMissing,
	ProviderStatusReasonSlow,
	ProviderStatusReasonNone,
}

var providerStatusReasonTexts = map[string]string{
	ProviderStatusReasonNotProviding:         "This device isn't set to share its connection.",
	ProviderStatusReasonNotConnected:         "This device isn't connected right now. Clients are offered only connected devices.",
	ProviderStatusReasonClientLimit:          "This device failed its last network checks, and your account has no free place for it, so its connection was closed. It tries again on its own, connects once a place is free, and gets its next network check by itself.",
	ProviderStatusReasonLocationInvalid:      "This device is connecting from more than one address, or its location is unknown. Clients are offered only devices with one address and a known location.",
	ProviderStatusReasonNetworkOnly:          "This device provides only to your own devices. Choose Always to share with everyone.",
	ProviderStatusReasonReliabilityWarmingUp: "Building reliability. This device has been steady for the last hour; clients are offered it once its 12-hour reliability reaches the minimum, about 8 hours after a fresh start.",
	ProviderStatusReasonReliabilityLow:       "Reliability over the last hour is below what clients need. It rises with every minute this device stays connected; disconnects lower it.",
	ProviderStatusReasonNotEligible:          "This connection isn't eligible to provide right now.",
	ProviderStatusReasonCountryUnconfirmed:   "Network measurements from this device don't fit the country its internet address is listed in, so clients aren't offered this device right now. This can happen with a VPN or proxy, or when the address listing is out of date. Measurements go on, and it's offered again once they fit.",
	ProviderStatusReasonEgressNoSuccess:      "This connection isn't passing traffic: every network check in the last 8 hours failed to load a test site through it, so clients aren't offered this device. Check that its internet connection works and that no firewall, VPN or DNS filter on it blocks traffic. Checks keep running, and it's offered again shortly after one succeeds.",
	ProviderStatusReasonEgressLowSuccess:     "Too many test sites failed to load through this connection in the last 8 hours, so clients aren't offered this device. Check that its internet connection is steady and that no firewall, VPN or DNS filter on it blocks sites. Checks keep running, and it's offered again shortly after enough of them load.",
	ProviderStatusReasonEgressUnprobed:       "The network check hasn't run on this connection yet. Until it passes, clients are offered this device only when checked providers run out.",
	ProviderStatusReasonEgressFailing:        "Too many test sites failed to load through this connection in the last 8 hours. Clients are offered this device only when checked providers run out.",
	ProviderStatusReasonNotModern:            "The network check hasn't confirmed end-to-end post-quantum encryption and resizable transfer windows on this device's connection, so clients aren't offered this device. The latest app supports both: update the app on this device. The check keeps running, and clients are offered it again once a check confirms both.",
	ProviderStatusReasonSpeedTestMissing:     "No speed test yet. Until one completes, clients are offered this device much less often.",
	ProviderStatusReasonSlow:                 "This connection measured slower than clients need, so it is offered much less often.",
	ProviderStatusReasonNone:                 "Everything checks out. How often clients are offered this device depends on demand in its region and on how it ranks against nearby providers.",
	// true whichever minimum is short: a provider short only for Quality is
	// offered for speed already
	ProviderStatusReasonEgressWarmingUp: fmt.Sprintf(
		"Building network check history. The checks on this connection are passing so far, but it's too early to be sure: clients are offered this device for speed once %d checks have passed, and for quality once %d checks spanning at least %d minutes have passed. Until then, they're offered it only when providers with more checks run out.",
		ProviderSpeedMinMeasuredUrlRuns,
		ProviderQualityMinMeasuredUrlRuns,
		int(ProviderQualityMinMeasuredUrlSpan/time.Minute),
	),
}

// The stable, machine-readable form of a reason (ProviderStatus.ReasonCode):
// what the provider's operator can act on. A code is coarser than the reason
// it codes and outlives it: a reason added later codes as one of these. Every
// anti-abuse signal is withheld, one code whichever signal it is.
const (
	// nothing holds the provider back
	ProviderStatusCodeNone = "none"
	// providing is off on the device: turn it on
	ProviderStatusCodeNotProviding = "not_providing"
	// the device isn't connected: connect it
	ProviderStatusCodeNotConnected = "not_connected"
	// more than one address, no known location, or one the measurements
	// don't fit: provide from one address, in the country it is listed in
	ProviderStatusCodeLocationInvalid = "location_invalid"
	// the device provides only to its own network: choose Always
	ProviderStatusCodeNetworkOnly = "network_only"
	// a measurement is still accruing (reliability history, network checks,
	// a speed test): wait
	ProviderStatusCodeWarmingUp = "warming_up"
	// reliability is below the floor: keep the device connected
	ProviderStatusCodeReliabilityLow = "reliability_low"
	// test sites fail to load through the connection: check its internet
	// connection and any firewall, VPN or DNS filter
	ProviderStatusCodeEgressFailing = "egress_failing"
	// the network check hasn't confirmed the modern provider build: update
	// the app
	ProviderStatusCodeNotModern = "not_modern"
	// slower than clients need
	ProviderStatusCodeSlow = "slow"
	// an anti-abuse check holds the provider back; never which
	ProviderStatusCodeWithheld = "withheld"
)

// The codes, in the order of the first reason in ProviderStatusReasons each
// codes.
var ProviderStatusCodes = []string{
	ProviderStatusCodeNotProviding,
	ProviderStatusCodeNotConnected,
	ProviderStatusCodeLocationInvalid,
	ProviderStatusCodeNetworkOnly,
	ProviderStatusCodeWarmingUp,
	ProviderStatusCodeReliabilityLow,
	ProviderStatusCodeWithheld,
	ProviderStatusCodeEgressFailing,
	ProviderStatusCodeNotModern,
	ProviderStatusCodeSlow,
	ProviderStatusCodeNone,
}

// Why the status holds a provider back, as evaluateProviderStatus finds it:
// these, the status's own rules, or a reason of the selection's exclusion
// (ProviderExcludedReasons), which names the anti-abuse signals. A cause
// never leaves this file; providerStatusOutcomes tells it as a reason and a
// code.
const (
	providerStatusCauseNotProviding = "not_providing"
	// not connected, and over the client limit after a failed qualification
	// (ProviderIntentStatusOverLimit)
	providerStatusCauseClientLimit          = "client_limit"
	providerStatusCauseNotConnected         = "not_connected"
	providerStatusCauseLocationInvalid      = "location_invalid"
	providerStatusCauseNetworkOnly          = "network_only"
	providerStatusCauseReliabilityWarmingUp = "reliability_warming_up"
	// the selection's unprobed for a provider whose checks pass on too few
	// runs for a native bucket yet
	providerStatusCauseEgressWarmingUp = "egress_warming_up"
	// in its buckets, but not modern, so no lookup answers it
	// (FindProviders2ForLookup); named for the modern-first priority it
	// told before every lookup required modern providers, and told while
	// rank_modern_first is on, as it is by default
	providerStatusCauseModernPriority   = "modern_priority"
	providerStatusCauseSpeedTestMissing = "speed_test_missing"
	providerStatusCauseSlow             = "slow"
	providerStatusCauseNone             = "none"
)

// The status's own causes. The others are ProviderExcludedReasons.
var providerStatusRuleCauses = []string{
	providerStatusCauseNotProviding,
	providerStatusCauseClientLimit,
	providerStatusCauseNotConnected,
	providerStatusCauseLocationInvalid,
	providerStatusCauseNetworkOnly,
	providerStatusCauseReliabilityWarmingUp,
	providerStatusCauseEgressWarmingUp,
	providerStatusCauseModernPriority,
	providerStatusCauseSpeedTestMissing,
	providerStatusCauseSlow,
	providerStatusCauseNone,
}

// What a provider is told of a cause.
type providerStatusOutcome struct {
	reason string
	code   string
}

// What a provider is told of every anti-abuse signal, whichever it is.
var providerStatusWithheld = providerStatusOutcome{
	reason: ProviderStatusReasonNotEligible,
	code:   ProviderStatusCodeWithheld,
}

// The one table from every internal cause to what a provider is told: the
// status's own rules, and every reason of the selection's exclusion
// (ProviderExcludedReasons). A cause reaches a provider only as its entry
// says, and a cause without an entry, as a new exclusion reason would be
// until it is entered here, is told as withheld (providerStatusOutcomeOf).
// TestProviderStatusOutcomesCoverEveryCause holds the table to both lists.
var providerStatusOutcomes = map[string]providerStatusOutcome{
	providerStatusCauseNotProviding:         {ProviderStatusReasonNotProviding, ProviderStatusCodeNotProviding},
	providerStatusCauseClientLimit:          {ProviderStatusReasonClientLimit, ProviderStatusCodeNotConnected},
	providerStatusCauseNotConnected:         {ProviderStatusReasonNotConnected, ProviderStatusCodeNotConnected},
	providerStatusCauseLocationInvalid:      {ProviderStatusReasonLocationInvalid, ProviderStatusCodeLocationInvalid},
	providerStatusCauseNetworkOnly:          {ProviderStatusReasonNetworkOnly, ProviderStatusCodeNetworkOnly},
	providerStatusCauseReliabilityWarmingUp: {ProviderStatusReasonReliabilityWarmingUp, ProviderStatusCodeWarmingUp},
	providerStatusCauseEgressWarmingUp:      {ProviderStatusReasonEgressWarmingUp, ProviderStatusCodeWarmingUp},
	providerStatusCauseModernPriority:       {ProviderStatusReasonNotModern, ProviderStatusCodeNotModern},
	providerStatusCauseSpeedTestMissing:     {ProviderStatusReasonSpeedTestMissing, ProviderStatusCodeWarmingUp},
	providerStatusCauseSlow:                 {ProviderStatusReasonSlow, ProviderStatusCodeSlow},
	providerStatusCauseNone:                 {ProviderStatusReasonNone, ProviderStatusCodeNone},

	// the selection's exclusion reasons. Its reliability exclusion is the
	// reliability below the floor; warming up is the status's own rule.
	ProviderExcludedReliability: {ProviderStatusReasonReliabilityLow, ProviderStatusCodeReliabilityLow},
	ProviderExcludedNoSuccess:   {ProviderStatusReasonEgressNoSuccess, ProviderStatusCodeEgressFailing},
	ProviderExcludedLowSuccess:  {ProviderStatusReasonEgressLowSuccess, ProviderStatusCodeEgressFailing},
	ProviderExcludedUnprobed:    {ProviderStatusReasonEgressUnprobed, ProviderStatusCodeWarmingUp},
	ProviderExcludedHealth:      {ProviderStatusReasonEgressFailing, ProviderStatusCodeEgressFailing},
	// a zero-carry verdict (provider_zero_carry.go): no anti-abuse signal.
	// It holds only a provider every network check failed through, so it is
	// told as the URL-success rule's reason, whose fix and way back (a check
	// that succeeds) are the operator's here too; the spec's reasons are
	// unchanged, and the operator notice asks for the app update.
	ProviderExcludedZeroCarry: {ProviderStatusReasonEgressNoSuccess, ProviderStatusCodeEgressFailing},
	// a country verdict (provider_country_verdict.go): no anti-abuse signal,
	// since it says nothing but where the device is
	ProviderExcludedCountry: {ProviderStatusReasonCountryUnconfirmed, ProviderStatusCodeLocationInvalid},
	// the anti-abuse signals: ARIN risk, the URL security quarantine and ARIN
	// non-quality
	ProviderExcludedArinRisk:       providerStatusWithheld,
	ProviderExcludedTls:            providerStatusWithheld,
	ProviderExcludedArinNonQuality: providerStatusWithheld,
	// the legacy dark verdict's label, which the selection no longer reports
	ProviderExcludedBlackhole: providerStatusWithheld,
}

// What a provider is told of cause. A cause the table does not enter is told
// as withheld, never by its own name.
func providerStatusOutcomeOf(cause string) providerStatusOutcome {
	if outcome, ok := providerStatusOutcomes[cause]; ok {
		return outcome
	}
	return providerStatusWithheld
}

// The names of the ranking numbers, in the order a status lists them. A
// reliability lookback outside ClientLookbacks' first three is
// "reliability_lookback_<index>".
const (
	ProviderStatusNumberReliability5m  = "reliability_5m"
	ProviderStatusNumberReliability1h  = "reliability_1h"
	ProviderStatusNumberReliability12h = "reliability_12h"
	ProviderStatusNumberUrlChecks      = "url_checks"
	ProviderStatusNumberSpeedTest      = "speed_test"
	ProviderStatusNumberLatency        = "latency"
	ProviderStatusNumberWeightQuality  = "weight_quality"
	ProviderStatusNumberWeightSpeed    = "weight_speed"
	ProviderStatusNumberTierQuality    = "tier_quality"
	ProviderStatusNumberTierSpeed      = "tier_speed"
)

// The lookback indexes of ClientLookbacks by number, and what each spans.
var providerStatusReliabilityNumbers = []struct {
	lookbackIndex int
	name          string
	span          string
}{
	{lookbackIndex: 0, name: ProviderStatusNumberReliability5m, span: "5 minutes"},
	{lookbackIndex: 1, name: ProviderStatusNumberReliability1h, span: "hour"},
	{lookbackIndex: 2, name: ProviderStatusNumberReliability12h, span: "12 hours"},
}

// The lookback whose floor a steady provider passes first; failing only the
// longer ones is the warm-up.
const providerStatusShortLookbackIndex = 1

// Which FindProviders2 gates a provider passes.
type ProviderAdmission struct {
	// a connected session the selection can see
	Connected bool `json:"connected"`
	// one current address and a known location; the selection pools only
	// such providers
	LocationValid bool `json:"location_valid"`
	// offered to every network, not only the provider's own
	ProvidePublic bool `json:"provide_public"`
	// every reliability lookback at or above its floor
	ReliabilityOk bool `json:"reliability_ok"`
	// a completed speed and latency test
	SpeedTestDone bool `json:"speed_test_done"`
	// the URL check verdict over the evidence window: pass, fail or unprobed
	Egress string `json:"egress"`
	// the latest URL check in the window, absent when unprobed
	EgressMeasuredAt *time.Time `json:"egress_measured_at,omitempty"`
}

const (
	ProviderEgressPass     = "pass"
	ProviderEgressFail     = "fail"
	ProviderEgressUnprobed = "unprobed"
)

// One number the selection reads, with what it means and what raises it. The
// unit follows the name: reliability_* a share of steady uptime (0 to 1),
// url_checks a share of loaded test sites (count of total), speed_test bytes
// per second, latency milliseconds above the expected delay, weight_* the
// relative selection weight, tier_* a tier (0 best, ClientScoreCutoffTier past
// the cutoff).
type ProviderRankingNumber struct {
	Name     string  `json:"name"`
	HasValue bool    `json:"has_value"`
	Value    float64 `json:"value"`
	// the selection's floor, for a number that has one
	HasMinimum bool    `json:"has_minimum"`
	Minimum    float64 `json:"minimum"`
	// the selection's ceiling, for a number that has one
	HasMaximum bool    `json:"has_maximum"`
	Maximum    float64 `json:"maximum"`
	// false when the number holds the provider back
	Passes bool `json:"passes"`
	// for a counted number (url_checks): passed of total
	Count       int    `json:"count"`
	Total       int    `json:"total"`
	Explanation string `json:"explanation"`
	// url_checks of a downgraded provider (FP2-PROTOCOL.md §5.5, D11.6):
	// one English sentence per capability its checks took away, tcp first,
	// joined by a space, which the explanation also ends with. Each count is
	// its sentence's number, set exactly when the sentence is in the reason,
	// so an app can say it in its own language: the checks that failed over
	// HTTP/3 (UDP) for tcp, over IPv6 for ipv4. Empty and zero, absent from
	// the wire, for every other provider and number.
	Reason          string `json:"reason,omitempty"`
	ReasonTcpCount  int    `json:"reason_tcp_count,omitempty"`
	ReasonIpv4Count int    `json:"reason_ipv4_count,omitempty"`
}

// Where clients find the provider.
type ProviderStatusCountry struct {
	// the country clients are offered the provider under
	CountryCode string `json:"country_code"`
	Country     string `json:"country"`
	// the country a fresh network check saw the connection exit in, "" for none
	ObservedCountryCode string `json:"observed_country_code"`
	Explanation         string `json:"explanation"`
}

// One provider client's status: the first reason it is not offered, the gates
// it passes and the numbers it is ranked by, each with an English explanation.
type ProviderStatus struct {
	ClientId server.Id `json:"client_id"`
	// the first reason in ProviderStatusReasons that holds the provider back,
	// "none" for none, its code (ProviderStatusCodes) and its English text
	Reason     string                   `json:"reason"`
	ReasonCode string                   `json:"reason_code"`
	ReasonText string                   `json:"reason_text"`
	Admission  *ProviderAdmission       `json:"admission"`
	Ranking    []*ProviderRankingNumber `json:"ranking"`
	Country    *ProviderStatusCountry   `json:"country,omitempty"`
	// when the admission and ranking were decided
	EvaluateTime time.Time `json:"evaluate_time"`
	// read fresh on every call, never cached with the rest
	Appearances *ProviderAppearanceHistogram `json:"appearances,omitempty"`
	// the data SN25 counted for the client in the newest settled epoch
	// (provider_status_provided.go); absent while no epoch's rows are read
	Provided *ProviderStatusProvided `json:"provided,omitempty"`
	// the client's network check trial (provider_status_check_trial.go); absent
	// while the client has none
	CheckTrial *ProviderCheckTrial `json:"check_trial,omitempty"`
}

// A ProviderRankingNumber without its explanation. It gives a value, minimum
// or maximum only when the number has one, and a count and total only for a
// counted number that has a value.
type ProviderRankingNumberCompact struct {
	Name    string   `json:"name"`
	Value   *float64 `json:"value,omitempty"`
	Minimum *float64 `json:"minimum,omitempty"`
	Maximum *float64 `json:"maximum,omitempty"`
	Passes  bool     `json:"passes"`
	Count   *int     `json:"count,omitempty"`
	Total   *int     `json:"total,omitempty"`
	// the reason's sentence counts (ProviderRankingNumber), without its text
	ReasonTcpCount  int `json:"reason_tcp_count,omitempty"`
	ReasonIpv4Count int `json:"reason_ipv4_count,omitempty"`
}

// A ProviderStatusCountry without its explanation.
type ProviderStatusCountryCompact struct {
	CountryCode         string `json:"country_code"`
	Country             string `json:"country"`
	ObservedCountryCode string `json:"observed_country_code"`
}

// A ProviderStatus without its English texts, the compact form of the status
// answer: the reason and its code, the gates, the numbers, the country and the
// appearances.
type ProviderStatusCompact struct {
	ClientId     server.Id                       `json:"client_id"`
	Reason       string                          `json:"reason"`
	ReasonCode   string                          `json:"reason_code"`
	Admission    *ProviderAdmission              `json:"admission"`
	Ranking      []*ProviderRankingNumberCompact `json:"ranking"`
	Country      *ProviderStatusCountryCompact   `json:"country,omitempty"`
	EvaluateTime time.Time                       `json:"evaluate_time"`
	Appearances  *ProviderAppearanceHistogram    `json:"appearances,omitempty"`
	Provided     *ProviderStatusProvided         `json:"provided,omitempty"`
	CheckTrial   *ProviderCheckTrial             `json:"check_trial,omitempty"`
}

// The compact form of status: the same facts, without the reason text and
// the explanations.
func NewProviderStatusCompact(status *ProviderStatus) *ProviderStatusCompact {
	compact := &ProviderStatusCompact{
		ClientId:     status.ClientId,
		Reason:       status.Reason,
		ReasonCode:   status.ReasonCode,
		Admission:    status.Admission,
		Ranking:      make([]*ProviderRankingNumberCompact, 0, len(status.Ranking)),
		EvaluateTime: status.EvaluateTime,
		Appearances:  status.Appearances,
		Provided:     status.Provided,
		CheckTrial:   status.CheckTrial,
	}
	for _, number := range status.Ranking {
		compactNumber := &ProviderRankingNumberCompact{
			Name:            number.Name,
			Passes:          number.Passes,
			ReasonTcpCount:  number.ReasonTcpCount,
			ReasonIpv4Count: number.ReasonIpv4Count,
		}
		if number.HasValue {
			value := number.Value
			compactNumber.Value = &value
		}
		if number.HasMinimum {
			minimum := number.Minimum
			compactNumber.Minimum = &minimum
		}
		if number.HasMaximum {
			maximum := number.Maximum
			compactNumber.Maximum = &maximum
		}
		// only a counted number with a value has a total
		if 0 < number.Total {
			count := number.Count
			total := number.Total
			compactNumber.Count = &count
			compactNumber.Total = &total
		}
		compact.Ranking = append(compact.Ranking, compactNumber)
	}
	if status.Country != nil {
		compact.Country = &ProviderStatusCountryCompact{
			CountryCode:         status.Country.CountryCode,
			Country:             status.Country.Country,
			ObservedCountryCode: status.Country.ObservedCountryCode,
		}
	}
	return compact
}

// The most provider clients one status answer decides.
const ProviderStatusMaxClients = 32

// The most provider clients a status answer counts (TotalClients): a network
// with more counts this many. It bounds the count's index reads.
const ProviderStatusMaxCountedClients = 10000

// The statuses of a network's provider clients.
type ProviderStatusesResult struct {
	Providers []*ProviderStatus `json:"providers"`
	// the network has more provider clients than one answer decides
	Truncated bool `json:"truncated"`
	// how many provider clients the network has, the ones Providers draws
	// from, counted up to ProviderStatusMaxCountedClients
	TotalClients int `json:"total_clients"`
	// the network's data in the newest settled epoch, nil while the process
	// has read none (provider_status_provided.go)
	Provided *ProviderStatusNetworkProvided `json:"provided,omitempty"`
}

// Runs reads of provider evidence on a connection: each on one of its own
// (providerEvidenceOwnDb), or every read of a count's batch in the batch's
// transaction (provider_status_counts.go). read may run again after a lost
// connection, so it only fills what its caller holds.
type providerEvidenceDb func(ctx context.Context, read func(conn server.PgCanQuery))

// Takes a connection from the pool for each read.
func providerEvidenceOwnDb(ctx context.Context, read func(conn server.PgCanQuery)) {
	server.Db(ctx, func(conn server.PgConn) {
		read(conn)
	})
}

// The common SQL of providerCountFilterCommonSql scoped to the client ids in
// $1. One builder writes both, so a scoped map holds exactly the fleet map's
// entries for those providers.
func providerCountFilterClientSql() string {
	return providerCountFilterSql(true)
}

// newProviderCountFilter for only clientIds: every map holds what the fleet
// filter holds for those providers and nothing for any other.
func newProviderCountFilterForClients(ctx context.Context, clientIds []server.Id) providerCountFilter {
	return newProviderCountFilterForClientsIn(ctx, providerEvidenceOwnDb, clientIds)
}

// The same filter read on db.
func newProviderCountFilterForClientsIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id) providerCountFilter {
	f := newProviderCommonFilterForClientsIn(ctx, db, clientIds)
	if len(clientIds) != 0 {
		f.healthCounts, f.healthWindowEnd = getProviderEgressHealthCountsSnapshotIn(ctx, db, clientIds)
	}
	return f
}

// Common gates, fresh country evidence and the modern provider evidence,
// without the health aggregate. Score publication retains its
// existing fleet-wide SourceMap health census; other consumers load only
// their own clients' accepted health window.
func newProviderCommonFilterForClients(ctx context.Context, clientIds []server.Id) providerCountFilter {
	return newProviderCommonFilterForClientsIn(ctx, providerEvidenceOwnDb, clientIds)
}

// The same filter read on db.
func newProviderCommonFilterForClientsIn(ctx context.Context, db providerEvidenceDb, clientIds []server.Id) providerCountFilter {
	// In the underlying evidence readers nil means the entire fleet. An empty
	// consumer cohort must not accidentally request that unbounded history.
	if len(clientIds) == 0 {
		now := server.NowUtc()
		return providerCountFilter{
			now: now, healthWindowEnd: now,
			arinRisk: map[server.Id]bool{}, arinNonQuality: map[server.Id]bool{},
			reliabilityFailed: map[server.Id]bool{}, reliabilityUnchecked: map[server.Id]bool{},
			tlsAuthenticationFailed: map[server.Id]bool{}, zeroCarry: map[server.Id]bool{},
			countryReserve: map[server.Id]bool{}, countryDrops: map[server.Id]bool{},
			countryCodes: map[server.Id]string{}, healthCounts: map[server.Id]ProviderEgressHealthCounts{},
			modernEvidence: map[server.Id]*ProviderModernEvidenceRecord{},
		}
	}
	uniqueClientIds := make([]server.Id, 0, len(clientIds))
	seen := make(map[server.Id]bool, len(clientIds))
	for _, clientId := range clientIds {
		if !seen[clientId] {
			seen[clientId] = true
			uniqueClientIds = append(uniqueClientIds, clientId)
		}
	}
	clientIds = uniqueClientIds
	now := server.NowUtc()
	f := providerCountFilter{
		now:                     now,
		arinRisk:                map[server.Id]bool{},
		arinNonQuality:          map[server.Id]bool{},
		reliabilityFailed:       map[server.Id]bool{},
		tlsAuthenticationFailed: getProviderEgressTlsAuthenticationFailedClientIdsIn(ctx, db, clientIds),
		zeroCarry:               getProviderZeroCarryClientIdsIn(ctx, db, clientIds, now),
		countryReserve:          getProviderCountryReserveClientIdsIn(ctx, db, clientIds, now),
		countryDrops:            getProviderCountryDropsInForceIn(ctx, db, clientIds, now),
		countryCodes:            getProviderEgressCountryCodesIn(ctx, db, clientIds),
		modernEvidence:          getProviderModernEvidenceRecordsIn(ctx, db, clientIds),
	}
	db(ctx, func(conn server.PgCanQuery) {
		// Bound planner input even for a large export cohort. Each batch can
		// return at most two rows per client, rather than fleet history.
		const batchSize = 1024
		query := providerCountFilterClientSql()
		batches := [][]server.Id{}
		for start := 0; start < len(clientIds); start += batchSize {
			batch := clientIds[start:min(start+batchSize, len(clientIds))]
			batches = append(batches, batch)
			rows, err := conn.Query(ctx, query, batch)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var clientId server.Id
					var risk, nonQuality, reliabilityFailed bool
					server.Raise(rows.Scan(&clientId, &risk, &nonQuality, &reliabilityFailed))
					if risk {
						f.arinRisk[clientId] = true
					}
					if nonQuality {
						f.arinNonQuality[clientId] = true
					}
					if reliabilityFailed {
						f.reliabilityFailed[clientId] = true
					}
				}
			})
		}
		f.reliabilityWitnessRequired, f.reliabilityUnchecked = getProviderReliabilityUnchecked(ctx, conn, batches)
	})
	return f
}

// The weights of one reliability lookback, as the pool query reads them.
type providerStatusLookback struct {
	reliabilityWeight            float64
	independentReliabilityWeight float64
}

// What the selection reads about one provider client: its pool row, provide
// keys and reliability lookbacks.
type providerStatusFacts struct {
	clientId       server.Id
	networkId      server.Id
	providePublic  bool
	provideNetwork bool
	// the provider has a location rollup row
	hasRollup bool
	// the client limit turned the client away: its qualification failed and
	// its network had no free slot
	clientLimited bool
	// the client's network check trial, nil for none
	checkTrial               *ProviderCheckTrial
	connected                bool
	valid                    bool
	netTypeScore             int
	netTypeScoreSpeed        int
	minRelativeLatencyMillis int
	maxBytesPerSecond        ByteCount
	hasLatencyTest           bool
	hasSpeedTest             bool
	egressIndex              *int
	egressQuality            *bool
	publishedCountryCode     *string
	countryName              string
	// the country the connection is listed in, "" unless the provider is listed
	// in its real country instead (provider_real_country.go)
	connectionCountryName string
	// the families the provider's connections prove, which give its
	// advertised capability labels (FP2-PROTOCOL.md §3.1)
	ipv4Proven bool
	ipv6Proven bool
	// lookback index to its weights, as the pool query reads them: without
	// score rows, one neutral lookback 0 (hasReliabilityHistory false)
	lookbacks             map[int]providerStatusLookback
	hasReliabilityHistory bool
}

// The neutral lookback the pool query gives a provider with no score rows.
func providerStatusNeutralLookbacks() map[int]providerStatusLookback {
	return map[int]providerStatusLookback{
		0: {reliabilityWeight: 1, independentReliabilityWeight: 1},
	}
}

// Loads each of clientIds that belongs to networkId, in clientIds order.
func loadProviderStatusFacts(ctx context.Context, networkId server.Id, clientIds []server.Id) []*providerStatusFacts {
	return loadProviderStatusFactsIn(ctx, providerEvidenceOwnDb, networkId, clientIds)
}

// The same read on db.
func loadProviderStatusFactsIn(ctx context.Context, db providerEvidenceDb, networkId server.Id, clientIds []server.Id) []*providerStatusFacts {
	clientFacts := map[server.Id]*providerStatusFacts{}
	db(ctx, func(conn server.PgCanQuery) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_client.client_id,
				network_client.network_id,
				EXISTS (
					SELECT 1 FROM provide_key
					WHERE provide_key.client_id = network_client.client_id AND provide_key.provide_mode = $3
				),
				EXISTS (
					SELECT 1 FROM provide_key
					WHERE provide_key.client_id = network_client.client_id AND provide_key.provide_mode = $4
				),
				network_client_location_reliability.client_id IS NOT NULL,
				COALESCE(network_client_location_reliability.connected, false),
				COALESCE(network_client_location_reliability.valid, false),
				COALESCE(network_client_location_reliability.max_net_type_score, 0),
				COALESCE(network_client_location_reliability.max_net_type_score_speed, 0),
				COALESCE(network_client_location_reliability.min_relative_latency_ms, 0),
				COALESCE(network_client_location_reliability.max_bytes_per_second, 0),
				COALESCE(network_client_location_reliability.has_latency_test, false),
				COALESCE(network_client_location_reliability.has_speed_test, false),
				network_client_location_reliability.egress_index,
				network_client_location_reliability.egress_quality,
				country_location.country_code,
				COALESCE(country_location.location_name, ''),
				COALESCE(connection_country_location.location_name, ''),
				COALESCE(network_client_location_reliability.ipv4_proven, false),
				COALESCE(network_client_location_reliability.ipv6_proven, false)
			FROM network_client
			LEFT JOIN network_client_location_reliability ON
				network_client_location_reliability.client_id = network_client.client_id
			LEFT JOIN location AS country_location ON
				country_location.location_id = network_client_location_reliability.country_location_id
			LEFT JOIN location AS connection_country_location ON
				connection_country_location.location_id = network_client_location_reliability.connection_country_location_id
			WHERE
				network_client.client_id = ANY($1) AND
				network_client.network_id = $2 AND
				network_client.active = true AND
				network_client.source_client_id IS NULL
			`,
			clientIds,
			networkId,
			ProvideModePublic,
			ProvideModeNetwork,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				facts := &providerStatusFacts{
					lookbacks: providerStatusNeutralLookbacks(),
				}
				server.Raise(result.Scan(
					&facts.clientId,
					&facts.networkId,
					&facts.providePublic,
					&facts.provideNetwork,
					&facts.hasRollup,
					&facts.connected,
					&facts.valid,
					&facts.netTypeScore,
					&facts.netTypeScoreSpeed,
					&facts.minRelativeLatencyMillis,
					&facts.maxBytesPerSecond,
					&facts.hasLatencyTest,
					&facts.hasSpeedTest,
					&facts.egressIndex,
					&facts.egressQuality,
					&facts.publishedCountryCode,
					&facts.countryName,
					&facts.connectionCountryName,
					&facts.ipv4Proven,
					&facts.ipv6Proven,
				))
				clientFacts[facts.clientId] = facts
			}
		})
		if len(clientFacts) == 0 {
			return
		}

		result, err = conn.Query(
			ctx,
			`
			SELECT
				client_id,
				lookback_index,
				reliability_weight,
				independent_reliability_weight
			FROM client_connection_reliability_score
			WHERE client_id = ANY($1)
			`,
			clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var lookbackIndex int
				var lookback providerStatusLookback
				server.Raise(result.Scan(
					&clientId,
					&lookbackIndex,
					&lookback.reliabilityWeight,
					&lookback.independentReliabilityWeight,
				))
				facts, ok := clientFacts[clientId]
				if !ok {
					continue
				}
				if !facts.hasReliabilityHistory {
					facts.hasReliabilityHistory = true
					facts.lookbacks = map[int]providerStatusLookback{}
				}
				facts.lookbacks[lookbackIndex] = lookback
			}
		})
	})

	orderedFacts := []*providerStatusFacts{}
	for _, clientId := range clientIds {
		if facts, ok := clientFacts[clientId]; ok {
			orderedFacts = append(orderedFacts, facts)
			delete(clientFacts, clientId)
		}
	}
	return orderedFacts
}

// One provider as FindProviders2's rules see it.
type providerStatusEvaluation struct {
	// why the provider is held back, never sent: the reason and code are
	// what providerStatusOutcomes tells of it
	cause       string
	reason      string
	code        string
	egressFacts *providerEgressFacts
	decision    providerEgressDecision
	// the common gates UpdateClientScores drops a provider for
	hardExcluded      bool
	passesReliability bool
	// the pool score as UpdateClientScores ranks it
	clientScore *ClientScore
	// the provider's capability labels, as the score export classifies it
	// (FP2-PROTOCOL.md §3.3)
	capability providerCapabilityClassification
}

// The cause the facts decide without any evidence, the first rules of a
// status. ok is false when the evidence decides. Every status and every count
// apply the rules here, so a count reads no evidence for these providers and
// still tells the reason their own status gives.
func (self *providerStatusFacts) decidedCause() (cause string, ok bool) {
	switch {
	case !self.providePublic && !self.provideNetwork:
		return providerStatusCauseNotProviding, true
	case (!self.hasRollup || !self.connected) && self.clientLimited:
		return providerStatusCauseClientLimit, true
	case !self.hasRollup || !self.connected:
		return providerStatusCauseNotConnected, true
	case !self.valid:
		return providerStatusCauseLocationInvalid, true
	case !self.providePublic:
		return providerStatusCauseNetworkOnly, true
	default:
		return "", false
	}
}

// Decides one provider with the rules and ranking of UpdateClientScores.
func evaluateProviderStatus(
	facts *providerStatusFacts,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
	minIndependentReliabilityWeights map[int]float64,
) *providerStatusEvaluation {
	clientScore := &ClientScore{
		ClientId:             facts.clientId,
		NetworkId:            facts.networkId,
		NetworkOnly:          !facts.providePublic,
		LookbackClientScores: map[int]*ClientScore{},
	}
	rankModeBases, rankModeMinimumBases := clientScoreRankModeBases(facts.netTypeScore, facts.netTypeScoreSpeed, facts.egressIndex)
	weights := map[int]float64{}
	for lookbackIndex, lookback := range facts.lookbacks {
		lookbackClientScore := &ClientScore{
			ClientId:                     facts.clientId,
			LookbackIndex:                lookbackIndex,
			NetworkId:                    facts.networkId,
			NetworkOnly:                  !facts.providePublic,
			ReliabilityWeight:            lookback.reliabilityWeight,
			IndependentReliabilityWeight: lookback.independentReliabilityWeight,
			MinRelativeLatencyMillis:     facts.minRelativeLatencyMillis,
			MaxBytesPerSecond:            facts.maxBytesPerSecond,
			HasLatencyTest:               facts.hasLatencyTest,
			HasSpeedTest:                 facts.hasSpeedTest,
			Scores:                       map[string]int{},
			Tiers:                        map[string]int{},
		}
		setClientScoreRanks(
			lookbackClientScore,
			rankModeBases,
			rankModeMinimumBases,
			facts.minRelativeLatencyMillis,
			facts.maxBytesPerSecond,
			facts.hasLatencyTest,
			facts.hasSpeedTest,
		)
		clientScore.LookbackClientScores[lookbackIndex] = lookbackClientScore
		weights[lookbackIndex] = lookback.independentReliabilityWeight
	}

	egressFacts := countFilter.egressFacts(
		facts.clientId,
		facts.publishedCountryCode,
		facts.egressIndex,
		facts.egressQuality,
		egressSettings,
	)
	decision := decideProviderEgress(egressFacts)
	rankClientScore(clientScore, decision, countFilter, egressSettings, minIndependentReliabilityWeights)

	evaluation := &providerStatusEvaluation{
		egressFacts:       egressFacts,
		decision:          decision,
		hardExcluded:      countFilter.hasHardEgressFailure(facts.clientId),
		passesReliability: providerReliabilityPasses(weights, minIndependentReliabilityWeights),
		clientScore:       clientScore,
		capability: classifyProviderCapabilityOfFamilies(
			countFilter.healthCounts[facts.clientId],
			clientScoreIpFamilies(facts.ipv4Proven, facts.ipv6Proven),
			countFilter.now,
			egressSettings,
		),
	}

	factsCause, decidedByFacts := facts.decidedCause()
	switch {
	case decidedByFacts:
		evaluation.cause = factsCause
	case decision.reason == ProviderExcludedReliability || !evaluation.passesReliability:
		shortWeight, observed := weights[providerStatusShortLookbackIndex]
		if !facts.hasReliabilityHistory || !observed || minIndependentReliabilityWeights[providerStatusShortLookbackIndex] <= shortWeight {
			evaluation.cause = providerStatusCauseReliabilityWarmingUp
		} else {
			evaluation.cause = ProviderExcludedReliability
		}
	case decision.hardExcluded || evaluation.hardExcluded:
		// ARIN risk or the URL security quarantine, which the decision's
		// reason names. The filter's hard failure without the decision's has
		// no name, and is told as withheld too.
		evaluation.cause = ""
		if decision.hardExcluded {
			evaluation.cause = decision.reason
		}
	case decision.reason == ProviderExcludedUnprobed && providerStatusEgressWarmingUp(egressFacts):
		// the census's unprobed, told apart for the provider: its checks
		// pass, on too few runs for a native bucket yet
		evaluation.cause = providerStatusCauseEgressWarmingUp
	case decision.reason != "":
		// no success, low success, unprobed, health, a country its pings rule
		// out, and ARIN non-quality, which the table tells as withheld
		evaluation.cause = decision.reason
	case egressSettings.RankModernFirst && (decision.quality || decision.speed) && !decision.modern:
		// in its buckets, but every lookup requires modern providers
		// (FindProviders2ForLookup), so none answers it. After the ARIN
		// non-quality reason, so the anti-abuse signals stay one generic
		// reason whatever the provider's modern status.
		evaluation.cause = providerStatusCauseModernPriority
	case !facts.hasSpeedTest || !facts.hasLatencyTest:
		evaluation.cause = providerStatusCauseSpeedTestMissing
	case clientScore.Tiers[RankModeQuality] == ClientScoreCutoffTier:
		// past the quality latency or throughput cutoff
		evaluation.cause = providerStatusCauseSlow
	default:
		evaluation.cause = providerStatusCauseNone
	}
	outcome := providerStatusOutcomeOf(evaluation.cause)
	evaluation.reason = outcome.reason
	evaluation.code = outcome.code
	return evaluation
}

// Whether the URL checks pass but their runs have yet to meet a native
// URL-run minimum (egress_native_min_runs.go). A provider without a verdict
// is unprobed instead: it has no runs to warm up on.
func providerStatusEgressWarmingUp(facts *providerEgressFacts) bool {
	return facts.egressQuality != nil && *facts.egressQuality &&
		(!facts.qualityRunsMet || !facts.speedRunsMet)
}

// Megabytes per second with one decimal, for the explanations.
func formatProviderStatusBytesPerSecond(bytesPerSecond ByteCount) string {
	return fmt.Sprintf("%.1f MB/s", float64(bytesPerSecond)/1e6)
}

// The reasons that keep a provider out of every pool. The mode-level numbers
// do not apply to them: for not_eligible they would also tell the anti-abuse
// signals apart.
var providerStatusOutOfPoolReasons = map[string]bool{
	ProviderStatusReasonNotProviding:    true,
	ProviderStatusReasonNotConnected:    true,
	ProviderStatusReasonClientLimit:     true,
	ProviderStatusReasonLocationInvalid: true,
	ProviderStatusReasonNotEligible:     true,
	// out of every bucket like no_success
	ProviderStatusReasonCountryUnconfirmed: true,
	ProviderStatusReasonEgressNoSuccess:    true,
	// out of every bucket like no_success
	ProviderStatusReasonEgressLowSuccess: true,
}

// The wire status of one evaluated provider. Its admission, numbers and
// texts read only facts a provider may see: the anti-abuse signals enter only
// as the generic reason, with the mode-level numbers left out.
func newProviderStatus(
	facts *providerStatusFacts,
	evaluation *providerStatusEvaluation,
	countFilter providerCountFilter,
	egressSettings *EgressIndexSettings,
	minIndependentReliabilityWeights map[int]float64,
	now time.Time,
) *ProviderStatus {
	healthCounts, hasHealthCounts := countFilter.healthCounts[facts.clientId]
	hasHealthCounts = hasHealthCounts && 0 < healthCounts.Total
	// the URL check verdict of the egress decision
	egress := func(egressQuality *bool) string {
		switch {
		case egressQuality == nil:
			return ProviderEgressUnprobed
		case *egressQuality:
			return ProviderEgressPass
		default:
			return ProviderEgressFail
		}
	}(evaluation.egressFacts.egressQuality)

	status := &ProviderStatus{
		ClientId:   facts.clientId,
		Reason:     evaluation.reason,
		ReasonCode: evaluation.code,
		ReasonText: providerStatusReasonTexts[evaluation.reason],
		Admission: &ProviderAdmission{
			Connected:     facts.hasRollup && facts.connected,
			LocationValid: facts.hasRollup && facts.valid,
			ProvidePublic: facts.providePublic,
			ReliabilityOk: evaluation.passesReliability && evaluation.decision.reason != ProviderExcludedReliability,
			SpeedTestDone: facts.hasSpeedTest && facts.hasLatencyTest,
			Egress:        egress,
		},
		Ranking:      []*ProviderRankingNumber{},
		EvaluateTime: now,
		CheckTrial:   facts.checkTrial,
	}
	if egress != ProviderEgressUnprobed && hasHealthCounts {
		measuredAt := healthCounts.MeasuredAt.UTC()
		status.Admission.EgressMeasuredAt = &measuredAt
	}

	// reliability, per lookback
	namedLookbackIndexes := map[int]bool{}
	for _, reliabilityNumber := range providerStatusReliabilityNumbers {
		namedLookbackIndexes[reliabilityNumber.lookbackIndex] = true
		number := &ProviderRankingNumber{
			Name:   reliabilityNumber.name,
			Passes: true,
		}
		minimum, hasMinimum := minIndependentReliabilityWeights[reliabilityNumber.lookbackIndex]
		if hasMinimum {
			number.HasMinimum = true
			number.Minimum = minimum
		}
		lookback, observed := facts.lookbacks[reliabilityNumber.lookbackIndex]
		observed = observed && facts.hasReliabilityHistory
		switch {
		case !observed && reliabilityNumber.lookbackIndex == providerReliabilityWitnessLookbackIndex && countFilter.reliabilityWitnessRequired:
			// serving waits for a completed check (providerReliabilityUncheckedSql)
			number.Passes = false
			number.Explanation = fmt.Sprintf("No reliability check of the last %s yet. This device is offered to clients once a check finds it steadily connected over the %s.", reliabilityNumber.span, reliabilityNumber.span)
		case !observed:
			number.Explanation = fmt.Sprintf("No reliability history for the last %s yet. Missing history doesn't count against this device.", reliabilityNumber.span)
		case hasMinimum:
			number.HasValue = true
			number.Value = lookback.independentReliabilityWeight
			number.Passes = minimum <= lookback.independentReliabilityWeight
			number.Explanation = fmt.Sprintf("How steadily this device stayed connected over the last %s: %.2f. At least %.2f is needed to be offered to clients; it rises with steady uptime and disconnects lower it.", reliabilityNumber.span, lookback.independentReliabilityWeight, minimum)
		default:
			number.HasValue = true
			number.Value = lookback.independentReliabilityWeight
			number.Passes = 0 <= lookback.independentReliabilityWeight
			number.Explanation = fmt.Sprintf("How steadily this device stayed connected over the last %s: %.2f. It scales how often clients are offered this device; staying connected raises it.", reliabilityNumber.span, lookback.independentReliabilityWeight)
		}
		status.Ranking = append(status.Ranking, number)
	}
	if facts.hasReliabilityHistory {
		otherLookbackIndexes := []int{}
		for lookbackIndex := range facts.lookbacks {
			if !namedLookbackIndexes[lookbackIndex] {
				otherLookbackIndexes = append(otherLookbackIndexes, lookbackIndex)
			}
		}
		slices.Sort(otherLookbackIndexes)
		for _, lookbackIndex := range otherLookbackIndexes {
			weight := facts.lookbacks[lookbackIndex].independentReliabilityWeight
			minimum := minIndependentReliabilityWeights[lookbackIndex]
			status.Ranking = append(status.Ranking, &ProviderRankingNumber{
				Name:        fmt.Sprintf("reliability_lookback_%d", lookbackIndex),
				HasValue:    true,
				Value:       weight,
				HasMinimum:  true,
				Minimum:     minimum,
				Passes:      minimum <= weight,
				Explanation: fmt.Sprintf("How steadily this device stayed connected over a longer window: %.2f. At least %.2f is needed to be offered to clients.", weight, minimum),
			})
		}
	}

	// the URL checks
	urlChecks := &ProviderRankingNumber{
		Name:       ProviderStatusNumberUrlChecks,
		HasMinimum: true,
		Minimum:    float64(egressSettings.QualityOkNumerator) / float64(egressSettings.QualityOkDenominator),
		Passes:     egress == ProviderEgressPass,
	}
	if hasHealthCounts && egress != ProviderEgressUnprobed {
		urlChecks.HasValue = true
		urlChecks.Value = float64(healthCounts.OKCount) / float64(healthCounts.Total)
		urlChecks.Count = healthCounts.OKCount
		urlChecks.Total = healthCounts.Total
		urlChecks.Explanation = fmt.Sprintf("Test sites that loaded through this connection in the last %d hours: %d of %d. At least %d in %d must load; filtering by your internet provider lowers it.", int(min(egressSettings.EvidenceMaxAge, ProviderEgressHealthMaxAge)/time.Hour), healthCounts.OKCount, healthCounts.Total, egressSettings.QualityOkNumerator, egressSettings.QualityOkDenominator)
	} else {
		urlChecks.Explanation = fmt.Sprintf("No network checks in the last %d hours yet. Until a check passes, clients are offered this device only when checked providers run out.", int(min(egressSettings.EvidenceMaxAge, ProviderEgressHealthMaxAge)/time.Hour))
	}
	// a provider whose checks took a capability away is told why
	// (FP2-PROTOCOL.md §5.5, D11.6); the number above stays the strict one
	if reason := evaluation.capability.reason(healthCounts); reason.text != "" {
		urlChecks.Reason = reason.text
		urlChecks.ReasonTcpCount = reason.tcpCount
		urlChecks.ReasonIpv4Count = reason.ipv4Count
		urlChecks.Explanation += " " + reason.text
	}
	status.Ranking = append(status.Ranking, urlChecks)

	// the performance tests, against the quality cutoffs
	qualityTarget := clientScorePerformanceTargets[RankModeQuality]
	speedTest := &ProviderRankingNumber{
		Name:       ProviderStatusNumberSpeedTest,
		HasMinimum: true,
		Minimum:    float64(qualityTarget.bytesPerSecondCutoff),
	}
	if facts.hasSpeedTest {
		speedTest.HasValue = true
		speedTest.Value = float64(facts.maxBytesPerSecond)
		speedTest.Passes = qualityTarget.bytesPerSecondCutoff <= facts.maxBytesPerSecond
		speedTest.Explanation = fmt.Sprintf("Speed measured through this device: %s. Faster connections are offered more often; below %s clients prefer other providers.", formatProviderStatusBytesPerSecond(facts.maxBytesPerSecond), formatProviderStatusBytesPerSecond(qualityTarget.bytesPerSecondCutoff))
	} else {
		speedTest.Explanation = "No speed test yet. Until one completes, clients are offered this device much less often."
	}
	status.Ranking = append(status.Ranking, speedTest)

	latency := &ProviderRankingNumber{
		Name:       ProviderStatusNumberLatency,
		HasMaximum: true,
		Maximum:    float64(qualityTarget.relativeLatencyMillisCutoff),
	}
	if facts.hasLatencyTest {
		latency.HasValue = true
		latency.Value = float64(facts.minRelativeLatencyMillis)
		latency.Passes = facts.minRelativeLatencyMillis <= qualityTarget.relativeLatencyMillisCutoff
		latency.Explanation = fmt.Sprintf("Delay measured above what is expected for this location: %d ms. Lower delay is offered more often; above %d ms clients prefer other providers.", facts.minRelativeLatencyMillis, qualityTarget.relativeLatencyMillisCutoff)
	} else {
		latency.Explanation = "No delay measurement yet. Until one completes, clients are offered this device much less often."
	}
	status.Ranking = append(status.Ranking, latency)

	// what each mode draws and orders the provider by
	if !providerStatusOutOfPoolReasons[evaluation.reason] {
		clientScore := evaluation.clientScore
		for _, mode := range []struct {
			rankMode   RankMode
			weightName string
			tierName   string
			label      string
		}{
			{rankMode: RankModeQuality, weightName: ProviderStatusNumberWeightQuality, tierName: ProviderStatusNumberTierQuality, label: "quality"},
			{rankMode: RankModeSpeed, weightName: ProviderStatusNumberWeightSpeed, tierName: ProviderStatusNumberTierSpeed, label: "speed"},
		} {
			native := clientScore.PassesMinimums[mode.rankMode]
			weight := float64(clientScore.ScaledWeights[mode.rankMode])
			weightNumber := &ProviderRankingNumber{
				Name:     mode.weightName,
				HasValue: true,
				Value:    weight,
				Passes:   native,
			}
			switch {
			case native:
				weightNumber.Explanation = fmt.Sprintf("Selection weight for %s requests: %.3f. It multiplies reliability, speed and passed checks; clients are offered providers with a higher weight more often.", mode.label, weight)
			case clientScore.Online:
				weightNumber.Explanation = fmt.Sprintf("Not in the %s pool right now, so %s requests reach this device only when that pool runs out.", mode.label, mode.label)
			default:
				weightNumber.Explanation = fmt.Sprintf("Not offered for %s requests right now.", mode.label)
			}
			status.Ranking = append(status.Ranking, weightNumber)

			tier := clientScore.Tiers[mode.rankMode]
			status.Ranking = append(status.Ranking, &ProviderRankingNumber{
				Name:        mode.tierName,
				HasValue:    true,
				Value:       float64(tier),
				HasMaximum:  true,
				Maximum:     float64(MaxNativeClientScoreTier),
				Passes:      tier <= MaxNativeClientScoreTier,
				Explanation: fmt.Sprintf("Tier for %s requests: %d. Clients try lower tiers first; 0 is best and %d means past the speed or delay cutoff.", mode.label, tier, ClientScoreCutoffTier),
			})
		}
	}

	// where clients find it
	if countryCode := normalizeCountryCode(facts.publishedCountryCode); countryCode != "" {
		country := &ProviderStatusCountry{
			CountryCode:         countryCode,
			Country:             facts.countryName,
			ObservedCountryCode: countFilter.countryCodes[facts.clientId],
		}
		name := facts.countryName
		if name == "" {
			name = countryCode
		}
		country.Explanation = fmt.Sprintf("Clients who choose %s can be offered this device.", name)
		if facts.connectionCountryName != "" {
			country.Explanation = fmt.Sprintf("Clients who choose %s can be offered this device: its network measurements fit that country rather than %s, where its internet address is listed.", name, facts.connectionCountryName)
		} else if country.ObservedCountryCode != "" && country.ObservedCountryCode != countryCode {
			country.Explanation = fmt.Sprintf("Clients who choose %s can be offered this device. The latest network check saw this connection exit in %s.", name, country.ObservedCountryCode)
		}
		status.Country = country
	}
	return status
}

// Decides each of clientIds that is a provider client of networkId, with the
// bulk filter scoped to those ids. Others are left out.
func GetProviderStatuses(ctx context.Context, networkId server.Id, clientIds []server.Id) []*ProviderStatus {
	statuses := []*ProviderStatus{}
	if len(clientIds) == 0 {
		return statuses
	}
	allFacts := loadProviderStatusFacts(ctx, networkId, clientIds)
	if len(allFacts) == 0 {
		return statuses
	}
	factClientIds := make([]server.Id, 0, len(allFacts))
	for _, facts := range allFacts {
		factClientIds = append(factClientIds, facts.clientId)
	}
	addProviderIntentStates(ctx, networkId, allFacts)

	egressSettings := egressIndexSettings()
	minimums := providerReliabilityMinimums()
	// Quality as the score export's published ARIN decision serves it
	countFilter := newProviderQualityFilterForClients(ctx, factClientIds)
	// a network's providers cannot measure their countries, so the
	// URL-success rule, its kill switch and floor included, is the one the
	// score export decided Online by
	countFilter.onlineSuccessBaseline = getProviderOnlineSuccessBaseline(ctx)
	// the shares the score export weighted its lists by
	drawScales, err := readClientScoreDrawScales(ctx, factClientIds, egressSettings.CountryFloorRedisTimeout)
	if err != nil {
		glog.Errorf("[provider-status]read draw scales: %s\n", err)
	}
	countFilter.drawScales = drawScales
	now := server.NowUtc()
	for _, facts := range allFacts {
		evaluation := evaluateProviderStatus(facts, countFilter, egressSettings, minimums)
		statuses = append(statuses, newProviderStatus(facts, evaluation, countFilter, egressSettings, minimums, now))
	}
	return statuses
}

// The admission and ranking of the network's provider clients, at most
// ProviderStatusMaxClients of them in client id order, and how many there
// are. The histograms are not part of it.
func GetNetworkProviderStatuses(ctx context.Context, networkId server.Id) *ProviderStatusesResult {
	clientIds, truncated, total := listNetworkProviderClientIds(ctx, networkId, ProviderStatusMaxClients, ProviderStatusMaxCountedClients)
	return &ProviderStatusesResult{
		Providers:    GetProviderStatuses(ctx, networkId, clientIds),
		Truncated:    truncated,
		TotalClients: total,
	}
}

// Lists the network's provider clients (active, top level, any provide key) in
// client id order: at most limit, whether there were more, and how many there
// are, counted up to countLimit. One statement reads both, so the count holds
// every listed client. The count is the list's filter without its order,
// bounded by countLimit: one scan of the network's top-level clients by the
// network_id indexes, and one provide_key primary key probe per client.
func listNetworkProviderClientIds(ctx context.Context, networkId server.Id, limit int, countLimit int) (clientIds []server.Id, truncated bool, total int) {
	clientIds = []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				listed_client.client_id,
				(
					SELECT COUNT(*)
					FROM (
						SELECT 1
						FROM network_client
						WHERE
							network_client.network_id = $1 AND
							network_client.active = true AND
							network_client.source_client_id IS NULL AND
							EXISTS (
								SELECT 1 FROM provide_key
								WHERE provide_key.client_id = network_client.client_id
							)
						LIMIT $3
					) AS counted_client
				)
			FROM (
				SELECT network_client.client_id
				FROM network_client
				WHERE
					network_client.network_id = $1 AND
					network_client.active = true AND
					network_client.source_client_id IS NULL AND
					EXISTS (
						SELECT 1 FROM provide_key
						WHERE provide_key.client_id = network_client.client_id
					)
				ORDER BY network_client.client_id
				LIMIT $2
			) AS listed_client
			ORDER BY listed_client.client_id
			`,
			networkId,
			limit+1,
			countLimit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId, &total))
				clientIds = append(clientIds, clientId)
			}
		})
	})
	// with no row the network has no provider client, and the count is 0
	if limit < len(clientIds) {
		clientIds = clientIds[:limit]
		truncated = true
	}
	return
}

// What a status may say about one client id of a network, in one indexed
// read: whether it is a client a status decides (an active, top-level client
// of the network, as loadProviderStatusFacts reads them) and whether it is a
// provider client, one GetNetworkProviderStatuses lists (any provide key). An
// unknown id and a client of another network are neither, alike.
func GetProviderStatusClient(ctx context.Context, networkId server.Id, clientId server.Id) (client bool, provider bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				EXISTS (
					SELECT 1 FROM provide_key
					WHERE provide_key.client_id = network_client.client_id
				)
			FROM network_client
			WHERE
				network_client.client_id = $1 AND
				network_client.network_id = $2 AND
				network_client.active = true AND
				network_client.source_client_id IS NULL
			`,
			clientId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				client = true
				server.Raise(result.Scan(&provider))
			}
		})
	})
	return
}

// One provider client of the network, nil when it is not one.
func GetClientProviderStatus(ctx context.Context, networkId server.Id, clientId server.Id) *ProviderStatus {
	statuses := GetProviderStatuses(ctx, networkId, []server.Id{clientId})
	if len(statuses) == 0 {
		return nil
	}
	return statuses[0]
}
