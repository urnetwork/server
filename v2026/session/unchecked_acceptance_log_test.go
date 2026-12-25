package session

// Owner decision 2026-12-14, "Alert + sampled log": every credential accepted
// without its revocation check (decision 3) is sampled into the process's log
// by its ids, within a bound, so a window of unchecked acceptances can be
// checked against the credentials revoked in it. These tests need neither
// PostgreSQL nor Redis.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The samples and summaries a test's log wrote.
type testingUncheckedAcceptanceCapture struct {
	stateLock sync.Mutex
	samples   []*UncheckedAcceptanceSample
	summaries []uncheckedAcceptanceSummary
}

func (self *testingUncheckedAcceptanceCapture) writeSample(sample *UncheckedAcceptanceSample) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.samples = append(self.samples, sample)
}

func (self *testingUncheckedAcceptanceCapture) writeSummary(summary uncheckedAcceptanceSummary) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.summaries = append(self.summaries, summary)
}

func (self *testingUncheckedAcceptanceCapture) written() ([]*UncheckedAcceptanceSample, []uncheckedAcceptanceSummary) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*UncheckedAcceptanceSample(nil), self.samples...), append([]uncheckedAcceptanceSummary(nil), self.summaries...)
}

// A log under settings that writes to a capture.
func testingUncheckedAcceptanceLog(settings *UncheckedAcceptanceLogSettings) (*uncheckedAcceptanceLog, *testingUncheckedAcceptanceCapture) {
	capture := &testingUncheckedAcceptanceCapture{}
	return newUncheckedAcceptanceLog(settings, capture.writeSample, capture.writeSummary), capture
}

// Makes the process's log one that writes to a capture, for the test.
func testingCaptureUncheckedAcceptances(t *testing.T, settings *UncheckedAcceptanceLogSettings) *testingUncheckedAcceptanceCapture {
	log, capture := testingUncheckedAcceptanceLog(settings)
	previous := uncheckedAcceptances.Swap(log)
	t.Cleanup(func() {
		uncheckedAcceptances.Store(previous)
	})
	return capture
}

func testingWindowCredentialCount(log *uncheckedAcceptanceLog) int {
	log.stateLock.Lock()
	defer log.stateLock.Unlock()
	return len(log.windowCredentials)
}

