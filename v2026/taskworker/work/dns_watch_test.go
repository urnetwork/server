package work

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/dnswatch"
)

// A DNS source that answers from a table of "name TYPE" keys, or fails every
// question when failed is set. Safe for concurrent use.
type testDnsWatchSource struct {
	stateLock sync.Mutex
	answers   map[string][]dnswatch.Record
	failed    bool
}

func (self *testDnsWatchSource) set(name string, recordType dnswatch.RecordType, values ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	records := []dnswatch.Record{}
	for _, value := range values {
		records = append(records, dnswatch.Record{Name: name, Type: recordType, Data: value})
	}
	self.answers[name+" "+string(recordType)] = records
}

func (self *testDnsWatchSource) Lookup(ctx context.Context, name string, recordType dnswatch.RecordType) ([]dnswatch.Record, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.failed {
		return nil, &dnswatch.ServerError{Reason: "serverfailure"}
	}
	return slices.Clone(self.answers[name+" "+string(recordType)]), nil
}

// One watched domain, served alike by every source: a Cloudflare zone with
// Google mail, a proxied apex and an api on the lb.
func testDnsWatchDomain() *dnswatch.Domain {
	return &dnswatch.Domain{
		Name: "example.com",
		Ns:   []string{"ns1.example.net", "ns2.example.net"},
		Mx:   []string{"1 smtp.google.com"},
		Names: []*dnswatch.Name{
			{Label: "", Addresses: dnswatch.AddressCloudflare, Https: true},
			{Label: "api", Addresses: dnswatch.AddressLb},
		},
	}
}

func newTestDnsWatchSource() *testDnsWatchSource {
	source := &testDnsWatchSource{answers: map[string][]dnswatch.Record{}}
	source.set("example.com", dnswatch.TypeNs, "ns1.example.net", "ns2.example.net")
	source.set("example.com", dnswatch.TypeMx, "1 smtp.google.com")
	source.set("example.com", dnswatch.TypeA, "104.16.0.1")
	source.set("example.com", dnswatch.TypeAaaa, "2606:4700::1")
	source.set("example.com", dnswatch.TypeHttps, "1 .")
	source.set("api.example.com", dnswatch.TypeA, "192.0.2.70")
	source.set("api.example.com", dnswatch.TypeAaaa, "2001:db8::70")
	return source
}

// The three sources of a test run and the dependencies that ask them.
type testDnsWatchWorld struct {
	authority *testDnsWatchSource
	quad9     *testDnsWatchSource
	google    *testDnsWatchSource
	// the authority cannot be built when set
	authorityErr error
	// the lb's addresses are unreadable when set
	lbErr error
	env   string
}

func newTestDnsWatchWorld() *testDnsWatchWorld {
	return &testDnsWatchWorld{
		authority: newTestDnsWatchSource(),
		quad9:     newTestDnsWatchSource(),
		google:    newTestDnsWatchSource(),
		env:       "main",
	}
}

func (self *testDnsWatchWorld) dependencies() *dnsWatchDependencies {
	return &dnsWatchDependencies{
		env:     func() string { return self.env },
		domains: func() []*dnswatch.Domain { return []*dnswatch.Domain{testDnsWatchDomain()} },
		lbAddresses: func() ([]netip.Addr, error) {
			if self.lbErr != nil {
				return nil, self.lbErr
			}
			return []netip.Addr{netip.MustParseAddr("192.0.2.70"), netip.MustParseAddr("2001:db8::70")}, nil
		},
		recursive: func(address string, settings *dnswatch.ResolverSettings) dnswatch.Resolver {
			switch address {
			case "9.9.9.9:53":
				return self.quad9
			case "8.8.8.8:53":
				return self.google
			}
			panic("unexpected resolver " + address)
		},
		authority: func(ctx context.Context, recursive dnswatch.Resolver, domain *dnswatch.Domain, settings *dnswatch.ResolverSettings) (dnswatch.Resolver, error) {
			if self.authorityErr != nil {
				return nil, self.authorityErr
			}
			return self.authority, nil
		},
	}
}

// Pins the DNS watch collector's clock for one test, from the test goroutine
// only, and starts the test without an observation.
func pinTestDnsWatchClock(t testing.TB, now *time.Time) {
	t.Helper()
	dnsWatchObservations.stateLock.Lock()
	previous := dnsWatchObservations.nowForTest
	previousObservation := dnsWatchObservations.observation
	dnsWatchObservations.nowForTest = func() time.Time { return *now }
	dnsWatchObservations.observation = nil
	dnsWatchObservations.stateLock.Unlock()
	t.Cleanup(func() {
		dnsWatchObservations.stateLock.Lock()
		defer dnsWatchObservations.stateLock.Unlock()
		dnsWatchObservations.nowForTest = previous
		dnsWatchObservations.observation = previousObservation
	})
}

func requireTestWatchGauge(t testing.TB, name string, labels map[string]string, want float64) {
	t.Helper()
	got, ok := testGatheredExtenderDnsGauge(t, name, labels)
	if !ok {
		t.Fatalf("%s%v is not exported", name, labels)
	}
	if got != want {
		t.Fatalf("%s%v = %v, want %v", name, labels, got, want)
	}
}

