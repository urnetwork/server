// Describe a network's mail records and decide when to retry, surface or repair a finding.
package model

import (
	"context"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
)

// Public DNS facts only. The session's network selects the rows.
type MailRecords struct {
	Domains []*MailDomain `json:"domains"`
	Fixes   []string      `json:"fixes"`
}

// Group the displayed records and next action for a single domain.
type MailDomain struct {
	Departed     int64               `json:"departed,omitempty"`
	Management   string              `json:"management,omitempty"`
	Stage        string              `json:"stage,omitempty"`
	Since        int64               `json:"since,omitempty"`
	Hold         string              `json:"hold,omitempty"`
	Observations []*MailRecordChange `json:"observations,omitempty"`
	History      []*MailRecordChange `json:"history,omitempty"`
	Domain       string              `json:"domain"`
	Kind         string              `json:"kind"`
	Prompt       string              `json:"prompt"`
	Device       string              `json:"device"`
	Checked      int64               `json:"checked"`
	Records      []*MailRecord       `json:"records"`
	// Round active verification up to a whole Unix millisecond.
	// Only an admin reviewing an unmanaged domain receives this time.
	VerifiedSince int64 `json:"verified_since,omitempty"`
}

// Show the expected and observed answers together with the reason for any difference.
type MailRecord struct {
	Owner   string `json:"owner"`
	Type    string `json:"type"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
	Want    string `json:"want"`
	Have    string `json:"have"`
	FixedBy string `json:"fixed_by,omitempty"`
	Fixed   int64  `json:"fixed,omitempty"`
}

// Control batch size, observation deadlines, cache grace and repair limits.
type MailDnsSettings struct {
	BatchSize     int
	CheckTimeout  time.Duration
	StaleAfter    time.Duration
	NowInterval   time.Duration
	PollInterval  time.Duration
	PollDuration  time.Duration
	GraceLimit    time.Duration
	FirstRetry    time.Duration
	SecondRetry   time.Duration
	Daily         time.Duration
	RepairMinimum int
	// How often in a row a pass tries a network whose check or repair fails, before it goes on without it, and how many
	// such networks it goes past: with more, the fault is not a network's own.
	NetworkTries   int
	FailedNetworks int
	// Current UTC calendar window and transition limit, shared with the enrolled reader.
	HistoryDays      int
	ObservationLimit int
	DepartureDays    int
	// Worker and monitor schedules. The worker's own DNS queries use a shorter deadline.
	WorkerTimeout   time.Duration
	MonitorInterval time.Duration
	// How long a monitor's report of a shared fault stands with no other: a few of its hourly checks.
	SharedFaultTimeout time.Duration
	ResolverTimeout    time.Duration
	// Uniform domain jitter is one bucket times the retry interval divided by the scale.
	JitterBuckets uint32
	JitterScale   int64
	// The circuit breaker also permits up to this reciprocal fraction of the networks.
	RepairDenominator int
	// How long an operator's release of a blocked repair kind waits for its pass.
	RepairReleaseTimeout time.Duration
	// DNS transport and RR wire limits. Altering these changes the format contract.
	DnsUdpMaxBytes  int
	DnsEdnsMaxBytes uint16
	SpfMaxBytes     int
	DmarcMaxBytes   int
	// MTA-STS policy ceilings and required ages.
	PolicyMaxBytes  int
	RootPolicyAge   time.Duration
	CustomPolicyAge time.Duration
	// Managed DMARC promotion uses complete reporting days and both failure thresholds.
	PolicyObservation        time.Duration
	PolicyStepDays           int
	ReportWindowDays         int
	ReportMinDays            int
	ReportMinSources         int
	ReportMinMessages        int64
	ReportMinFailures        int64
	ReportFailureDenominator int64
	// Only aggregate prefixes of these exact lengths can be stored or displayed.
	ReportIPv4PrefixBits int
	ReportIPv6PrefixBits int
}

// Set the initial polling intervals and the bounds used by the repair worker.
func DefaultMailDnsSettings() *MailDnsSettings {
	history := sidecar.DefaultMailRecordHistorySettings()
	return &MailDnsSettings{
		BatchSize: 64, CheckTimeout: 10 * time.Second, StaleAfter: 10 * time.Minute,
		NowInterval: time.Minute, PollInterval: 30 * time.Second, PollDuration: 10 * time.Minute,
		GraceLimit: 24 * time.Hour, FirstRetry: time.Hour, SecondRetry: 6 * time.Hour,
		Daily: 24 * time.Hour, RepairMinimum: 50, NetworkTries: 4, FailedNetworks: 16,
		HistoryDays: history.HistoryDays, ObservationLimit: history.ObservationLimit, DepartureDays: 90,
		WorkerTimeout: 15 * time.Minute, MonitorInterval: time.Hour, ResolverTimeout: 2 * time.Second,
		SharedFaultTimeout: 3 * time.Hour,
		JitterBuckets:      1000, JitterScale: 20000, RepairDenominator: 100, RepairReleaseTimeout: 24 * time.Hour,
		DnsUdpMaxBytes: 512, DnsEdnsMaxBytes: 1232, SpfMaxBytes: 450, DmarcMaxBytes: 255,
		PolicyMaxBytes: 64 * 1024, RootPolicyAge: 14 * 24 * time.Hour, CustomPolicyAge: 24 * time.Hour,
		PolicyObservation: 24 * time.Hour, PolicyStepDays: 30, ReportWindowDays: 30,
		ReportMinDays: 14, ReportMinSources: 2, ReportMinMessages: 100,
		ReportMinFailures: 10, ReportFailureDenominator: 200,
		ReportIPv4PrefixBits: 24, ReportIPv6PrefixBits: 48,
	}
}

// A reader without its own limits follows the same default settings as the worker.
func (self *MailDnsSettings) effective() *MailDnsSettings {
	if self == nil {
		return DefaultMailDnsSettings()
	}
	return self
}

// The authority and the two reserved validators are independent observations.
// No public recursive service participates, even for a receive-only burner.
type MailDnsQuestion struct {
	MxHosts []string
	Domain  string
	Owner   string
	Type    string
	Want    string
	Kind    string
	Private bool
	// A former owner's public record requires DNS evidence only.
	Departed bool
}

// Capture an answer and the positive or negative cache lifetimes that may delay a change.
type MailDnsObservation struct {
	Have        string
	State       string
	Reason      string
	ReplacedTtl time.Duration
	SoaMinimum  time.Duration
	SoaTtl      time.Duration
}

// Keep authority observations separate from the two validating resolvers.
type MailDnsEvidence struct {
	Authorities []MailDnsObservation
	Validators  [2]MailDnsObservation
}

// Collect the independent observations for one expected record.
type MailDnsReader interface {
	ReadMailRecord(ctx context.Context, question MailDnsQuestion) MailDnsEvidence
}

// Track the public record alongside its private failure, retry and departure history.
type mailDnsCheck struct {
	MailRecord
	domain       string
	kind         string
	firstFail    *time.Time
	lastCheck    time.Time
	lastPass     *time.Time
	failCount    int
	fixedTime    *time.Time
	graceUntil   *time.Time
	cacheSeconds int
	departTime   *time.Time
	repairKind   string
	repairPass   *time.Time
}

// Bound the grace period using the replaced record and the prior negative cache lifetime.
func (self *mailDnsCheck) grace(settings *MailDnsSettings, written time.Time, previous MailDnsObservation) {
	window := max(previous.ReplacedTtl, min(previous.SoaMinimum, previous.SoaTtl))
	until := written.Add(min(window, settings.GraceLimit))
	if self.graceUntil == nil || self.graceUntil.Before(until) {
		self.graceUntil = &until
	}
}

// A change at a customer host first becomes visible to us through the
// authorities. The old answer and the old negative cache bound the wait.
func (self *mailDnsCheck) cacheGrace(settings *MailDnsSettings, now time.Time, evidence MailDnsEvidence) {
	if self.kind != "custom" || len(evidence.Authorities) == 0 {
		return
	}
	first := evidence.Authorities[0]
	var cache time.Duration
	for _, answer := range evidence.Authorities {
		if answer.State == "unreachable" || answer.State == "bogus" || answer.Have != first.Have {
			return
		}
		cache = max(cache, answer.ReplacedTtl, min(answer.SoaTtl, answer.SoaMinimum))
	}
	if !self.lastCheck.IsZero() && self.Have != first.Have && self.cacheSeconds > 0 {
		self.grace(settings, now, MailDnsObservation{ReplacedTtl: time.Duration(self.cacheSeconds) * time.Second})
	}
	self.cacheSeconds = int(min(cache, settings.GraceLimit) / time.Second)
}

// Allow a previous answer to remain in caches until the grace deadline.
func (self *mailDnsCheck) pending(now time.Time) bool {
	return self.graceUntil != nil && now.Before(*self.graceUntil)
}

// A correct customer record can point to a faulty service-owned target.
// Keep that outage visible without assigning the customer a repair.
func (self *mailDnsCheck) operatorFault() bool {
	return self.Reason == mailDnsSpfTarget || self.Reason == mailDnsManagedTarget
}

// A person's own fault that lasts. An operators' fault never counts as one, however long it stands.
func (self *mailDnsCheck) persistent(settings *MailDnsSettings) bool {
	return !self.operatorFault() && self.standing(settings)
}

// Require repeated failures separated by the retry interval appropriate to the finding.
func (self *mailDnsCheck) standing(settings *MailDnsSettings) bool {
	if self.firstFail == nil || self.failCount < 2 {
		return false
	}
	minimum := settings.FirstRetry
	if self.State == "unreachable" {
		minimum = settings.SecondRetry
	}
	return self.lastCheck.Sub(*self.firstFail) >= minimum
}

// Identify TLSA and DKIM records whose values represent key material.
func (self *mailDnsCheck) key() bool {
	return self.Type == "TLSA" || self.Type == "TXT" && strings.Contains(self.Owner, "._domainkey.")
}

// Decide whether to hide a transient failure or direct the next action to the responsible party.
func (self *mailDnsCheck) prompt(settings *MailDnsSettings, admin bool) string {
	if self.State == "bogus" && self.kind != "custom" && !self.operatorFault() {
		return "ours"
	}
	// A person's fix shows until the name servers agree, and a device's own where the fault had lasted long enough to
	// prompt someone: a key put back before that prompted no one. The server's own repair asks no one for anything
	// (CO-87), and stands in the history alone.
	if self.State == "propagating" && (self.FixedBy == "person" || self.FixedBy == "device" && self.standing(settings)) {
		return "checking"
	}
	if self.State == "propagating" {
		return "hidden"
	}
	if !self.standing(settings) {
		return "hidden"
	}
	if self.operatorFault() || self.kind != "custom" && !self.key() {
		return "ours"
	}
	if !admin {
		return "ask_admin"
	}
	return "fix"
}

// Apply the observation and update the failure history used by the next check.
func (self *mailDnsCheck) observe(settings *MailDnsSettings, now time.Time, finding MailDnsObservation) {
	previous := self.State
	// Give the domain its own retry window when a shared outage clears.
	if self.operatorFault() != (finding.Reason == mailDnsSpfTarget || finding.Reason == mailDnsManagedTarget) {
		self.firstFail, self.failCount = nil, 0
	}
	self.State, self.Reason, self.Have = finding.State, finding.Reason, finding.Have
	self.lastCheck = now
	switch self.State {
	case "ok", "by_design", "note":
		self.lastPass = &now
		self.firstFail, self.failCount = nil, 0
	case "propagating":
		self.firstFail, self.failCount = nil, 0
	default:
		if self.pending(now) {
			// Both of a prompt's two failures come past the window, so one inside it, a stored row that the server is
			// about to write again above all, counts for neither.
			return
		}
		if self.firstFail == nil || (previous == "unreachable") != (self.State == "unreachable") {
			self.firstFail, self.failCount = &now, 0
		}
		self.failCount++
	}
}

// Honor cache grace first, then select the retry or routine polling deadline.
// The retries count from the first failure and not by checks: those of a
// domain's setup come every 30 seconds, and must not use the retries up.
func (self *mailDnsCheck) nextCheck(settings *MailDnsSettings) time.Time {
	if self.pending(self.lastCheck) {
		return *self.graceUntil
	}
	delay := settings.Daily
	if self.firstFail != nil {
		failing := self.lastCheck.Sub(*self.firstFail)
		if failing < settings.FirstRetry {
			delay = settings.FirstRetry
		} else if failing < settings.FirstRetry+settings.SecondRetry {
			delay = settings.SecondRetry
		}
	}
	hash := fnv.New32a()
	hash.Write([]byte(self.domain))
	var jitter time.Duration
	if settings.JitterBuckets != 0 && settings.JitterScale > 0 {
		jitter = time.Duration(hash.Sum32()%settings.JitterBuckets) * (delay / time.Duration(settings.JitterScale))
	}
	return self.lastCheck.Add(delay + jitter)
}

// A single validator never establishes a fault. A signed denial is a
// finding, a transport error is not a denial. Hosted bogus chains page at once.
func (self *mailDnsCheck) finding(now time.Time, evidence MailDnsEvidence) MailDnsObservation {
	if len(evidence.Authorities) == 0 {
		return MailDnsObservation{State: "unreachable", Reason: "no_authority"}
	}
	result := evidence.Authorities[0]
	disagree := false
	for _, answer := range evidence.Authorities {
		if answer.State == "bogus" && self.kind != "custom" {
			return answer
		}
		if answer.State != result.State || answer.Have != result.Have {
			disagree = true
			if result.State == "ok" || answer.State == "unreachable" {
				result = answer
			}
		}
	}
	first, second := evidence.Validators[0], evidence.Validators[1]
	if result.State == "ok" && first.State != "" && first.State != "ok" && first.State == second.State {
		result = first
	}
	if self.pending(now) && (disagree || result.State != "ok" || first.State != "ok" || second.State != "ok") {
		if result.State != "bogus" || self.kind == "custom" {
			result.State, result.Reason = "propagating", "waiting_for_dns"
		}
	}
	if result.State == "ok" && result.Reason == mailDnsNoReceiver {
		result.State = "by_design"
	}
	return result
}

// Compare unordered record sets without duplicates or changes to the input slice.
func mailDnsCanonicalValues(values []string) string {
	ordered := slices.Clone(values)
	slices.Sort(ordered)
	return strings.Join(slices.Compact(ordered), "\n")
}

// Stop a repair kind when its network count exceeds both the absolute and proportional limits.
func mailDnsRepairBlocked(settings *MailDnsSettings, count int, networks int) bool {
	return settings.RepairDenominator <= 0 || count > max(settings.RepairMinimum, networks/settings.RepairDenominator)
}