// Root cause (factury postmortem 2026-12-13-redis-ride-out-regression): about
// 1.04M credentials were accepted without their revocation check in 19.8
// hours, and whether any of them had been revoked could not be measured: an
// unchecked acceptance was counted, and logged only as a count every 30
// seconds, never by credential. Now a record check Redis does not answer
// writes a sample naming the credential by its ids, with the time, the path
// and the issue time a network-wide revocation is compared with.
func TestUncheckedRecordCheckWritesASampleOfTheCredential(t *testing.T) {
	defer Testing_SetRevocationRecordEnabled(true)()
	_, pop := server.Testing_StallAuthRedisDials(48)
	defer pop()
	capture := testingCaptureUncheckedAcceptances(t, DefaultUncheckedAcceptanceLogSettings())

	client := testingTaggedClientCredential()
	child := testingTaggedChildCredential(client)
	signIn := testingTaggedSessionCredential()
	cases := []struct {
		source        StateQuerySource
		credential    *ByJwt
		requireClient bool
		path          string
		label         string
		rootClientId  string
	}{
		// a top-level client is its own root, so the root is not named again
		{source: StateQueryApiControl, credential: client, requireClient: false, path: revocationCheckPathApi, label: revocationCheckCredentialClient, rootClientId: ""},
		{source: StateQueryConnectH1, credential: child, requireClient: true, path: revocationCheckPathConnectH1, label: revocationCheckCredentialClient, rootClientId: client.ClientId.String()},
		{source: StateQueryApiOther, credential: signIn, requireClient: false, path: revocationCheckPathApi, label: revocationCheckCredentialSession, rootClientId: ""},
	}
	start := time.Now()
	for _, c := range cases {
		if err := ValidateByJwtState(WithStateQuerySource(t.Context(), c.source), c.credential, c.requireClient); err != nil {
			t.Fatalf("an unanswered revocation check refused the credential: %v", err)
		}
	}
	end := time.Now()

	samples, _ := capture.written()
	if len(samples) != len(cases) {
		t.Fatalf("wrote %d samples for %d unchecked acceptances:\n%s", len(samples), len(cases), testingSampleLines(samples))
	}
	idText := func(id *server.Id) string {
		if id == nil {
			return ""
		}
		return id.String()
	}
	for i, c := range cases {
		sample := samples[i]
		if sample.Path != c.path || sample.Credential != c.label || sample.Reason != UncheckedAcceptanceSampleFirst {
			t.Errorf("sample %d is path %q credential %q reason %q, want %q %q first", i, sample.Path, sample.Credential, sample.Reason, c.path, c.label)
		}
		if sample.ClientId != idText(c.credential.ClientId) || sample.RootClientId != c.rootClientId || sample.SessionId != idText(c.credential.SessionId) || sample.NetworkId != c.credential.NetworkId.String() {
			t.Errorf("sample %d names client %q root %q session %q network %q", i, sample.ClientId, sample.RootClientId, sample.SessionId, sample.NetworkId)
		}
		if !sample.IssueTime.Equal(c.credential.CreateTime.UTC().Truncate(time.Second)) {
			t.Errorf("sample %d was issued %s, want the credential's %s", i, sample.IssueTime, c.credential.CreateTime)
		}
		if sample.At.Before(start.UTC().Truncate(time.Second)) || end.UTC().Before(sample.At) {
			t.Errorf("sample %d is at %s, outside the checks %s to %s", i, sample.At, start, end)
		}
	}
}

// The lease recheck path accepted 92% of the 2026-12-13 window's unchecked
// credentials: a transport's rechecks that Redis does not answer retry every
// 5 to 75 seconds. An hour of them names the credential once in each
// ten-minute window it was accepted unchecked in, not at every recheck.
func TestUncheckedLeaseRechecksNameTheCredentialOnceAWindow(t *testing.T) {
	defer Testing_SetRejectExpired(false)()
	synctest.Test(t, func(t *testing.T) {
		capture := testingCaptureUncheckedAcceptances(t, DefaultUncheckedAcceptanceLogSettings())
		check := &scriptedUncheckedLeaseCheck{answers: []leaseCheckAnswer{leaseCheckVerified}, otherwise: leaseCheckUnchecked}
		credential := scriptedLeaseCredential()
		lease, err := startAuthorizationLeaseWithCheck(context.Background(), credential, func(int) {}, nil, check.check)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		time.Sleep(time.Hour)
		synctest.Wait()

		calls, _ := check.calls()
		window := func(at time.Time) int64 {
			return at.Truncate(DefaultUncheckedAcceptanceLogSettings().CredentialWindow).Unix()
		}
		windows := map[int64]bool{}
		for _, call := range calls[1:] {
			windows[window(call)] = true
		}
		samples, _ := capture.written()
		if len(calls)-1 < 2*len(windows) {
			t.Fatalf("only %d unanswered rechecks in %d windows", len(calls)-1, len(windows))
		}
		if len(samples) != len(windows) {
			t.Fatalf("wrote %d samples of %d unanswered rechecks in %d windows", len(samples), len(calls)-1, len(windows))
		}
		for _, sample := range samples {
			if sample.Path != revocationCheckPathLease || sample.Reason != UncheckedAcceptanceSampleFirst || sample.ClientId != credential.ClientId.String() || sample.NetworkId != credential.NetworkId.String() {
				t.Errorf("a recheck's sample is %s", sample.LogLine())
			}
			if !windows[window(sample.At)] {
				t.Errorf("a sample at %s is in a window with no recheck, or another sample's", sample.At)
			}
			delete(windows, window(sample.At))
		}
	})
}