func testDnsWatchSeries(recordType dnswatch.RecordType, source string) map[string]string {
	return map[string]string{"domain": "example.com", "record_type": string(recordType), "source": source}
}

// A changed record counts once it has mismatched for Sustain consecutive
// runs, carried in the arguments from run to run: the first run logs it and
// exports zero, the second exports it, and the run after the record is
// restored exports zero and forgets the streak. Every series checked is
// exported, zeros included.
func TestDnsWatchSustainsMismatchesAcrossRuns(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	world := newTestDnsWatchWorld()
	settings := DefaultDnsWatchSettings()
	world.quad9.set("example.com", dnswatch.TypeMx, "10 mx.attacker.example")

	first, err := runDnsWatch(context.Background(), &DnsWatchArgs{}, settings, world.dependencies())
	if err != nil {
		t.Fatal(err)
	}
	// NS, MX, CAA at the apex from three sources and DS from two; CNAME, A,
	// AAAA and HTTPS of two names from three sources
	if first.Checks != 3*3+2+2*4*3 || first.Mismatches != 1 || first.Sustained != 0 || first.Unobserved != 0 {
		t.Fatalf("first run = %+v", *first)
	}
	streakKey := "9.9.9.9 example.com MX"
	if first.MismatchStreaks[streakKey] != 1 || len(first.MismatchStreaks) != 1 {
		t.Fatalf("first streaks = %v", first.MismatchStreaks)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeMx, "9.9.9.9"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeA, "authoritative"), 0)
	if _, ok := testGatheredExtenderDnsGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeDs, "authoritative")); ok {
		t.Fatal("the authority's DS is exported, though it is never asked")
	}

	now = now.Add(settings.Cadence)
	second, err := runDnsWatch(context.Background(), &DnsWatchArgs{MismatchStreaks: first.MismatchStreaks}, settings, world.dependencies())
	if err != nil {
		t.Fatal(err)
	}
	if second.Mismatches != 1 || second.Sustained != 1 || second.MismatchStreaks[streakKey] != 2 {
		t.Fatalf("second run = %+v", *second)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeMx, "9.9.9.9"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeMx, "8.8.8.8"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_run_timestamp_seconds", map[string]string{}, float64(now.Unix()))

	world.quad9.set("example.com", dnswatch.TypeMx, "1 smtp.google.com")
	now = now.Add(settings.Cadence)
	third, err := runDnsWatch(context.Background(), &DnsWatchArgs{MismatchStreaks: second.MismatchStreaks}, settings, world.dependencies())
	if err != nil {
		t.Fatal(err)
	}
	if third.Mismatches != 0 || third.Sustained != 0 || len(third.MismatchStreaks) != 0 {
		t.Fatalf("third run = %+v", *third)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeMx, "9.9.9.9"), 0)
}

// A run that could not ask a source neither extends nor ends a check's
// streak, and its checks are unobserved, not matches: an authority that does
// not resolve, a source that fails, and lb names without the lb's addresses.
func TestDnsWatchUnobservedChecks(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	world := newTestDnsWatchWorld()
	settings := DefaultDnsWatchSettings()
	world.authorityErr = errors.New("no nameserver resolved")
	world.google.failed = true
	world.lbErr = errors.New("no services.yml")
	world.quad9.set("example.com", dnswatch.TypeNs, "ns1.attacker.example")

	result, err := runDnsWatch(context.Background(), &DnsWatchArgs{MismatchStreaks: map[string]int{
		"9.9.9.9 example.com NS":       1,
		"8.8.8.8 example.com MX":       1,
		"authoritative example.com NS": 3,
	}}, settings, world.dependencies())
	if err != nil {
		t.Fatal(err)
	}
	// the authority's 3 apex and 8 name checks, google's 4 apex and 8 name
	// checks, and quad9's A and AAAA of api
	if result.Unobserved != 11+12+2 || result.Sustained != 1 {
		t.Fatalf("run = %+v", *result)
	}
	if !maps.Equal(result.MismatchStreaks, map[string]int{
		"9.9.9.9 example.com NS":       2,
		"8.8.8.8 example.com MX":       1,
		"authoritative example.com NS": 3,
	}) {
		t.Fatalf("streaks = %v", result.MismatchStreaks)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_unobserved", testDnsWatchSeries(dnswatch.TypeNs, "authoritative"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_unobserved", testDnsWatchSeries(dnswatch.TypeA, "9.9.9.9"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeNs, "9.9.9.9"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeNs, "authoritative"), 0)
}

