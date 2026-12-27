// Check repair thresholds, selector compatibility and cache timing using synthetic DNS answers.
package model

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
)

// MAILDNS-6, 7 and 18. Neither a single recursive failure nor cache
// convergence starts a prompt. Transport failures have their own window.
func TestMailDnsPersistence(t *testing.T) {
	settings := DefaultMailDnsSettings()
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	row := &mailDnsCheck{domain: "shop.example", kind: "custom"}
	row.grace(settings, now, MailDnsObservation{ReplacedTtl: 30 * time.Minute, SoaTtl: time.Hour, SoaMinimum: 2 * time.Hour})
	good := MailDnsObservation{State: "ok", Have: "10 mx.example."}
	bad := MailDnsObservation{State: "missing", Reason: "no_record"}
	evidence := MailDnsEvidence{Authorities: []MailDnsObservation{good, bad}, Validators: [2]MailDnsObservation{good, bad}}
	row.observe(settings, now, row.finding(now, evidence))
	if row.State != "propagating" || row.failCount != 0 || !row.nextCheck(settings).Equal(now.Add(time.Hour)) {
		t.Fatalf("grace %+v", row)
	}
	now = now.Add(time.Hour)
	evidence.Authorities = []MailDnsObservation{good, good}
	if result := row.finding(now, evidence); result.State != "ok" {
		t.Fatalf("one resolver failed %+v", result)
	}
	evidence.Authorities = []MailDnsObservation{bad, bad}
	row.observe(settings, now, row.finding(now, evidence))
	row.observe(settings, now.Add(59*time.Minute), bad)
	if row.prompt(settings, true) != "hidden" {
		t.Fatal("prompt before an hour")
	}
	row.observe(settings, now.Add(time.Hour), bad)
	if row.prompt(settings, true) != "fix" || row.prompt(settings, false) != "ask_admin" {
		t.Fatal("permission or persistence")
	}
	row.observe(settings, now.Add(time.Hour+time.Minute), good)
	if row.prompt(settings, true) != "hidden" || row.firstFail != nil || row.lastPass == nil {
		t.Fatal("one pass must clear")
	}
	now = now.Add(2 * time.Hour)
	unreachable := MailDnsObservation{State: "unreachable"}
	row.observe(settings, now, unreachable)
	row.observe(settings, now.Add(5*time.Hour), unreachable)
	if row.prompt(settings, true) != "hidden" {
		t.Fatal("early timeout prompt")
	}
	row.observe(settings, now.Add(6*time.Hour), unreachable)
	if row.prompt(settings, true) != "fix" {
		t.Fatal("transport failed for six hours")
	}
	row.kind = "label"
	row.observe(settings, now.Add(7*time.Hour), MailDnsObservation{State: "bogus"})
	if row.prompt(settings, true) != "ours" {
		t.Fatal("hosted DNSSEC must page the operator")
	}
	row.grace(settings, now, MailDnsObservation{ReplacedTtl: 365 * 24 * time.Hour})
	if !row.graceUntil.Equal(now.Add(24 * time.Hour)) {
		t.Fatal("grace cap")
	}
}

// A stored row found changed inside its own window reads wrong and counts as no failure: the prompt's two failing checks
// both come after the caches have had their time (D-MAILDNS-8).
func TestMailDnsPersistenceCountsPastTheWindow(t *testing.T) {
	settings := DefaultMailDnsSettings()
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	row := &mailDnsCheck{domain: "abc.zone.example", kind: "label"}
	row.grace(settings, now, MailDnsObservation{ReplacedTtl: time.Hour})
	drift := MailDnsObservation{State: "wrong", Reason: "hosted_drift"}
	for _, check := range []struct {
		after  time.Duration
		count  int
		prompt string
	}{
		{time.Minute, 0, "hidden"},
		{time.Hour, 1, "hidden"},
		{2*time.Hour - time.Minute, 2, "hidden"},
		{2 * time.Hour, 3, "ours"},
	} {
		row.observe(settings, now.Add(check.after), drift)
		if row.State != "wrong" || row.failCount != check.count || row.prompt(settings, true) != check.prompt {
			t.Fatalf("%s after the change the row is %s with %d failures and prompts %s", check.after, row.State, row.failCount, row.prompt(settings, true))
		}
	}
}

