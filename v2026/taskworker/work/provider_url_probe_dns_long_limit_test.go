package work

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/fleetprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/prober"
	"github.com/urnetwork/server/v2026/qualityprobe/providertunnel"
)

// The observation runs on one turn in fifty for two weeks, to a fixed end, and
// never on a turn that measures post-quantum.
func TestUrlDnsLongLimitSamplesTurnsUntilItsEnd(t *testing.T) {
	settings := defaultProviderUrlProbeDnsLongLimitSettings()
	if duration := settings.EndTime.Sub(settings.StartTime); duration != 14*24*time.Hour {
		t.Errorf("the observation lasts %s, want 14 days", duration)
	}
	if settings.TurnShare != 0.02 || settings.Limit != 10*time.Second {
		t.Errorf("share %v limit %s, want 0.02 and 10s", settings.TurnShare, settings.Limit)
	}
	turn := ingest.DueProvider{CountryCode: "XA"}
	postQuantum := ingest.DueProvider{CountryCode: "XA", PostQuantum: true}
	during := settings.StartTime.Add(24 * time.Hour)
	for _, c := range []struct {
		name     string
		now      time.Time
		provider ingest.DueProvider
		draw     float64
		observed bool
	}{
		{name: "a sampled turn", now: during, provider: turn, draw: 0.019, observed: true},
		{name: "a turn out of the sample", now: during, provider: turn, draw: 0.02},
		{name: "a post-quantum turn", now: during, provider: postQuantum},
		{name: "before the start", now: settings.StartTime.Add(-time.Second), provider: turn},
		{name: "at the start", now: settings.StartTime, provider: turn, observed: true},
		{name: "at the end", now: settings.EndTime, provider: turn},
	} {
		if observed := settings.turn(c.now, c.provider, nil, c.draw) != nil; observed != c.observed {
			t.Errorf("%s: observed = %v, want %v", c.name, observed, c.observed)
		}
	}
}

// The pool of a catalog with a site list for country xb.
func testUrlDnsLongLimitPool() *egresshealth.Pool {
	return &egresshealth.Pool{Countries: map[string][]egresshealth.Destination{
		"xb": {{Name: "synthetic"}},
	}}
}

// Each observed phase counts once, under the claim's country and the step its
// answer came in.
func TestUrlDnsLongLimitCountsWhenTheAnswerCame(t *testing.T) {
	settings := defaultProviderUrlProbeDnsLongLimitSettings()
	longLimit := settings.turn(settings.StartTime, ingest.DueProvider{CountryCode: "XB"}, testUrlDnsLongLimitPool(), 0)
	for _, c := range []struct {
		result providertunnel.UrlDnsLongLimitResult
		label  string
	}{
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitInTime, Elapsed: 4900 * time.Millisecond}, label: "within_5s"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitLate, Elapsed: 5001 * time.Millisecond}, label: "within_6s"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitLate, Elapsed: 7 * time.Second}, label: "within_7s"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitLate, Elapsed: 7500 * time.Millisecond}, label: "within_8s"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitLate, Elapsed: 9900 * time.Millisecond}, label: "within_10s"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitUnanswered}, label: "unanswered"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitFailedEarly}, label: "failed_early"},
		{result: providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitCanceled}, label: "canceled"},
	} {
		before := testutil.ToFloat64(urlProbeDnsLongLimit.WithLabelValues("xb", c.label))
		longLimit.Observe(c.result)
		if counted := testutil.ToFloat64(urlProbeDnsLongLimit.WithLabelValues("xb", c.label)) - before; counted != 1 {
			t.Errorf("%+v counted %v under %s, want 1", c.result, counted, c.label)
		}
	}
}

// A country without a site list of its own counts under other, also while the
// pass has no pool, and makes no series of its own.
func TestUrlDnsLongLimitCountsCountriesWithoutAListTogether(t *testing.T) {
	settings := defaultProviderUrlProbeDnsLongLimitSettings()
	other := urlProbeDnsLongLimit.WithLabelValues("other", "unanswered")
	seriesBefore := testutil.CollectAndCount(urlProbeDnsLongLimit)
	for _, c := range []struct {
		name        string
		countryCode string
		pool        *egresshealth.Pool
	}{
		{name: "no list for the country", countryCode: "XC", pool: testUrlDnsLongLimitPool()},
		{name: "an empty list", countryCode: "XD", pool: &egresshealth.Pool{Countries: map[string][]egresshealth.Destination{"xd": {}}}},
		{name: "no country", pool: testUrlDnsLongLimitPool()},
		{name: "no pool", countryCode: "XB"},
	} {
		before := testutil.ToFloat64(other)
		settings.turn(settings.StartTime, ingest.DueProvider{CountryCode: c.countryCode}, c.pool, 0).Observe(
			providertunnel.UrlDnsLongLimitResult{Outcome: providertunnel.UrlDnsLongLimitUnanswered},
		)
		if counted := testutil.ToFloat64(other) - before; counted != 1 {
			t.Errorf("%s: counted %v under other, want 1", c.name, counted)
		}
	}
	if series := testutil.CollectAndCount(urlProbeDnsLongLimit); series != seriesBefore {
		t.Errorf("%d series, want the %d before", series, seriesBefore)
	}
}

// The production pass asks for each claimed turn's observation and gives it to
// that turn's tunnel alone.
func TestUrlDnsLongLimitReachesItsTurnsTunnel(t *testing.T) {
	args := providerEgressProbeArgs(defaultProviderEgressProbeSettings("example.test"), 0)
	operator := &ingest.Client{ServerUrl: "https://operator.example", OperatorSecret: "synthetic", ShardIndex: args.ShardIndex, ShardCount: args.ShardCount}
	if newProviderUrlProbePass(args, operator, providertunnel.Config{ApiUrl: "https://api.example"}, server.NewId()).urlDnsLongLimit == nil {
		t.Error("the production pass observes no turn")
	}
	longLimit := &providertunnel.UrlDnsLongLimit{Limit: 10 * time.Second}
	turns := []testUrlCommonModeTurn{
		{providerClientId: "synthetic-provider-00", run: testUrlPass()},
		{providerClientId: "synthetic-provider-01", run: testUrlPass()},
	}
	seen := map[string]*providertunnel.UrlDnsLongLimit{}
	testRunConfiguredUrlTurns(t, 1, turns, func(pass *providerEgressProbePass) {
		pass.urlDnsLongLimit = func(provider ingest.DueProvider, _ *egresshealth.Pool) *providertunnel.UrlDnsLongLimit {
			if provider.ClientId == "synthetic-provider-01" {
				return longLimit
			}
			return nil
		}
		runFull := pass.runFull
		pass.runFull = func(ctx context.Context, providers []prober.Provider, options fleetprobe.FullOptions) (prober.Summary, error) {
			seen[providers[0].ClientId] = options.TunnelConfig.DnsLongLimit
			return runFull(ctx, providers, options)
		}
	})
	if seen["synthetic-provider-00"] != nil || seen["synthetic-provider-01"] != longLimit || len(seen) != 2 {
		t.Errorf("the turns' tunnels observe %v", seen)
	}
}
