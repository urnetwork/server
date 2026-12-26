// Exercise shared mail alarms with independent authority and validator answers.
package monitor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/pager"
)

// Capture the questions and control the answers from the authority and second resolver.
type mailDnsTestReader struct {
	queries   []model.MailDnsQuestion
	authority string
	second    string
	onRead    func()
}

// Record this question before returning the configured evidence.
func (self *mailDnsTestReader) ReadMailRecord(ctx context.Context, q model.MailDnsQuestion) model.MailDnsEvidence {
	self.queries = append(self.queries, q)
	if self.onRead != nil {
		self.onRead()
	}
	return model.MailDnsEvidence{
		Authorities: []model.MailDnsObservation{{State: self.authority}},
		Validators:  [2]model.MailDnsObservation{{State: "unreachable"}, {State: self.second}},
	}
}

// Check when a discrepancy in platform records warrants an alarm.
func TestMailDnsPlatformAlarm(t *testing.T) {
	root := "mail.example."
	settings := dnsservice.DefaultDnsSettings()
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	reader := &mailDnsTestReader{authority: "ok", second: "ok"}
	check := func() []finding {
		reader.queries = nil
		// This case checks a single observation, before the hourly persistence rule.
		return checkSharedMailDns(context.Background(), root, settings, reader, func(key mailDnsRecord, evidence model.MailDnsEvidence) bool {
			return (mailDnsWindow{}).observe(time.Unix(1, 0), key.kind, evidence, model.DefaultMailDnsSettings()).failing
		})
	}
	if got := check(); len(got) != 0 || len(reader.queries) < 5 {
		t.Fatalf("single resolver outage %v %v", got, reader.queries)
	}
	reader.second = "unreachable"
	if got := check(); len(got) != len(reader.queries) || got[0].tier != tierPage {
		t.Fatalf("both validators out %+v", got)
	}
	reader.authority, reader.second = "missing", "ok"
	if got := check(); len(got) != len(reader.queries) {
		t.Fatalf("authority missing %+v", got)
	}
}

// Use the ordinary hourly caller with an in-memory resolver and a fixed time.
func TestMailDnsPlatformWindow(t *testing.T) {
	const root = "mail.example."
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{root}
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	reader := &mailDnsTestReader{authority: "missing", second: "ok"}
	available := true
	source := func(string, *dnsservice.DnsSettings) model.MailDnsReader {
		if !available {
			return nil
		}
		return reader
	}
	var monitor mailDnsMonitor
	start := time.Unix(1234, 0)
	var last int
	check := func(ctx context.Context, elapsed time.Duration, fresh, page bool) {
		t.Helper()
		got := monitor.checkWith(ctx, settings, start.Add(elapsed), source)
		if fresh != (len(reader.queries) > last) {
			t.Fatalf("at %v the hourly schedule read the wrong number of times", elapsed)
		}
		last = len(reader.queries)
		if !page {
			if len(got) != 0 {
				t.Fatalf("unexpected page at %v", elapsed)
			}
			return
		}
		if len(got) != 1 || got[0].class != "mail-dns-platform" || got[0].tier != tierPage ||
			got[0].target != "shared mail DNS" || got[0].sustain != 1 || got[0].observed != "" {
			t.Fatalf("missing or unbounded page at %v", elapsed)
		}
		got[0].target = "mutated"
	}
	ctx := t.Context()
	check(ctx, 0, true, false)
	check(ctx, time.Hour-time.Nanosecond, false, false)
	check(ctx, time.Hour, true, true)
	reader.authority = "ok"
	check(ctx, time.Hour+time.Minute, false, true)
	available = false
	check(ctx, 2*time.Hour, false, true)
	available = true
	canceled, cancel := context.WithCancel(ctx)
	reader.onRead = cancel
	check(canceled, 3*time.Hour, true, true)
	reader.onRead = nil
	check(canceled, 3*time.Hour, false, true)
	check(ctx, 3*time.Hour, true, false)
	reader.authority = "missing"
	check(ctx, 4*time.Hour, true, false)
	reader.authority = "ok"
	check(ctx, 5*time.Hour, true, false)
	reader.authority = "missing"
	check(ctx, 6*time.Hour, true, false)
	reader.authority = "bogus"
	check(ctx, 7*time.Hour, true, true)
}