// While a fix propagates, a person's shows as checking, and a device's where the fault it ended had lasted long enough
// to prompt someone. A key put back sooner, and the server's own repair, prompt no one.
func TestMailDnsFixPrompt(t *testing.T) {
	settings := DefaultMailDnsSettings()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first := now.Add(-settings.FirstRetry)
	for _, test := range []struct {
		by        string
		failCount int
		prompt    string
	}{
		{by: "", failCount: 2, prompt: "hidden"},
		{by: "server", failCount: 2, prompt: "hidden"},
		{by: "device", failCount: 1, prompt: "hidden"},
		{by: "device", failCount: 2, prompt: "checking"},
		{by: "person", failCount: 0, prompt: "checking"},
	} {
		check := mailDnsCheck{
			MailRecord: MailRecord{State: "propagating", Reason: "waiting_for_dns", FixedBy: test.by},
			kind:       "label", lastCheck: now, failCount: test.failCount,
		}
		if test.failCount != 0 {
			check.firstFail = &first
		}
		for _, admin := range []bool{true, false} {
			if got := check.prompt(settings, admin); got != test.prompt {
				t.Errorf("a fix by %q after %d failures prompts %s, admin %t", test.by, test.failCount, got, admin)
			}
		}
	}
}

// Exercise both bounds of the per-kind repair limit, including equality.
func TestMailDnsRepairBreaker(t *testing.T) {
	for _, test := range []struct {
		affected int
		networks int
		block    bool
	}{
		{affected: 50, networks: 51, block: false},
		{affected: 51, networks: 51, block: true},
		{affected: 51, networks: 10000, block: false},
		{affected: 100, networks: 10000, block: false},
		{affected: 101, networks: 10000, block: true},
	} {
		if got := mailDnsRepairBlocked(DefaultMailDnsSettings(), test.affected, test.networks); got != test.block {
			t.Errorf("breaker %+v returned %t", test, got)
		}
	}
}