// Outside its envs the watch asks nothing, exports nothing new and keeps its
// streaks for the next run.
func TestDnsWatchSkipsOutsideItsEnvs(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	world := newTestDnsWatchWorld()
	world.env = "local"
	asked := false
	dependencies := world.dependencies()
	dependencies.domains = func() []*dnswatch.Domain {
		asked = true
		return nil
	}
	streaks := map[string]int{"9.9.9.9 example.com MX": 1}
	result, err := runDnsWatch(context.Background(), &DnsWatchArgs{MismatchStreaks: streaks}, DefaultDnsWatchSettings(), dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if asked || !strings.Contains(result.Skip, "main") || !maps.Equal(result.MismatchStreaks, streaks) {
		t.Fatalf("result %+v asked=%t", *result, asked)
	}
	if _, ok := testGatheredExtenderDnsGauge(t, "urnetwork_taskworker_dns_watch_run_timestamp_seconds", map[string]string{}); ok {
		t.Fatal("a skipped run exported an observation")
	}
}

// A canceled run fails with the context's error, so the task retries it with
// the same streaks.
func TestDnsWatchCanceledRunFails(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runDnsWatch(ctx, &DnsWatchArgs{}, DefaultDnsWatchSettings(), newTestDnsWatchWorld().dependencies()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// An observation is exported for its ttl only: a process that ran the watch
// long ago exports nothing.
func TestDnsWatchObservationExpires(t *testing.T) {
	now := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	settings := DefaultDnsWatchSettings()
	if _, err := runDnsWatch(context.Background(), &DnsWatchArgs{}, settings, newTestDnsWatchWorld().dependencies()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(settings.ObservationTtl - time.Second)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeNs, "authoritative"), 0)
	now = now.Add(time.Second)
	for _, name := range []string{"urnetwork_taskworker_dns_watch_mismatches", "urnetwork_taskworker_dns_watch_run_timestamp_seconds"} {
		labels := testDnsWatchSeries(dnswatch.TypeNs, "authoritative")
		if strings.HasSuffix(name, "_seconds") {
			labels = map[string]string{}
		}
		if _, ok := testGatheredExtenderDnsGauge(t, name, labels); ok {
			t.Fatalf("%s is exported past its ttl", name)
		}
	}
}

// A missing SES DKIM CNAME, a standby's too, counts under record type DKIM,
// apart from the key names' CNAMEs: that series is what warp's DnsDkimChanged
// pages on.
func TestDnsWatchExportsAMissingDkimCnameApart(t *testing.T) {
	now := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	pinTestDnsWatchClock(t, &now)
	world := newTestDnsWatchWorld()
	token := "abcdefghijklmnopqrstuvwxyz234567"
	name := token + "._domainkey.example.com"
	for _, source := range []*testDnsWatchSource{world.authority, world.quad9, world.google} {
		source.set(name, dnswatch.TypeCname, token+".dkim.amazonses.com")
	}
	dependencies := world.dependencies()
	dependencies.domains = func() []*dnswatch.Domain {
		domain := testDnsWatchDomain()
		domain.SesDkimTokens = []string{token}
		return []*dnswatch.Domain{domain}
	}
	settings := DefaultDnsWatchSettings()

	published, err := runDnsWatch(context.Background(), &DnsWatchArgs{}, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if published.Mismatches != 0 || published.Unobserved != 0 {
		t.Fatalf("as published = %+v", *published)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeDkim, "authoritative"), 0)

	// the standby's CNAME deleted at the provider
	world.authority.set(name, dnswatch.TypeCname)
	args := &DnsWatchArgs{MismatchStreaks: published.MismatchStreaks}
	for range settings.Sustain {
		now = now.Add(settings.Cadence)
		result, err := runDnsWatch(context.Background(), args, settings, dependencies)
		if err != nil {
			t.Fatal(err)
		}
		args = &DnsWatchArgs{MismatchStreaks: result.MismatchStreaks}
	}
	if args.MismatchStreaks["authoritative "+name+" DKIM"] != settings.Sustain || len(args.MismatchStreaks) != 1 {
		t.Fatalf("streaks = %v", args.MismatchStreaks)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeDkim, "authoritative"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeCname, "authoritative"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_dns_watch_mismatches", testDnsWatchSeries(dnswatch.TypeDkim, "9.9.9.9"), 0)
}

// The defaults ask two resolvers outside Cloudflare, sustain a mismatch over
// two runs, export a run for longer than two cadences, and run in main only.
func TestDefaultDnsWatchSettings(t *testing.T) {
	settings := DefaultDnsWatchSettings()
	if !slices.Equal(settings.Resolvers, []string{"9.9.9.9:53", "8.8.8.8:53"}) {
		t.Fatalf("resolvers = %v", settings.Resolvers)
	}
	for _, address := range settings.Resolvers {
		host := dnsWatchSourceLabel(address)
		if dnswatch.IsCloudflareAddress(netip.MustParseAddr(host)) || host == "1.1.1.1" || host == "1.0.0.1" {
			t.Fatalf("%s is Cloudflare's", address)
		}
	}
	if settings.Sustain < 2 || settings.ObservationTtl <= 2*settings.Cadence || settings.MaxTime <= 0 || settings.Cadence <= 0 ||
		!slices.Equal(settings.Envs, []string{"main"}) || settings.Lookup == nil || settings.Concurrency <= 0 {
		t.Fatalf("settings = %+v", *settings)
	}
	if DefaultDnsWatchSettings().Lookup == settings.Lookup {
		t.Fatal("the defaults share their lookup settings")
	}
}
