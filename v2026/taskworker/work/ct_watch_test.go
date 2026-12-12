package work

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/ctwatch"
)

// Answers questions from pages keyed by "domain after", recording each
// question. A question it holds no page for answers an empty page that asks
// for an hour's wait.
type testCtWatchLister struct {
	pages map[string]*ctwatch.IssuancePage
	errs  map[string]error
	asked []string
}

func (self *testCtWatchLister) ListIssuances(ctx context.Context, domain string, after string) (*ctwatch.IssuancePage, error) {
	key := domain + " " + after
	self.asked = append(self.asked, key)
	if err := self.errs[key]; err != nil {
		return nil, err
	}
	if page, ok := self.pages[key]; ok {
		return page, nil
	}
	return &ctwatch.IssuancePage{Issuances: []*ctwatch.Issuance{}, RetryAfter: time.Hour}, nil
}

func testCtWatchDomains() []*ctwatch.Domain {
	letsEncryptOnly := func(names ...string) []*ctwatch.Rule {
		return []*ctwatch.Rule{{Issuers: []ctwatch.Issuer{ctwatch.IssuerLetsEncrypt}, Names: names}}
	}
	return []*ctwatch.Domain{
		{Name: "example.com", Rules: letsEncryptOnly("example.com", "www.example.com")},
		{Name: "example.net", Rules: letsEncryptOnly("example.net")},
	}
}

// A Let's Encrypt issuance of names, valid until notAfter.
func testCtIssuance(id string, notAfter time.Time, names ...string) *ctwatch.Issuance {
	return &ctwatch.Issuance{
		Id:        id,
		TbsSha256: strings.Repeat(id, 64)[:64],
		DnsNames:  names,
		Issuer:    &ctwatch.IssuanceIssuer{FriendlyName: "Let's Encrypt", CaaDomains: []string{"letsencrypt.org"}},
		NotBefore: notAfter.Add(-90 * 24 * time.Hour),
		NotAfter:  notAfter,
	}
}

// Pins the CT watch collector's clock for one test, from the test goroutine
// only, and starts the test without an observation.
func pinTestCtWatchClock(t testing.TB, now *time.Time) {
	t.Helper()
	ctWatchObservations.stateLock.Lock()
	previous := ctWatchObservations.nowForTest
	previousObservation := ctWatchObservations.observation
	ctWatchObservations.nowForTest = func() time.Time { return *now }
	ctWatchObservations.observation = nil
	ctWatchObservations.stateLock.Unlock()
	t.Cleanup(func() {
		ctWatchObservations.stateLock.Lock()
		defer ctWatchObservations.stateLock.Unlock()
		ctWatchObservations.nowForTest = previous
		ctWatchObservations.observation = previousObservation
	})
}

func newTestCtWatchDependencies(lister *testCtWatchLister, now *time.Time) *ctWatchDependencies {
	return &ctWatchDependencies{
		env:     func() string { return "main" },
		domains: testCtWatchDomains,
		lister:  lister,
		now:     func() time.Time { return *now },
	}
}