// MAILDNS-19 to 22. Floor inheritance, report destinations, message and
// reporter thresholds and the fractional cutoff are independent.
func TestMailDnsManagedSteps(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	take := "v=DMARC1; p=none; sp=reject; pct=30; rua=mailto:a@shop.example; ruf=mailto:b@shop.example; fo=1"
	step, served, err := managedMailDmarcPolicy(take, "", "mailto:token@rpt.example")
	if err != nil || strings.Contains(step, "token@") || !strings.Contains(served, "rua=mailto:a@shop.example,mailto:token@rpt.example") ||
		!strings.Contains(step, "ruf=mailto:b@shop.example") || !strings.Contains(step, "t=y") || !strings.Contains(step, "adkim=s") || strings.Contains(step, "pct=") {
		t.Fatalf("take %q %q %v", step, served, err)
	}
	window := mailDmarcWindow{days: 14, reporters: 2, messages: 2000, failingCount: 10, failingPrefix: "203.0.113.0/24"}
	month := now.AddDate(0, 0, -30)
	if got, hold, err := window.next(step, month, now); err != nil || got != step || !strings.Contains(hold, "203.0.113.0/24") {
		t.Fatalf("hold %q %q %v", got, hold, err)
	}
	window.messages++
	if got, _, err := window.next(step, month.Add(time.Minute), now); err != nil || got != step {
		t.Fatal("early step")
	}
	for _, expected := range []string{"none", "quarantine", "reject", "reject"} {
		got, hold, err := window.next(step, month, now)
		if err != nil || hold != "" || !strings.Contains(got, "; p="+expected) || !strings.Contains(got, "sp=reject") || strings.Contains(got, "t=y") {
			t.Fatalf("step %s %q %v", got, hold, err)
		}
		step = got
	}
	for _, sparse := range []mailDmarcWindow{{days: 13, reporters: 2, messages: 100}, {days: 14, reporters: 1, messages: 100}, {days: 14, reporters: 2, messages: 99}} {
		if got, hold, _ := sparse.next(step, month, now); step != got || hold != "waiting_for_reports" {
			t.Fatalf("sparse sample %+v", sparse)
		}
	}
	stronger, _, err := managedMailDmarcPolicy("v=DMARC1; p=none; np=none", "v=DMARC1; p=quarantine; sp=reject", "mailto:t@rpt.example")
	if err != nil || !strings.Contains(stronger, "p=quarantine") || !strings.Contains(stronger, "np=reject") {
		t.Fatalf("floor %q %v", stronger, err)
	}
	for _, value := range []string{"v=DMARC1; p=none; p=reject", "v=DMARC1; p=reject\nother", "v=DMARC1; pct=80", "v=DMARC1; p=x"} {
		if _, _, err := managedMailDmarcPolicy(value, "", "mailto:t@rpt.example"); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

// MAILDNS-12. Verify the actual bytes the fake browser gives the host.
// Redirects convey no authority and no application secret is in the URL.
func TestMailDnsSignedTemplate(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	host := &MailDnsConnectHost{SigningKey: key}
	provider := &MailDnsProvider{Id: "zone.example", ApplyBase: "https://consent.zone.example"}
	custom := &mailDnsCustom{domain: "shop.example", token: "synthetic", root: "zone.example.", apex: "label.zone.example.", policy: &DnsZoneMailPolicy{ReportToken: "reports"}}
	apply, err := host.signedUrl(provider, custom, []string{"delegate", "managed"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(apply)
	if err != nil || u.Host != "consent.zone.example" || !strings.HasSuffix(u.Path, "/providers/bringyour.com/services/mail/apply") {
		t.Fatalf("apply %q %v", apply, err)
	}
	query := u.Query()
	sig, err := base64.StdEncoding.DecodeString(query.Get("sig"))
	if err != nil {
		t.Fatal(err)
	}
	// A host names the key's record by key and verifies the rest of the query as sent.
	signed, suffix, found := strings.Cut(u.RawQuery, "&sig=")
	if !found || query.Get("key") != "_dck1" || !strings.HasSuffix(suffix, "&key=_dck1") || strings.Contains(signed, "key=") {
		t.Fatalf("signed query %q", u.RawQuery)
	}
	query.Del("sig")
	query.Del("key")
	hash := sha256.Sum256([]byte(signed))
	if err = rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, hash[:], sig); err != nil || query.Get("net") != "label" || query.Get("domain") != "shop.example" ||
		query.Get("acme") != "synthetic" || query.Get("tok") != "reports" || strings.Contains(strings.ToLower(apply), "spf=") {
		t.Fatalf("signed template %v %v", query, err)
	}
	query.Set("domain", "other.example")
	hash = sha256.Sum256([]byte(query.Encode()))
	if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, hash[:], sig) == nil {
		t.Fatal("tampered domain accepted")
	}
	provider.ApplyBase = "http://insecure.example"
	if _, err := host.signedUrl(provider, custom, nil); err == nil {
		t.Fatal("insecure template")
	}
}

// Check the destinations consulted for a private name without sending a public query.
func TestMailDnsPrivateAnswers(t *testing.T) {
	reader := &mailDnsReader{authorities: []string{"ns1", "ns2"}, validators: [2]string{"inside", "outside"}}
	var calls []string
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		calls = append(calls, endpoint+"/"+transport)
		reply := new(dns.Msg)
		reply.SetReply(query)
		reply.Authoritative = !query.RecursionDesired
		if endpoint == "ns1" && transport == "udp" {
			reply.Truncated = true
		} else {
			reply.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 3600}, Txt: []string{"v=spf1 -all"}}}
		}
		return reply, nil
	}
	q := MailDnsQuestion{Owner: "private.label.zone.example.", Domain: "label.zone.example", Kind: "label", Type: "TXT", Want: "v=spf1 -all", Private: true}
	evidence := reader.ReadMailRecord(context.Background(), q)
	if !slices.Equal(calls, []string{"ns1/udp", "ns1/tcp", "ns2/udp", "inside/udp", "outside/udp"}) || evidence.Authorities[0].State != "ok" {
		t.Fatalf("private reads %v %+v", calls, evidence)
	}
	q.Kind = "custom"
	reader.ReadMailRecord(context.Background(), q)
	if len(calls) != 5 {
		t.Fatal("private name reached another authority")
	}
}