// A failure first observed inside the cache window cannot count as either post-TTL check.
func TestMailDnsPlatformCacheAndAuthority(t *testing.T) {
	limits := model.DefaultMailDnsSettings()
	start := time.Unix(1000, 0)
	ok := model.MailDnsObservation{State: "ok"}
	bad := model.MailDnsObservation{State: "missing"}
	bogus := model.MailDnsObservation{State: "bogus"}
	for _, test := range []struct {
		name  string
		prior model.MailDnsObservation
		grace time.Duration
	}{
		{name: "positive", prior: model.MailDnsObservation{State: "ok", ReplacedTtl: 2 * time.Hour}, grace: 2 * time.Hour},
		{name: "negative", prior: model.MailDnsObservation{State: "ok", ReplacedTtl: time.Hour, SoaTtl: 5 * time.Hour, SoaMinimum: 3 * time.Hour}, grace: 3 * time.Hour},
		{name: "capped", prior: model.MailDnsObservation{State: "ok", ReplacedTtl: 48 * time.Hour}, grace: 24 * time.Hour},
	} {
		evidence := model.MailDnsEvidence{Authorities: []model.MailDnsObservation{test.prior}, Validators: [2]model.MailDnsObservation{ok, ok}}
		window := (mailDnsWindow{}).observe(start.Add(-time.Hour), "root", evidence, limits)
		evidence.Authorities[0] = bad
		for _, elapsed := range []time.Duration{0, test.grace - time.Nanosecond, test.grace, test.grace + time.Hour - time.Nanosecond} {
			window = window.observe(start.Add(elapsed), "root", evidence, limits)
			if window.alarm {
				t.Fatalf("%s: alarm too early at %v", test.name, elapsed)
			}
		}
		window = window.observe(start.Add(test.grace+time.Hour), "root", evidence, limits)
		if !window.alarm {
			t.Fatalf("%s: two hourly failures past TTL did not page", test.name)
		}
	}
	evidence := model.MailDnsEvidence{Authorities: []model.MailDnsObservation{ok}, Validators: [2]model.MailDnsObservation{ok, bogus}}
	window := (mailDnsWindow{}).observe(start, "root", evidence, limits)
	if window.failing || window.alarm {
		t.Fatal("one validator overrode a good authority and validator")
	}
	evidence.Validators[0] = bogus
	if !window.observe(start, "root", evidence, limits).alarm {
		t.Fatal("confirmed bogus chain did not page immediately")
	}
}

// Classification and severity must both grant a page. Only a synthetic sink receives it.
func TestMailDnsPlatformPageClass(t *testing.T) {
	const name = "mail-dns-platform"
	row, ok := pageClassOf(name)
	if !ok || alertClassKinds[name] != pageAlertClass || row.firstMilestone != "M9" ||
		row.hours != pageHoursAny || row.bothAtOnce || row.row != "a shared mail name failing two checks an hour apart past its TTL" {
		t.Fatal("shared mail page disagrees with §19.8")
	}
	harness := newPagerHarness()
	notifier := NewPagerAlertNotifier(harness.settings())
	defer closePager(t, notifier)
	notifier.Handle(slackTestSignal, SignalExecution{Alerts: Alerts{
		pagerTestAlert(name, SeverityWarn),
		pagerTestAlert("mail-dns-platform-unlisted", SeverityPage),
	}})
	flushPager(t, notifier)
	if len(harness.sink.Attempts()) != 0 {
		t.Fatal("wrong class or severity reached the pager")
	}
	notifier.Handle(slackTestSignal, SignalExecution{Alerts: Alerts{pagerTestAlert(name, SeverityPage)}})
	flushPager(t, notifier)
	requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
}

// Fail different records on successive observations. Neither inherits the
// other's first failure, and a passing sample clears only its own window.
func TestMailDnsPlatformIndependentNames(t *testing.T) {
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{"a.example.", "b.example."}
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{
		"a.example.": {}, "b.example.": {},
	}
	first := &mailDnsTestReader{authority: "missing", second: "ok"}
	second := &mailDnsTestReader{authority: "ok", second: "ok"}
	source := func(root string, _ *dnsservice.DnsSettings) model.MailDnsReader {
		if root == settings.Roots[0] {
			return first
		}
		return second
	}
	var monitor mailDnsMonitor
	start := time.Unix(1000, 0)
	check := func(elapsed time.Duration, want int) {
		t.Helper()
		if got := monitor.checkWith(t.Context(), settings, start.Add(elapsed), source); len(got) != want {
			t.Fatalf("at %v got %d pages, want %d", elapsed, len(got), want)
		}
	}
	check(0, 0)
	first.authority, second.authority = "ok", "missing"
	check(time.Hour, 0)
	check(2*time.Hour, 1)
	first.authority = "bogus"
	check(3*time.Hour, 1)
	second.authority = "ok"
	check(4*time.Hour, 1)
	first.authority = "ok"
	check(5*time.Hour, 0)
}

