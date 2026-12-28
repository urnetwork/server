// The log of credentials accepted without their revocation check (decision 3,
// revocation_check.go): a summary line, and a sampled line per credential
// (owner decision 2026-12-14, "Alert + sampled log"), so that a window of
// unchecked acceptances can be audited after the fact. The counter
// urnetwork_session_check_unavailable_total says how many credentials were
// accepted unchecked, not which. On 2026-12-13 a regression of the Redis pools
// accepted about 1.04M credentials unchecked in 19.8 hours, 3.8 times the day
// before, and whether any of them had been revoked could only be estimated.
//
// Each sample is one line in the process's log:
//
//	[session]unchecked acceptance sample at=<time> path=<path> credential=<client|session> reason=<first|sampled> client=<id> root=<id> session=<id> network=<id> issued=<time>
//
// A sample is taken of:
//   - each credential's first unchecked acceptance in a window
//     (CredentialWindow, aligned to the clock), so every credential accepted
//     unchecked is named at least once a window while the bound allows;
//   - one in SampleOneIn of the other unchecked acceptances, for how often the
//     same credentials were accepted.
//
// Bounded: a process samples at most MaxFirstSamplesPerSecond firsts a
// second, with a burst of MaxFirstSampleBurst, and the one-in-N samples have a
// smaller budget of their own. A sample over its bound is dropped and counted
// in the summary line; a credential whose first sample was dropped stays
// unnamed for its window, so its next unchecked acceptance is a first again.
// A window remembers at most MaxWindowCredentials credentials.
//
// Privacy. "No logs" means no logs of customer activity, and no log line
// carries an unhashed id (owner 2026-12-08). A sample names its credential
// only by ids, which the process's log scrubber (server scrub.go) writes as
// keyed hashes, "h:" and 12 hex digits, under the deployment's key, whose
// period key rotates every week; a process without the key writes a marker
// instead. A sample carries no token material, no address, no place and
// nothing of the traffic: the time, the auth path, the credential kind, the
// hashed ids of the client, its root client, its session and its network, and
// the credential's issue time, which decides whether a network-wide revocation
// (a password change, sign out everywhere) covers it. Samples exist only while
// Redis does not answer revocation checks, and are kept only as long as the
// log store keeps logs. `bringyourctl log unchecked-audit` checks a list of
// revoked ids against them, computing each id's token with the same key.
//
// Process-wide, as the counter is: an unchecked acceptance is noted from the
// package's functions, which no instance owns. Safe for concurrent use.
package session

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Starts a sample line, before its fields.
const UncheckedAcceptanceSampleTag = "[session]unchecked acceptance sample"

// Why a sample was taken.
const (
	UncheckedAcceptanceSampleFirst   = "first"
	UncheckedAcceptanceSampleSampled = "sampled"
)

// The text of an absent id or time in a sample line.
const uncheckedAcceptanceSampleAbsent = "-"

type UncheckedAcceptanceLogSettings struct {
	// The summary line of the process's unchecked acceptances is written at
	// most once per this interval, so an outage does not log a line per
	// request.
	SummaryInterval time.Duration
	// Each credential's first unchecked acceptance in a window this long is
	// sampled. Windows are aligned to the clock. Non-positive takes no firsts.
	CredentialWindow time.Duration
	// One in this many unchecked acceptances is sampled besides the firsts.
	// Non-positive samples only the firsts.
	SampleOneIn int
	// The most credentials one window remembers; past it, a credential is not a
	// first until the next window. Non-positive takes no firsts.
	MaxWindowCredentials int
	// The most firsts the process samples a second, and the burst above that
	// rate. Non-positive samples none.
	MaxFirstSamplesPerSecond float64
	MaxFirstSampleBurst      int
	// The most one-in-N samples the process writes a second, and the burst
	// above that rate, a budget of their own: repeats of credentials already
	// named never crowd out the credentials not named yet. Non-positive
	// samples none.
	MaxOneInSamplesPerSecond float64
	MaxOneInSampleBurst      int
}

// The summary as before, every 30 seconds. Ten minutes names a credential
// that keeps being accepted unchecked through a storm (a lease recheck that
// goes unanswered retries 5 to 75 seconds later) about six times an hour, and
// puts the acceptances after a revocation within ten minutes of a named one.
// On 2026-12-13 the busiest hour accepted 152.8k credentials unchecked across
// the fleet, about 42 a second; one stalled connect process accepts thousands
// in a few seconds. Ten firsts a second with a burst of 500, and one repeat a
// second with a burst of 50, keep a process's lines to at most about 40k an
// hour when every check it makes goes unanswered, and a window's credentials
// to about 6,500, under the window's bound of 10,000.
func DefaultUncheckedAcceptanceLogSettings() *UncheckedAcceptanceLogSettings {
	return &UncheckedAcceptanceLogSettings{
		SummaryInterval:          30 * time.Second,
		CredentialWindow:         10 * time.Minute,
		SampleOneIn:              100,
		MaxWindowCredentials:     10000,
		MaxFirstSamplesPerSecond: 10,
		MaxFirstSampleBurst:      500,
		MaxOneInSamplesPerSecond: 1,
		MaxOneInSampleBurst:      50,
	}
}