// Retain the legacy selector owner and record type only for the applicable delegation mode.
func TestMailDnsCustomSelectorFallback(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		legacy    bool
		wantOwner string
		wantType  string
	}{
		{mode: "", legacy: false, wantOwner: "ur._domainkey.shop.example.", wantType: "NS"},
		{mode: "", legacy: true, wantOwner: "_domainkey.shop.example.", wantType: "NS"},
		{mode: "cname", legacy: false, wantOwner: "key.ur._domainkey.shop.example.", wantType: "CNAME"},
		{mode: "cname", legacy: true, wantOwner: "key._domainkey.shop.example.", wantType: "CNAME"},
	} {
		zone := &mailDnsSnapshot{
			root: "zone.example.", apex: "net.zone.example.",
			selectors: map[string][]string{"shop.example": {"key"}, "other.example": {"other"}},
		}
		if tc.legacy {
			zone.delegations = []string{"_domainkey.shop.example."}
		}
		zone.addCustomDomain("shop.example", "token", "off", "", tc.mode, nil)
		count := 0
		for _, target := range zone.targets {
			if strings.Contains(target.Owner, "_domainkey.") {
				count++
				if target.Owner != tc.wantOwner || target.Type != tc.wantType || target.Type == "CNAME" && target.Want != "key._domainkey.net.zone.example." {
					t.Fatalf("selector scope %+v for %+v", target, tc)
				}
			}
			row := mailDnsCheck{domain: target.Domain, MailRecord: MailRecord{Owner: target.Owner, Type: target.Type}}
			if target.Owner == "shop.example." && target.Type == "TXT" && row.applyGroup() != "" {
				t.Fatal("customer SPF in consent")
			}
		}
		if count != 1 {
			t.Fatalf("%d selector changes", count)
		}
	}
}

// Multiple failed repairs for one network must contribute just one warning.
func TestMailDnsRepairWarnsOncePerNetwork(t *testing.T) {
	pass := MailDnsPass{}
	first, other := server.NewId(), server.NewId()
	if pass.failedRepair(first) || !pass.failedRepair(first) || pass.failedRepair(first) || pass.failedRepair(other) || !pass.failedRepair(other) {
		t.Fatalf("repair warnings %+v", pass)
	}
}

// A pass leaves a network that failed NetworkTries times in a row, carries its count in the job's args from one batch to
// the next, and once the checks end counts only the networks it left without one.
func TestMailDnsPassLeavesANetworkThatKeepsFailing(t *testing.T) {
	settings := DefaultMailDnsSettings()
	pass := &MailDnsPass{}
	left, once, passed := server.NewId(), server.NewId(), server.NewId()
	for try := range settings.NetworkTries {
		if len(pass.left(settings)) != 0 {
			t.Fatalf("left after %d tries: %+v", try, pass.Failures)
		}
		pass.failed(left)
		data, err := json.Marshal(pass)
		if err != nil {
			t.Fatal(err)
		}
		pass = &MailDnsPass{}
		if err := json.Unmarshal(data, pass); err != nil {
			t.Fatal(err)
		}
	}
	pass.failed(once)
	pass.failed(passed)
	pass.passed(passed)
	if !slices.Equal(pass.left(settings), []server.Id{left}) || !pass.counts(left) || !pass.counts(once) || pass.counts(passed) {
		t.Fatalf("the pass counts %+v and leaves %v", pass.Failures, pass.left(settings))
	}
	pass.endChecks(settings)
	if !pass.counts(left) || pass.counts(once) {
		t.Fatalf("after the checks the pass counts %+v", pass.Failures)
	}
}

// A changed answer can stay cached for the old TTL even if its replacement expires sooner.
func TestMailDnsCustomChangeUsesReplacedTtl(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	settings := DefaultMailDnsSettings()
	check := &mailDnsCheck{kind: "custom"}
	stale := MailDnsObservation{State: "wrong", Have: "old", ReplacedTtl: time.Hour}
	current := MailDnsObservation{State: "ok", Have: "new", ReplacedTtl: time.Minute}
	evidence := MailDnsEvidence{Authorities: []MailDnsObservation{stale, stale}, Validators: [2]MailDnsObservation{stale, stale}}
	check.cacheGrace(settings, now, evidence)
	check.observe(settings, now, check.finding(now, evidence))
	now = now.Add(time.Hour)
	evidence.Authorities = []MailDnsObservation{current, current}
	check.cacheGrace(settings, now, evidence)
	check.observe(settings, now, check.finding(now, evidence))
	if !check.nextCheck(settings).Equal(now.Add(time.Hour)) || check.State != "propagating" || check.failCount != 0 {
		t.Fatalf("new authoritative answer %+v", check)
	}
}