// A credential accepted unchecked over and over is sampled at its first
// acceptance in each window, and one acceptance in SampleOneIn besides.
func TestUncheckedAcceptanceSamplesTheFirstInAWindowAndOneInN(t *testing.T) {
	settings := DefaultUncheckedAcceptanceLogSettings()
	settings.MaxFirstSamplesPerSecond = 1000
	settings.MaxFirstSampleBurst = 1000
	settings.MaxOneInSamplesPerSecond = 1000
	settings.MaxOneInSampleBurst = 1000
	log, capture := testingUncheckedAcceptanceLog(settings)
	credential := testingTaggedClientCredential()
	window := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	for i := range 250 {
		log.note(window.Add(time.Duration(i)*time.Second), revocationCheckPathLease, credential)
	}
	samples, _ := capture.written()
	reasons := []string{}
	for _, sample := range samples {
		reasons = append(reasons, sample.Reason)
	}
	// the first, then the 100th and 200th acceptances
	if strings.Join(reasons, ",") != "first,sampled,sampled" {
		t.Fatalf("250 acceptances in one window wrote %v", reasons)
	}
	if !samples[1].At.Equal(window.Add(99*time.Second)) || !samples[2].At.Equal(window.Add(199*time.Second)) {
		t.Errorf("the one-in-100 samples are at %s and %s", samples[1].At, samples[2].At)
	}

	// the next window names it again
	log.note(window.Add(settings.CredentialWindow), revocationCheckPathLease, credential)
	samples, _ = capture.written()
	if len(samples) != 4 || samples[3].Reason != UncheckedAcceptanceSampleFirst || !samples[3].At.Equal(window.Add(settings.CredentialWindow)) {
		t.Fatalf("the next window's first acceptance wrote:\n%s", testingSampleLines(samples[3:]))
	}
	// another credential in the same window is a first of its own
	other := testingTaggedClientCredential()
	log.note(window.Add(settings.CredentialWindow+time.Second), revocationCheckPathApi, other)
	samples, _ = capture.written()
	if len(samples) != 5 || samples[4].Reason != UncheckedAcceptanceSampleFirst || samples[4].ClientId != other.ClientId.String() {
		t.Fatalf("another credential's first acceptance wrote:\n%s", testingSampleLines(samples[4:]))
	}
}