// Distinguish authoritative propagation from a single failing recursive site.
// A hosted bogus chain overrides the grace period at once.
func TestMailDnsPlatformAgreement(t *testing.T) {
	settings := model.DefaultMailDnsSettings()
	start := time.Unix(1, 0)
	ok := model.MailDnsObservation{State: "ok"}
	old := model.MailDnsObservation{State: "wrong", ReplacedTtl: 2 * time.Hour}
	missing := model.MailDnsObservation{State: "missing"}
	bogus := model.MailDnsObservation{State: "bogus"}
	for _, evidence := range []model.MailDnsEvidence{
		{Authorities: []model.MailDnsObservation{ok, old}, Validators: [2]model.MailDnsObservation{ok, ok}},
		{Authorities: []model.MailDnsObservation{ok, ok}, Validators: [2]model.MailDnsObservation{old, old}},
		{Authorities: []model.MailDnsObservation{ok, ok}, Validators: [2]model.MailDnsObservation{old, missing}},
	} {
		window := (mailDnsWindow{}).observe(start, "root", evidence, settings)
		if !window.failing || window.alarm || window.first != nil {
			t.Fatal("propagation counted before expiry")
		}
		window = window.observe(start.Add(2*time.Hour), "root", evidence, settings)
		if window.alarm || window.first == nil {
			t.Fatal("first failure past expiry did not start the hour")
		}
		if !window.observe(start.Add(3*time.Hour), "root", evidence, settings).alarm {
			t.Fatal("second failure past expiry did not page")
		}
		evidence.Authorities = []model.MailDnsObservation{ok, bogus}
		if !(mailDnsWindow{}).observe(start, "root", evidence, settings).alarm {
			t.Fatal("hosted outage waited for propagation")
		}
	}
	for _, validators := range [][2]model.MailDnsObservation{{ok, old}, {missing, ok}} {
		evidence := model.MailDnsEvidence{Authorities: []model.MailDnsObservation{ok}, Validators: validators}
		if (mailDnsWindow{}).observe(start, "root", evidence, settings).failing {
			t.Fatal("one validator alone counted as a failure")
		}
	}
	// Transport faults on both resolvers follow the operator's page rule.
	down := model.MailDnsObservation{State: "unreachable"}
	fault := model.MailDnsEvidence{Authorities: []model.MailDnsObservation{ok}, Validators: [2]model.MailDnsObservation{down, down}}
	window := (mailDnsWindow{}).observe(start, "root", fault, settings)
	if window.alarm || window.observe(start.Add(time.Hour-time.Nanosecond), "root", fault, settings).alarm ||
		!window.observe(start.Add(time.Hour), "root", fault, settings).alarm {
		t.Fatal("transport faults failed to follow the shared page interval")
	}
	// External platform records use the first validator for the authority
	// slot when neither site has a good answer. That is a single bogus report.
	external := model.MailDnsEvidence{Authorities: []model.MailDnsObservation{bogus}, Validators: [2]model.MailDnsObservation{bogus, missing}}
	if (mailDnsWindow{}).observe(start, "platform", external, settings).alarm {
		t.Fatal("a copied observation caused an immediate page")
	}
	external.Validators[1] = bogus
	if !(mailDnsWindow{}).observe(start, "platform", external, settings).alarm {
		t.Fatal("both validators found a broken chain")
	}
}