// One sampled unchecked acceptance, as its line names it. An id is its text
// in the line: the canonical form as the process writes it, a token ("h:" and
// 12 hex digits) as the scrubber writes it, or a marker such as "[id]" from a
// process without the scrubber's key; "" when the credential has none.
type UncheckedAcceptanceSample struct {
	At           time.Time
	Path         string
	Credential   string
	Reason       string
	ClientId     string
	RootClientId string
	SessionId    string
	NetworkId    string
	// zero when the credential carries none
	IssueTime time.Time
}

// The sample of byJwt's acceptance at now. The root is named only when it is
// another client.
func newUncheckedAcceptanceSample(now time.Time, path string, byJwt *ByJwt, reason string) *UncheckedAcceptanceSample {
	idText := func(id *server.Id) string {
		if id == nil {
			return ""
		}
		return id.String()
	}
	sample := &UncheckedAcceptanceSample{
		At:         now.UTC().Truncate(time.Second),
		Path:       path,
		Credential: revocationCheckCredential(byJwt),
		Reason:     reason,
		ClientId:   idText(byJwt.ClientId),
		SessionId:  idText(byJwt.SessionId),
		NetworkId:  byJwt.NetworkId.String(),
		IssueTime:  byJwt.CreateTime.UTC().Truncate(time.Second),
	}
	if byJwt.RootClientId != nil && (byJwt.ClientId == nil || *byJwt.RootClientId != *byJwt.ClientId) {
		sample.RootClientId = byJwt.RootClientId.String()
	}
	return sample
}

// The sample's line, without its newline.
func (self *UncheckedAcceptanceSample) LogLine() string {
	text := func(value string) string {
		if value == "" {
			return uncheckedAcceptanceSampleAbsent
		}
		return value
	}
	timeText := func(value time.Time) string {
		if value.IsZero() {
			return uncheckedAcceptanceSampleAbsent
		}
		return value.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf(
		"%s at=%s path=%s credential=%s reason=%s client=%s root=%s session=%s network=%s issued=%s",
		UncheckedAcceptanceSampleTag,
		timeText(self.At),
		text(self.Path),
		text(self.Credential),
		text(self.Reason),
		text(self.ClientId),
		text(self.RootClientId),
		text(self.SessionId),
		text(self.NetworkId),
		timeText(self.IssueTime),
	)
}

// The sample a log line carries, wherever its tag stands in the line (an
// exported log puts its own time and labels before it), or false when the
// line carries none or an unreadable one.
func ParseUncheckedAcceptanceSample(line string) (*UncheckedAcceptanceSample, bool) {
	_, fieldsText, found := strings.Cut(line, UncheckedAcceptanceSampleTag+" ")
	if !found {
		return nil, false
	}
	values := map[string]string{}
	for _, field := range strings.Fields(fieldsText) {
		name, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		if value == uncheckedAcceptanceSampleAbsent {
			value = ""
		}
		values[name] = value
	}
	parseTime := func(name string) (time.Time, bool) {
		value := values[name]
		if value == "" {
			return time.Time{}, true
		}
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return time.Time{}, false
		}
		return parsed.UTC(), true
	}
	at, ok := parseTime("at")
	if !ok || at.IsZero() {
		return nil, false
	}
	issueTime, ok := parseTime("issued")
	if !ok {
		return nil, false
	}
	return &UncheckedAcceptanceSample{
		At:           at,
		Path:         values["path"],
		Credential:   values["credential"],
		Reason:       values["reason"],
		ClientId:     values["client"],
		RootClientId: values["root"],
		SessionId:    values["session"],
		NetworkId:    values["network"],
		IssueTime:    issueTime,
	}, true
}

// What one summary line reports.
type uncheckedAcceptanceSummary struct {
	// unchecked acceptances since the last summary
	count int64
	// the path of the last one
	path    string
	sampled int64
	dropped int64
}

// The credential a window remembers: the most specific id it carries.
type uncheckedAcceptanceCredential struct {
	kind byte
	id   server.Id
}

func uncheckedAcceptanceCredentialOf(byJwt *ByJwt) uncheckedAcceptanceCredential {
	if byJwt.ClientId != nil {
		return uncheckedAcceptanceCredential{kind: 'c', id: *byJwt.ClientId}
	}
	if byJwt.SessionId != nil {
		return uncheckedAcceptanceCredential{kind: 's', id: *byJwt.SessionId}
	}
	return uncheckedAcceptanceCredential{kind: 'n', id: byJwt.NetworkId}
}