// The samples a process writes are bounded, however many credentials a stall
// accepts unchecked at once: at most the burst at once and the rate after it,
// and a window remembers at most its bound of credentials. A credential whose
// first sample the bound dropped is named at its next acceptance the bound
// allows, so a storm that lasts is still covered.
func TestUncheckedAcceptanceSamplesAreBounded(t *testing.T) {
	settings := DefaultUncheckedAcceptanceLogSettings()
	log, capture := testingUncheckedAcceptanceLog(settings)
	start := time.Date(2026, 12, 13, 15, 10, 0, 0, time.UTC)

	// a stall: 100,000 distinct credentials accepted unchecked in one instant
	credentials := []*ByJwt{}
	for range 100000 {
		credentials = append(credentials, testingTaggedClientCredential())
	}
	for _, credential := range credentials {
		log.note(start, revocationCheckPathLease, credential)
	}
	samples, summaries := capture.written()
	if len(samples) != settings.MaxFirstSampleBurst {
		t.Fatalf("100,000 acceptances in one instant wrote %d samples, want the burst of %d", len(samples), settings.MaxFirstSampleBurst)
	}
	if got := testingWindowCredentialCount(log); got != settings.MaxFirstSampleBurst {
		t.Fatalf("the window remembers %d credentials, want the %d it named", got, settings.MaxFirstSampleBurst)
	}
	if len(summaries) != 1 || summaries[0].count != 1 {
		t.Fatalf("the first acceptance did not write the summary: %v", summaries)
	}

	// the storm goes on for nine minutes: every credential again each second
	elapsed := time.Duration(0)
	for second := 1; second <= 540; second += 1 {
		elapsed = time.Duration(second) * time.Second
		for _, credential := range credentials[:2000] {
			log.note(start.Add(elapsed), revocationCheckPathLease, credential)
		}
	}
	samples, summaries = capture.written()
	firstBound := settings.MaxFirstSampleBurst + int(settings.MaxFirstSamplesPerSecond*elapsed.Seconds())
	oneInBound := settings.MaxOneInSampleBurst + int(settings.MaxOneInSamplesPerSecond*elapsed.Seconds())
	firsts := 0
	for _, sample := range samples {
		if sample.Reason == UncheckedAcceptanceSampleFirst {
			firsts += 1
		}
	}
	if firsts > firstBound || len(samples)-firsts > oneInBound {
		t.Fatalf("wrote %d firsts and %d one-in-N samples in %s, over the bounds of %d and %d", firsts, len(samples)-firsts, elapsed, firstBound, oneInBound)
	}
	if len(samples)-firsts == 0 {
		t.Fatalf("a storm of repeats wrote no one-in-N sample")
	}
	if got := testingWindowCredentialCount(log); got > settings.MaxWindowCredentials {
		t.Fatalf("the window remembers %d credentials, over its bound of %d", got, settings.MaxWindowCredentials)
	}
	// the first 2,000 credentials were each named once: the 500 of the burst,
	// the others at a later acceptance the rate allowed
	named := map[string]int{}
	for _, sample := range samples {
		if sample.Reason == UncheckedAcceptanceSampleFirst {
			named[sample.ClientId] += 1
		}
	}
	for _, credential := range credentials[:2000] {
		if count := named[credential.ClientId.String()]; count != 1 {
			t.Fatalf("a credential accepted unchecked every second for nine minutes was named %d times", count)
		}
	}
	// the summaries report what the bound dropped
	sampled, dropped := int64(0), int64(0)
	for _, summary := range summaries {
		sampled += summary.sampled
		dropped += summary.dropped
	}
	if sampled > int64(len(samples)) || dropped == 0 {
		t.Errorf("the summaries report %d sampled and %d dropped of %d written", sampled, dropped, len(samples))
	}
	for i := 1; i < len(summaries); i += 1 {
		if gap := summaries[i].count; gap <= 0 {
			t.Errorf("summary %d reports %d acceptances", i, gap)
		}
	}
	if want := 1 + int(elapsed/settings.SummaryInterval); len(summaries) != want {
		t.Errorf("wrote %d summaries in %s, want one every %s: %d", len(summaries), elapsed, settings.SummaryInterval, want)
	}
}

// A window remembers at most MaxWindowCredentials credentials; past it, an
// acceptance is sampled only as the one in SampleOneIn.
func TestUncheckedAcceptanceWindowRemembersAtMostItsBound(t *testing.T) {
	settings := DefaultUncheckedAcceptanceLogSettings()
	settings.MaxWindowCredentials = 3
	settings.SampleOneIn = 5
	log, capture := testingUncheckedAcceptanceLog(settings)
	at := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)
	for range 5 {
		log.note(at, revocationCheckPathApi, testingTaggedClientCredential())
	}
	samples, _ := capture.written()
	reasons := []string{}
	for _, sample := range samples {
		reasons = append(reasons, sample.Reason)
	}
	if strings.Join(reasons, ",") != "first,first,first,sampled" {
		t.Fatalf("five credentials in a window of three wrote %v", reasons)
	}
	if got := testingWindowCredentialCount(log); got != 3 {
		t.Fatalf("the window remembers %d credentials", got)
	}
}