// Each run asks one question. A domain is paged with the cursor of the last
// issuance read and asked again while its pages hold issuances; an empty page
// catches it up, and it waits the API's Retry-After. Domains still paging take
// turns, the one due longest first. An unexpected certificate is a finding,
// logged once and exported by domain and reason.
func TestCtWatchPagesWithTheCursorAndCatchesUp(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	valid := now.Add(60 * 24 * time.Hour)
	lister := &testCtWatchLister{pages: map[string]*ctwatch.IssuancePage{
		"example.com ": {Issuances: []*ctwatch.Issuance{
			testCtIssuance("1", valid, "example.com", "www.example.com"),
			testCtIssuance("2", valid, "login.example.com"),
		}},
		"example.com 2": {Issuances: []*ctwatch.Issuance{
			// the same certificate's precertificate, already kept
			testCtIssuance("2", valid, "login.example.com"),
			testCtIssuance("3", valid, "example.com"),
		}},
		"example.com 3": {Issuances: []*ctwatch.Issuance{}, RetryAfter: 2 * time.Hour},
	}}
	settings := DefaultCtWatchSettings()
	dependencies := newTestCtWatchDependencies(lister, &now)
	readCount := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(ctWatchOutcomeRead))
	caughtUpCount := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(ctWatchOutcomeCaughtUp))

	args := &CtWatchArgs{}
	run := func() *CtWatchResult {
		t.Helper()
		result, err := runCtWatch(context.Background(), args, settings, dependencies)
		if err != nil {
			t.Fatal(err)
		}
		args = result.State
		return result
	}

	first := run()
	if first.Domain != "example.com" || first.Outcome != ctWatchOutcomeRead || first.Issuances != 2 || first.NewFindings != 1 || first.Findings != 1 {
		t.Fatalf("first run = %+v", *first)
	}
	finding := args.Domains["example.com"].Findings[0]
	if finding.Reason != ctwatch.ReasonName || !slices.Equal(finding.UnexpectedNames, []string{"login.example.com"}) || finding.Id != "2" {
		t.Fatalf("finding = %+v", *finding)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_unexpected_certificates", map[string]string{"domain": "example.com", "reason": "name"}, 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_unexpected_certificates", map[string]string{"domain": "example.com", "reason": "issuer"}, 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_unexpected_certificates", map[string]string{"domain": "example.net", "reason": "name"}, 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_read_timestamp_seconds", map[string]string{"domain": "example.com"}, float64(now.Unix()))
	// never answered yet: the time the watch began reading it
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_read_timestamp_seconds", map[string]string{"domain": "example.net"}, float64(now.Unix()))
	watchedSince := now

	now = now.Add(settings.Cadence)
	second := run()
	if second.Domain != "example.net" || second.Outcome != ctWatchOutcomeCaughtUp {
		t.Fatalf("second run = %+v", *second)
	}
	if next := args.Domains["example.net"].NextQuestionAt; !next.Equal(now.Add(time.Hour)) {
		t.Fatalf("example.net is next asked at %s", next)
	}

	now = now.Add(settings.Cadence)
	third := run()
	if third.Domain != "example.com" || third.Outcome != ctWatchOutcomeRead || third.NewFindings != 0 || third.Findings != 1 {
		t.Fatalf("third run = %+v", *third)
	}

	now = now.Add(settings.Cadence)
	fourth := run()
	if fourth.Domain != "example.com" || fourth.Outcome != ctWatchOutcomeCaughtUp || !args.Domains["example.com"].CaughtUp {
		t.Fatalf("fourth run = %+v", *fourth)
	}
	if next := args.Domains["example.com"].NextQuestionAt; !next.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("example.com is next asked at %s, want the API's 2 hours", next)
	}

	now = now.Add(settings.Cadence)
	idle := run()
	if idle.Domain != "" || idle.Outcome != ctWatchOutcomeIdle || idle.Findings != 1 {
		t.Fatalf("idle run = %+v", *idle)
	}
	if !slices.Equal(lister.asked, []string{"example.com ", "example.net ", "example.com 2", "example.com 3"}) {
		t.Fatalf("asked %v", lister.asked)
	}
	if !args.Domains["example.net"].WatchedSince.Equal(watchedSince) {
		t.Fatalf("watched since %s", args.Domains["example.net"].WatchedSince)
	}
	// an idle run still exports the state
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_unexpected_certificates", map[string]string{"domain": "example.com", "reason": "name"}, 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_ct_watch_run_timestamp_seconds", map[string]string{}, float64(now.Unix()))
	if got := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(ctWatchOutcomeRead)) - readCount; got != 2 {
		t.Fatalf("read questions counted %v", got)
	}
	if got := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(ctWatchOutcomeCaughtUp)) - caughtUpCount; got != 2 {
		t.Fatalf("caught-up questions counted %v", got)
	}
}

// A rate limit holds the domain back for the API's wait, at least the
// backoff; a failed question for the failure backoff. Neither moves the
// cursor or counts as a read.
func TestCtWatchRateLimitAndFailureHoldTheDomainBack(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	settings := DefaultCtWatchSettings()
	for _, c := range []struct {
		name    string
		err     error
		outcome string
		wait    time.Duration
	}{
		{name: "rate limited with a wait", err: &ctwatch.RateLimitedError{RetryAfter: 2 * time.Hour}, outcome: ctWatchOutcomeRateLimited, wait: 2 * time.Hour},
		{name: "rate limited without one", err: &ctwatch.RateLimitedError{}, outcome: ctWatchOutcomeRateLimited, wait: settings.RateLimitBackoff},
		{name: "failed", err: &ctwatch.ApiError{StatusCode: 502}, outcome: ctWatchOutcomeFailed, wait: settings.FailureBackoff},
	} {
		t.Run(c.name, func(t *testing.T) {
			lister := &testCtWatchLister{errs: map[string]error{"example.com 7": c.err}}
			args := &CtWatchArgs{Domains: map[string]*CtWatchDomainState{
				"example.com": {After: "7", ReadAt: now.Add(-time.Hour), WatchedSince: now.Add(-24 * time.Hour)},
				"example.net": {CaughtUp: true, NextQuestionAt: now.Add(time.Hour)},
			}}
			before := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(c.outcome))
			result, err := runCtWatch(context.Background(), args, settings, newTestCtWatchDependencies(lister, &now))
			if err != nil {
				t.Fatal(err)
			}
			state := result.State.Domains["example.com"]
			if result.Outcome != c.outcome || state.After != "7" || !state.NextQuestionAt.Equal(now.Add(c.wait)) || !state.ReadAt.Equal(now.Add(-time.Hour)) {
				t.Fatalf("result %+v state %+v", *result, *state)
			}
			if got := testutil.ToFloat64(ctWatchQuestionsCounter.WithLabelValues(c.outcome)) - before; got != 1 {
				t.Fatalf("counted %v", got)
			}
		})
	}
}