// A worker can narrow its own thresholds without changing the policy at another worker or the monitor.
func TestMailDnsSettingsSeparateWorkerAndReaderLimits(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	limits := DefaultMailDnsSettings()
	other := DefaultMailDnsSettings()
	limits.JitterBuckets = 0
	limits.Daily = 17 * time.Minute
	check := &mailDnsCheck{domain: "shop.example", lastCheck: now}
	if next := check.nextCheck(limits); !next.Equal(now.Add(limits.Daily)) {
		t.Fatalf("unexpected next read %v", next)
	}
	limits.RepairMinimum = 1
	limits.RepairDenominator = 50
	if mailDnsRepairBlocked(limits, 2, 100) || !mailDnsRepairBlocked(limits, 3, 100) || mailDnsRepairBlocked(other, 3, 100) {
		t.Fatal("the repair breaker ignored its own limits")
	}
	limits.ReportMinDays = 17
	step := "v=DMARC1; p=none"
	window := mailDmarcWindow{limits: limits, days: 16, reporters: 3, messages: 1000}
	since := now.AddDate(0, 0, -limits.PolicyStepDays)
	if got, hold, err := window.next(step, since, now); err != nil || got != step || hold != "waiting_for_reports" {
		t.Fatal("an insufficient reporting window advanced the policy", err)
	}
	window.limits = other
	if got, hold, err := window.next(step, since, now); err != nil || got == step || hold != "" {
		t.Fatal("a separate worker inherited the tighter threshold", err)
	}
	limits.DnsEdnsMaxBytes = 1100
	limits.DnsUdpMaxBytes = 1
	transports := []string{}
	reader := &mailDnsReader{limits: limits, exchange: func(_ context.Context, message *dns.Msg, _, transport string) (*dns.Msg, error) {
		transports = append(transports, transport)
		if message.IsEdns0() == nil || message.IsEdns0().UDPSize() != limits.DnsEdnsMaxBytes {
			t.Fatal("EDNS bound not applied")
		}
		return new(dns.Msg).SetReply(message), nil
	}}
	if _, err := reader.ask(t.Context(), "shop.example", dns.TypeTXT, "fake", true); err != nil || !slices.Equal(transports, []string{"udp", "tcp"}) {
		t.Fatal("resolver did not honor its transport bound", err)
	}
}

// Two jobs can share DNS endpoints without sharing resolver budgets or published policy ages.
func TestMailDnsReaderUsesTheCurrentJobTimers(t *testing.T) {
	shared := &mailDnsReader{limits: DefaultMailDnsSettings()}
	job := NewMailDnsJob(shared)
	job.Settings.ResolverTimeout = 750 * time.Millisecond
	job.Settings.RootPolicyAge = 96 * time.Hour
	job.Settings.CustomPolicyAge = 10 * time.Hour
	reader := job.readerForCheck().(*mailDnsReader)
	other := NewMailDnsJob(shared).readerForCheck().(*mailDnsReader)
	for _, transport := range []string{"udp", "tcp"} {
		client := reader.client(transport)
		if client.Net != transport || client.Timeout != 750*time.Millisecond || other.client(transport).Timeout != 2*time.Second {
			t.Fatalf("wrong %s resolver timeout or transport", transport)
		}
	}
	if reader.policyAge("root") != 96*time.Hour || reader.policyAge("custom") != 10*time.Hour ||
		other.policyAge("root") != 14*24*time.Hour || other.policyAge("custom") != 24*time.Hour {
		t.Fatal("the two jobs shared a policy age or used the wrong domain kind")
	}
	if NewMailDnsJob(nil).readerForCheck() != nil || NewMailDnsJob((*mailDnsReader)(nil)).readerForCheck() != nil {
		t.Fatal("an unavailable reader must stay unavailable")
	}
}