// The job's error for a record of a network's own zone that does not validate
// pages the rota at once, whether read from glog or in the source envelope.
func TestMailDnsHostedBogusPage(t *testing.T) {
	const name = "mail-dns-hosted-bogus"
	row, ok := pageClassOf(name)
	if !ok || alertClassKinds[name] != pageAlertClass || row.firstMilestone != "M9" || row.hours != pageHoursAny || row.bothAtOnce {
		t.Fatalf("a bogus record in a URnetwork zone pages by the row %+v", row)
	}
	const message = "[maildns] hosted_dnssec"
	const direct = "E1219 13:30:32.451126    8440 mail_dns_job_model.go:48] " + message
	const wrapped = "[synthetic-private.example][taskworker][g2][cid:abcdef123456][E][2026-12-19T19:30:32.451126Z][mail_dns_job_model.go:48]" + message
	signal := NewLogErrorsSignal()
	run := func(service, text string) Alerts {
		t.Helper()
		source := &syntheticSource{localFn: func(_ string, args ...string) (string, error) {
			if len(args) > 1 && args[0] == "ls" {
				return "repo names synthetic-" + service, nil
			}
			return text + "\n", nil
		}}
		alerts, err := signal.Run(t.Context(), syntheticSettings(source))
		if err != nil {
			t.Fatal(err)
		}
		return alerts
	}
	harness := newPagerHarness()
	notifier := NewPagerAlertNotifier(harness.settings())
	defer closePager(t, notifier)
	for _, text := range []string{direct, wrapped, wrapped + "\n" + wrapped} {
		alerts := run("taskworker", text)
		alert := requireAlertClass(t, alerts, name)
		if len(alerts) != 1 || alert.Severity != SeverityPage || alert.Sustain != 1 || !strings.HasSuffix(alert.Evidence, "sample: "+message) {
			t.Fatalf("%q raised %+v", text, alerts)
		}
		requireAlertOmits(t, alert, "synthetic-private.example", "abcdef123456")
		notifier.Handle(signal, SignalExecution{Alerts: alerts})
		flushPager(t, notifier)
		requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
	}
	for _, c := range []struct{ service, text string }{
		{service: "api", text: direct},
		{service: "taskworker", text: message},
		{service: "taskworker", text: "W" + direct[1:]},
		{service: "taskworker", text: wrapped + " sender.example"},
		{service: "taskworker", text: strings.Replace(wrapped, "[E]", "[W]", 1)},
		{service: "taskworker", text: strings.Replace(wrapped, "mail_dns_job_model.go", "worker.go", 1)},
	} {
		for _, alert := range run(c.service, c.text) {
			if alert.Class == name {
				t.Fatalf("%s's %q entered the class", c.service, c.text)
			}
		}
	}
}

// Feed the taskworker's glog diagnostic through both the bounded service
// signal and the rota notifier. Nothing leaves the synthetic pager.
func TestMailDnsRepairBreakerPage(t *testing.T) {
	const name = "mail-dns-repair-breaker"
	row, ok := pageClassOf(name)
	if !ok || alertClassKinds[name] != pageAlertClass || row.firstMilestone != "M9" ||
		row.hours != pageHoursAny || row.bothAtOnce || row.row != "the mail records breaker tripping" {
		t.Fatal("mail repair breaker disagrees with §19.8")
	}
	const message = "[maildns] repair_breaker _smtp._tls.TXT 60"
	const direct = "E1219 13:30:32.451126    8440 mail_dns_job_model.go:43] " + message
	const prefix = "[synthetic-private.example][taskworker][g2][cid:abcdef123456][E][2026-12-19T19:30:32.451126Z][mail_dns_job_model.go:43]"
	const wrapped = prefix + message
	signal := NewLogErrorsSignal()
	run := func(service, text string) Alerts {
		t.Helper()
		source := &syntheticSource{localFn: func(_ string, args ...string) (string, error) {
			if len(args) > 1 && args[0] == "ls" {
				return "repo names synthetic-" + service, nil
			}
			return text + "\n", nil
		}}
		alerts, err := signal.Run(t.Context(), syntheticSettings(source))
		if err != nil {
			t.Fatal(err)
		}
		return alerts
	}
	harness := newPagerHarness()
	notifier := NewPagerAlertNotifier(harness.settings())
	defer closePager(t, notifier)
	for _, text := range []string{wrapped, wrapped + "\n" + wrapped, direct} {
		alerts := run("taskworker", text)
		alert := requireAlertClass(t, alerts, name)
		if len(alerts) != 1 || alert.Target != "taskworker" || alert.Frame != "_smtp._tls.TXT" || alert.Severity != SeverityPage ||
			alert.Sustain != 1 || !strings.HasSuffix(alert.Evidence, "sample: "+message) {
			t.Fatal("expected one immediate page with a fixed sample")
		}
		requireAlertOmits(t, alert, "synthetic-private.example", "abcdef123456", "mail_dns_job_model.go")
		notifier.Handle(signal, SignalExecution{Alerts: alerts})
		flushPager(t, notifier)
		requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
	}
	if len(harness.sink.Attempts()) != 1 {
		t.Fatal("duplicate breaker diagnostics notified the rota twice")
	}
	// another record in the same pass is a fault of its own
	alerts := run("taskworker", wrapped+"\n"+strings.Replace(wrapped, "_smtp._tls.TXT 60", "*.MX 71", 1))
	frames := []string{}
	for _, alert := range alerts {
		frames = append(frames, alert.Frame)
	}
	slices.Sort(frames)
	if !slices.Equal(frames, []string{"*.MX", "_smtp._tls.TXT"}) {
		t.Fatalf("two records raised %v", frames)
	}
	reject := func(service, text string) {
		t.Helper()
		for _, alert := range run(service, text) {
			if alert.Class == name {
				t.Fatal("unrelated record entered the breaker class")
			}
		}
	}
	reject("api", direct)
	reject("api", wrapped)
	for _, text := range []string{
		message, wrapped + "_extra", wrapped + " sender.example", prefix + "forwarded " + message,
		prefix + "[maildns] repair_breaker", prefix + "[maildns] repair_breaker sender.example.TXT 60", prefix + "[maildns] repair_breaker b.TXT 0",
		prefix + "[maildns] network_repair_failed", prefix + "[maildns] hosted_dnssec", prefix + "[maildns] edge_disagreement",
		strings.Replace(wrapped, "[E]", "[W]", 1), strings.Replace(wrapped, "[taskworker]", "[api]", 1),
		strings.Replace(wrapped, "mail_dns_job_model.go", "worker.go", 1), "W" + direct[1:],
	} {
		reject("taskworker", text)
	}
}