// A kept finding leaves once its certificate expires or the code accepts it;
// at most MaxFindingsPerDomain are kept, the newest.
func TestCtWatchKeepsFindingsUntilExpiredOrAccepted(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	settings := DefaultCtWatchSettings()
	settings.MaxFindingsPerDomain = 2
	domains := testCtWatchDomains()
	accepted := testCtIssuance("a", now.Add(time.Hour), "login.example.com")
	domains[0].Accepted = []string{accepted.TbsSha256}
	keep := func(issuance *ctwatch.Issuance) *ctwatch.Finding {
		finding := ctwatch.Judge(testCtWatchDomains()[0], issuance)
		if finding == nil {
			t.Fatalf("%s is expected", issuance.Id)
		}
		return finding
	}
	args := &CtWatchArgs{Domains: map[string]*CtWatchDomainState{
		"example.com": {CaughtUp: true, NextQuestionAt: now.Add(-time.Minute), After: "9", Findings: []*ctwatch.Finding{
			keep(testCtIssuance("b", now.Add(-time.Minute), "old.example.com")),
			keep(accepted),
			keep(testCtIssuance("c", now.Add(time.Hour), "kept.example.com")),
		}},
		"example.net": {CaughtUp: true, NextQuestionAt: now.Add(time.Hour)},
	}}
	lister := &testCtWatchLister{pages: map[string]*ctwatch.IssuancePage{
		"example.com 9": {Issuances: []*ctwatch.Issuance{
			testCtIssuance("d", now.Add(time.Hour), "new1.example.com"),
			testCtIssuance("e", now.Add(time.Hour), "new2.example.com"),
			// expired already: not kept
			testCtIssuance("f", now.Add(-time.Second), "gone.example.com"),
		}},
	}}
	dependencies := newTestCtWatchDependencies(lister, &now)
	dependencies.domains = func() []*ctwatch.Domain { return domains }
	result, err := runCtWatch(context.Background(), args, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, finding := range result.State.Domains["example.com"].Findings {
		ids = append(ids, finding.Id)
	}
	if !slices.Equal(ids, []string{"d", "e"}) || result.NewFindings != 2 || result.Findings != 2 {
		t.Fatalf("kept %v, result %+v", ids, *result)
	}
}

// Outside its envs the watch asks nothing and keeps its state.
func TestCtWatchSkipsOutsideItsEnvs(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	lister := &testCtWatchLister{}
	dependencies := newTestCtWatchDependencies(lister, &now)
	dependencies.env = func() string { return "local" }
	args := &CtWatchArgs{Domains: map[string]*CtWatchDomainState{"example.com": {After: "5"}}}
	result, err := runCtWatch(context.Background(), args, DefaultCtWatchSettings(), dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != args || !strings.Contains(result.Skip, "main") || len(lister.asked) != 0 {
		t.Fatalf("result %+v asked %v", *result, lister.asked)
	}
}

// A caught-up domain waits at least MinQuestionInterval and at most
// MaxQuestionInterval, whatever the API asks.
func TestCtWatchCaughtUpWaitIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	settings := DefaultCtWatchSettings()
	for retryAfter, want := range map[time.Duration]time.Duration{
		0:              settings.MinQuestionInterval,
		time.Minute:    settings.MinQuestionInterval,
		3 * time.Hour:  3 * time.Hour,
		48 * time.Hour: settings.MaxQuestionInterval,
	} {
		lister := &testCtWatchLister{pages: map[string]*ctwatch.IssuancePage{
			"example.com ": {Issuances: []*ctwatch.Issuance{}, RetryAfter: retryAfter},
		}}
		result, err := runCtWatch(context.Background(), &CtWatchArgs{}, settings, newTestCtWatchDependencies(lister, &now))
		if err != nil {
			t.Fatal(err)
		}
		if next := result.State.Domains["example.com"].NextQuestionAt; !next.Equal(now.Add(want)) {
			t.Errorf("Retry-After %s: next question at %s, want %s later", retryAfter, next, want)
		}
	}
}

// A canceled question fails the run, so the task retries it with the same
// state.
func TestCtWatchCanceledRunFails(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestCtWatchClock(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lister := &testCtWatchLister{errs: map[string]error{"example.com ": context.Canceled}}
	if _, err := runCtWatch(ctx, &CtWatchArgs{}, DefaultCtWatchSettings(), newTestCtWatchDependencies(lister, &now)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// The defaults stay under the API's unauthenticated limit of about 10
// questions an hour, export a run for longer than two cadences, and run in
// main only.
func TestDefaultCtWatchSettings(t *testing.T) {
	settings := DefaultCtWatchSettings()
	if questionsPerHour := float64(time.Hour) / float64(settings.Cadence); 10 <= questionsPerHour {
		t.Fatalf("%v questions an hour", questionsPerHour)
	}
	if settings.ObservationTtl <= 2*settings.Cadence || settings.MinQuestionInterval < time.Hour || settings.MaxQuestionInterval < settings.MinQuestionInterval ||
		!slices.Equal(settings.Envs, []string{"main"}) || settings.CertSpotter == nil || settings.MaxFindingsPerDomain <= 0 {
		t.Fatalf("settings = %+v", *settings)
	}
}