// A sample's line, as the services' log scrubber writes it, names the
// credential only by keyed hashes: no id, token or address of the credential
// is left in it, and the line still reads back with the tokens `bringyourctl
// log unchecked-audit` computes for the ids.
func TestUncheckedAcceptanceSampleLineCarriesOnlyHashedIds(t *testing.T) {
	week := 7 * 24 * time.Hour
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{Key: []byte("synthetic-log-id-key-for-tests-only-0123456789"), RotationPeriod: week})
	parent := testingTaggedClientCredential()
	credential := testingTaggedChildCredential(parent)
	sessionId := server.NewId()
	credential.SessionId = &sessionId
	at := time.Date(2026, 12, 13, 15, 11, 7, 0, time.UTC)
	sample := newUncheckedAcceptanceSample(at, revocationCheckPathConnectH1, credential, UncheckedAcceptanceSampleFirst)

	line := sample.LogLine()
	parsed, ok := ParseUncheckedAcceptanceSample("2026-12-13T15:11:07Z connect g1 I1213 15:11:07.000000 1 unchecked_acceptance_log.go:1] " + line)
	if !ok || *parsed != *sample {
		t.Fatalf("the line %q reads back as %+v", line, parsed)
	}

	scrubbed := string(hasher.Scrub([]byte(line+"\n"), at))
	for _, id := range []server.Id{*credential.ClientId, *parent.ClientId, sessionId, credential.NetworkId} {
		if strings.Contains(strings.ToLower(scrubbed), strings.ToLower(id.String())) {
			t.Fatalf("the scrubbed line names an id unhashed: %s", scrubbed)
		}
	}
	if strings.Contains(scrubbed, "eyJ") || strings.Contains(scrubbed, "192.0.2.") {
		t.Fatalf("the scrubbed line carries token material or an address: %s", scrubbed)
	}
	parsed, ok = ParseUncheckedAcceptanceSample(strings.TrimSpace(scrubbed))
	if !ok {
		t.Fatalf("the scrubbed line does not read back: %s", scrubbed)
	}
	for _, field := range []struct {
		name string
		got  string
		id   server.Id
	}{
		{name: "client", got: parsed.ClientId, id: *credential.ClientId},
		{name: "root", got: parsed.RootClientId, id: *parent.ClientId},
		{name: "session", got: parsed.SessionId, id: sessionId},
		{name: "network", got: parsed.NetworkId, id: credential.NetworkId},
	} {
		if want := hasher.HashId(connect.Id(field.id), at); field.got != want {
			t.Errorf("the scrubbed %s is %q, want its token %q", field.name, field.got, want)
		}
	}
	if !parsed.At.Equal(at) || !parsed.IssueTime.Equal(credential.CreateTime.UTC().Truncate(time.Second)) || parsed.Path != revocationCheckPathConnectH1 {
		t.Errorf("the scrubbed line reads back as %+v", parsed)
	}
}

// A line that is not a sample, or whose time does not read, is no sample.
func TestUncheckedAcceptanceSampleParseRefusesOtherLines(t *testing.T) {
	for _, line := range []string{
		"[session]12 credentials accepted without their revocation check since the last report",
		UncheckedAcceptanceSampleTag + " at=yesterday path=api",
		UncheckedAcceptanceSampleTag + " path=api",
		UncheckedAcceptanceSampleTag + " at=2026-12-13T15:00:00Z issued=soon",
	} {
		if sample, ok := ParseUncheckedAcceptanceSample(line); ok {
			t.Errorf("%q read as %+v", line, sample)
		}
	}
	sample, ok := ParseUncheckedAcceptanceSample(UncheckedAcceptanceSampleTag + " at=2026-12-13T15:00:00Z path=api credential=session reason=first client=- root=- session=[id] network=[id] issued=-")
	if !ok || sample.ClientId != "" || sample.SessionId != "[id]" || !sample.IssueTime.IsZero() {
		t.Errorf("a line without a client or issue time read as %+v, %t", sample, ok)
	}
}

// The samples' lines, for a failure message.
func testingSampleLines(samples []*UncheckedAcceptanceSample) string {
	lines := []string{}
	for _, sample := range samples {
		lines = append(lines, sample.LogLine())
	}
	return strings.Join(lines, "\n")
}