// The job's warnings each raise their own warning, with no name in it, and page no one.
func TestMailDnsJobWarnings(t *testing.T) {
	signal := NewLogErrorsSignal()
	harness := newPagerHarness()
	notifier := NewPagerAlertNotifier(harness.settings())
	defer closePager(t, notifier)
	for reason, class := range map[string]string{"network_repair_failed": "mail-dns-repair-failing", "edge_disagreement": "mail-dns-edge-unserved"} {
		if kind, found := alertClassKinds[class]; !found || kind != incidentAlertClass {
			t.Errorf("%s is classified %v, %t", class, kind, found)
		}
		for _, line := range []string{
			"W1219 13:30:32.451126    8440 mail_dns_job_model.go:43] [maildns] " + reason,
			"[synthetic-private.example][taskworker][g2][cid:abcdef123456][W][2026-12-19T19:30:32.451126Z][mail_dns_job_model.go:43][maildns] " + reason,
		} {
			source := &syntheticSource{localFn: func(_ string, args ...string) (string, error) {
				if len(args) > 1 && args[0] == "ls" {
					return "repo names synthetic-taskworker", nil
				}
				return line + "\n", nil
			}}
			alerts, err := signal.Run(t.Context(), syntheticSettings(source))
			if err != nil {
				t.Fatal(err)
			}
			alert := requireAlertClass(t, alerts, class)
			if len(alerts) != 1 || alert.Severity != SeverityWarn || !strings.HasSuffix(alert.Evidence, "sample: [maildns] "+reason) {
				t.Errorf("%q raised %+v", line, alerts)
			}
			requireAlertOmits(t, alert, "synthetic-private.example", "abcdef123456")
			notifier.Handle(signal, SignalExecution{Alerts: alerts})
			flushPager(t, notifier)
		}
	}
	if len(harness.sink.Attempts()) != 0 {
		t.Error("a warning paged the rota")
	}
}

// The failing repair's warning tells the rota what the pass does then, by the job's own settings: it goes on, so nobody
// looks for other networks that wait.
func TestMailDnsRepairWarningSaysThatThePassGoesOn(t *testing.T) {
	index := slices.IndexFunc(logClasses, func(class logClass) bool { return class.name == "mail-dns-repair-failing" })
	if index < 0 {
		t.Fatal("no class of a failing repair")
	}
	class, settings := logClasses[index], model.DefaultMailDnsSettings()
	for _, want := range []string{
		fmt.Sprintf("The pass goes on with the other networks, tries this one %d times in all", settings.NetworkTries),
		fmt.Sprintf("More than %d failing at once", settings.FailedNetworks),
	} {
		if !strings.Contains(class.mechanism+" "+class.context, want) {
			t.Errorf("the warning does not say %q: %s %s", want, class.mechanism, class.context)
		}
	}
}