type uncheckedAcceptanceLog struct {
	settings     *UncheckedAcceptanceLogSettings
	firstBucket  *server.TokenBucket
	oneInBucket  *server.TokenBucket
	writeSample  func(sample *UncheckedAcceptanceSample)
	writeSummary func(summary uncheckedAcceptanceSummary)

	sampled atomic.Int64
	dropped atomic.Int64

	stateLock    sync.Mutex
	acceptances  uint64
	summaryTime  time.Time
	summaryCount int64
	windowStart  time.Time
	// the credentials sampled as firsts in the window
	windowCredentials map[uncheckedAcceptanceCredential]struct{}
}

func newUncheckedAcceptanceLog(
	settings *UncheckedAcceptanceLogSettings,
	writeSample func(sample *UncheckedAcceptanceSample),
	writeSummary func(summary uncheckedAcceptanceSummary),
) *uncheckedAcceptanceLog {
	return &uncheckedAcceptanceLog{
		settings:          settings,
		firstBucket:       server.NewTokenBucket(settings.MaxFirstSamplesPerSecond, settings.MaxFirstSampleBurst),
		oneInBucket:       server.NewTokenBucket(settings.MaxOneInSamplesPerSecond, settings.MaxOneInSampleBurst),
		writeSample:       writeSample,
		writeSummary:      writeSummary,
		windowCredentials: map[uncheckedAcceptanceCredential]struct{}{},
	}
}

// The process's log, swapped only by tests.
var uncheckedAcceptances atomic.Pointer[uncheckedAcceptanceLog]

func init() {
	uncheckedAcceptances.Store(newUncheckedAcceptanceLog(
		DefaultUncheckedAcceptanceLogSettings(),
		func(sample *UncheckedAcceptanceSample) {
			glog.Infof("%s\n", sample.LogLine())
		},
		func(summary uncheckedAcceptanceSummary) {
			glog.Warningf(
				"[session]%d credentials accepted without their revocation check since the last report (last on %s): Redis did not answer within the check budget, %s (%s on the hosted path) (decision 3); %d sampled, %d samples over the bound dropped\n",
				summary.count,
				summary.path,
				RevocationCheckBudget,
				HostedRevocationCheckBudget,
				summary.sampled,
				summary.dropped,
			)
		},
	))
}

// Notes one credential accepted unchecked at now on path: counts it toward the
// summary, and samples it when it is its credential's first in the window or
// the one in SampleOneIn, within the bound. Writes outside the state lock.
func (self *uncheckedAcceptanceLog) note(now time.Time, path string, byJwt *ByJwt) {
	credential := uncheckedAcceptanceCredentialOf(byJwt)
	var windowStart time.Time
	if 0 < self.settings.CredentialWindow {
		windowStart = now.Truncate(self.settings.CredentialWindow)
	}
	first := false
	oneIn := false
	var summary *uncheckedAcceptanceSummary
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		self.acceptances += 1
		self.summaryCount += 1
		if 0 < self.settings.CredentialWindow && 0 < self.settings.MaxWindowCredentials {
			if !windowStart.Equal(self.windowStart) {
				self.windowStart = windowStart
				clear(self.windowCredentials)
			}
			if _, seen := self.windowCredentials[credential]; !seen && len(self.windowCredentials) < self.settings.MaxWindowCredentials {
				first = true
				self.windowCredentials[credential] = struct{}{}
			}
		}
		oneIn = !first && 0 < self.settings.SampleOneIn && self.acceptances%uint64(self.settings.SampleOneIn) == 0
		if self.summaryTime.IsZero() || self.settings.SummaryInterval <= now.Sub(self.summaryTime) {
			summary = &uncheckedAcceptanceSummary{
				count: self.summaryCount,
				path:  path,
			}
			self.summaryCount = 0
			self.summaryTime = now
		}
	}()

	if first {
		if self.firstBucket.Take(now) {
			self.sampled.Add(1)
			self.writeSample(newUncheckedAcceptanceSample(now, path, byJwt, UncheckedAcceptanceSampleFirst))
		} else {
			self.dropped.Add(1)
			// unnamed this window: its next acceptance is a first again
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if windowStart.Equal(self.windowStart) {
					delete(self.windowCredentials, credential)
				}
			}()
		}
	} else if oneIn {
		if self.oneInBucket.Take(now) {
			self.sampled.Add(1)
			self.writeSample(newUncheckedAcceptanceSample(now, path, byJwt, UncheckedAcceptanceSampleSampled))
		} else {
			self.dropped.Add(1)
		}
	}
	if summary != nil {
		summary.sampled = self.sampled.Swap(0)
		summary.dropped = self.dropped.Swap(0)
		self.writeSummary(*summary)
	}
}
