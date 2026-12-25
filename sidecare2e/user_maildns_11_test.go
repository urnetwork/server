//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-11: what makes the platform check a network's mail records out of turn, and how often it may.

package sidecare2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	// The host reports go to, outside the root, as the platform's own is.
	maildns11ReportHost = "rpt.reports.example"
	// An address that is not URnetwork's, whose mail in Sam's name his receivers' reports count too.
	maildns11Stranger = "203.0.113.77"
	// The aggregates of a flood. Each eighth is another's again.
	maildns11Flood = 40
	// What the attachment of a report built to exhaust the intake inflates to, past the 8 MiB it reads.
	maildns11Bomb = 9 * 1024 * 1024
	// the minute between two checks that signals ask for
	maildns11Gap = time.Minute
)

// MAILDNS-11 (INTEGRATION.md section 7.14). A receiver's report of failed signatures, a TLS report and a refusal for
// failed authentication each have Sam's records checked, at most once a minute whatever a flood says, and none prompts
// him. URnetwork's own test network sends through its sending address each day and reads what each provider made of its
// messages. The intake keeps counts, and no server of ours holds a word of Sam's mail.
func TestE2eUserMaildns11(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-11", "hosted", "store")
	closing := newCaseClose(t, "MAILDNS-11", defaultPebbleCaseCloseSettings("MAILDNS-11"))
	requireUserSdkFixture(t)
	closing.leaveOut("the case counts each report and check in the step that causes it", sidecartest.CaseCheckOnce)
	closing.leaveOut("reports and checks move no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("a check is in no device's record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		shop := &maildns11Shop{answers: map[string][]string{}}
		for _, refusal := range maildns11Refusals() {
			shop.answers[refusal.mailbox()] = []string{refusal.reply}
		}
		world, space := newMaildnsFixWorld(t, run, closing, func(settings *WorldSettings) {
			settings.Hosts.MxReportHost, settings.Hosts.SmtpReportHost = maildns11ReportHost, maildns11ReportHost
			settings.Hosts.SmtpHeloDomain, settings.Hosts.SmtpHeloName = "out.reports.example", "o1.out.reports.example"
			settings.Dnssec.Sender.MxScript = sidecartest.DefaultMxScript()
			settings.Dnssec.Sender.MxScript.AnswerMessage = shop.answer
			adjust := settings.AdjustDns
			settings.AdjustDns = func(dnsSettings *dnsservice.DnsSettings) {
				adjust(dnsSettings)
				// the address the world's smtpedge sends from, so that SPF passes
				dnsSettings.SendingAddresses[0].Address = settings.Hosts.SmtpAddress
			}
		}, WorldBlockTlsedge, WorldBlockSmtpedge, WorldBlockMxedge, WorldBlockMxedgePlatform)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		// without it every network counts as new, which publishes one name alone
		world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
		certs := defaultDnsCertsSettings()
		certs.PebbleNonceRejectPercent = 0
		stack := startDnsCertsOnWorld(t, certs, world)
		capture := world.T3().Net().Capture()
		// a device's order at api's certs routes carries its service token, and the edge and the certs worker each their
		// own key at the dns API
		for kind, source := range map[string]string{"service_token": "api request head", "dns_internal_credential": WorldBlockDns + " request head"} {
			if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
				t.Fatal(err)
			}
		}
		hostsSettings := DefaultWorldDnsHostsSettings()
		hostsSettings.CheckRoots = stack.Pebble.Roots
		fix := newMaildnsFixOn(t, run, closing, world, space, hostsSettings)
		dials := &maildns11Dials{dial: fix.hosts.dialer("urnetwork", hostsSettings.CheckSource)}
		defer model.Testing_SetMailDnsNetwork(&model.MailDnsNetwork{Dial: dials.open, Roots: stack.Pebble.Roots})()

		// Sam's laptop receives his mail and serves his domain's MTA-STS policy, both under a certificate from the ACME
		// server.
		fix.mail = func(settings *sidecar.MailSettings) { settings.Receive.MtaSts.RetryInterval = 2 * time.Second }
		fix.prepare = func(ctx context.Context, t testing.TB, opened *maildnsFixNetwork) {
			if run.Variant == "store" {
				if err := world.VerifyNetwork(ctx, opened.network, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			certifyUserTeamDomainPublisher(t, ctx, stack, opened.network, opened.laptop)
		}
		sam := fix.open(ctx, t, "sam", true, func(device *sidecar.SidecarSettings) {
			device.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
		})
		fix.prepare, fix.mail = nil, nil
		samId := sam.network.NetworkId
		maildns11AwaitPolicy(ctx, t, fix, stack.Pebble.Roots, sam.domain)
		phone := sam.openPhone(ctx, t, nil)
		defer phone.close(t)
		// what Sam writes, which no server may hold
		letter := func(to string) sidecar.Id {
			t.Helper()
			subject, text := capture.CanaryText("the subject of Sam's mail"), capture.CanaryText("the text of Sam's mail")
			sent, err := sam.client.Send(ctx, &sidecar.MailSendArgs{From: sam.address, To: []string{world.dnssec.sender.Address(to)}, Subject: subject, Text: text})
			if err != nil || sent == nil || sent.SendId == (sidecar.Id{}) {
				t.Fatalf("send Sam's message to %s: %+v, %v", to, sent, err)
			}
			closing.Screens().Showed("laptop", "the message Sam wrote", subject+"\n"+text)
			return sent.SendId
		}
		outcome := func(sendId sidecar.Id, want sidecar.SmtpOutcomeKind) {
			t.Helper()
			userRecoveryWait(ctx, t, fmt.Sprintf("a message to end as outcome %d", want), func() (bool, error) {
				result, err := sam.client.SendResult(ctx, sendId)
				if err != nil || len(result.Domains) != 1 {
					return false, err
				}
				return result.Domains[0].Outcome == want, fmt.Errorf("it is %+v", *result.Domains[0])
			})
			sam.saysStatus(ctx, t, sendId, want)
		}
		outcome(letter("support"), sidecar.SmtpOutcomeSent)
		selector := sam.selector(ctx, t, sam.domain)
		fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		fix.begin(ctx, t, samId)
		quiet := func(when string) {
			t.Helper()
			if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
				t.Errorf("Sam's records %s: %v; the checks' connections:\n%s", when, err, dials.last())
			}
		}

		reports := openMaildns11Reports(ctx, t, fix, sam, selector.Selector)
		checks := &maildns11Checks{settings: defaultMaildns11Settings(), fix: fix, networkId: samId}
		counted := func(kind smtpedgeservice.SmtpReportOutcome) int { return world.PlatformReportOutcomes()[kind] }
		// the network's mailbox takes a sealed copy of each report once its key is served
		userRecoveryWait(ctx, t, "the first report of Sam's mail", func() (bool, error) {
			err := reports.send(ctx, t, "first", reports.record(12, "pass"))
			return err == nil, err
		})
		fix.check(ctx, t, time.Now(), samId)
		checks.pass(ctx, t)
		quiet("before any signal")

		// 1. A report without failures asks for nothing, nor do failures of mail that others sent in Sam's name. One with
		// failures from URnetwork's own address has his records checked within the minute: all are as set, and nothing
		// prompts him.
		scheduled := checks.due(ctx, t)
		if early := checks.last().Add(time.Hour); scheduled.Before(early) {
			t.Fatalf("after a check of records that are all as set the next is due at %v", scheduled)
		}
		if err := reports.send(ctx, t, "clean", reports.record(40, "pass"), reports.stranger(500)); err != nil {
			t.Fatalf("a report without failures: %v", err)
		}
		if due := checks.due(ctx, t); !due.Equal(scheduled) {
			t.Errorf("a report without failures of URnetwork's mail moved the next check to %v", due)
		}
		if err := reports.send(ctx, t, "failures", reports.record(40, "pass"), reports.record(7, "fail"), reports.stranger(500)); err != nil {
			t.Fatalf("a report with failures: %v", err)
		}
		due := checks.requireTriggered(ctx, t, "a report with failures")
		quiet("after a report with failures")

		// Also: a flood of such reports in that minute, one built to exhaust the intake among them. The intake counts each
		// report once and refuses that one, and the check stays the one that is due.
		stored := reports.stored(ctx, t)
		before := []int{counted(smtpedgeservice.SmtpReportOutcomeCounted), counted(smtpedgeservice.SmtpReportOutcomeDuplicate), counted(smtpedgeservice.SmtpReportOutcomeRefused)}
		taken := reports.flood(ctx, t, "flood")
		bomb, err := reports.feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{
			Recipient: reports.recipient, ReportId: strings.Repeat("a", maildns11Bomb), Begin: reports.begin,
			Records: []*sidecartest.SmtpFixtureDmarcRecord{reports.record(1, "fail")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := reports.feed.Send(ctx, bomb); err != nil && !mailReportPermanent(err) {
			t.Errorf("a report whose attachment inflates past the bound: %v", err)
		}
		added := counted(smtpedgeservice.SmtpReportOutcomeCounted) - before[0]
		if repeated := counted(smtpedgeservice.SmtpReportOutcomeDuplicate) - before[1]; added+repeated != taken || added > maildns11Flood*7/8 || repeated == 0 {
			t.Errorf("the intake counted %d reports of the %d it took, %d of them again", added, taken, repeated)
		}
		if refused := counted(smtpedgeservice.SmtpReportOutcomeRefused) - before[2]; refused != 1 {
			t.Errorf("the intake refused %d reports, not the one past its bound", refused)
		}
		if now := reports.stored(ctx, t); now.reports != stored.reports+added || now.messages != stored.messages+added || now.signed != stored.signed {
			t.Errorf("after a flood of %d reports of one failure each the intake holds %+v, and held %+v", added, now, stored)
		}
		if again := checks.due(ctx, t); !again.Equal(due) {
			t.Errorf("the flood moved the check that was due at %v to %v", due, again)
		}
		checks.await(ctx, t, "the check the report asked for")
		quiet("after the check the report asked for")
		if due := checks.due(ctx, t); due.Before(checks.last().Add(time.Hour)) {
			t.Errorf("one check did not answer the whole flood: the next is due at %v", due)
		}

		// 2. A TLS report says that a sender could not fetch the policy. The next check fetches it from the policy host
		// and meets the mail host, both under certificates it trusts.
		dials.reset()
		report, err := reports.feed.Tls(ctx, &sidecartest.TlsReportArgs{Recipient: reports.recipient, ReportId: "tls", Begin: reports.begin, Policies: []*sidecartest.SmtpFixtureTlsRptPolicy{{
			PolicyType: "sts", PolicyDomain: sam.domain, SuccessCount: 9, FailureCount: 3, ResultType: "sts-policy-fetch-error", SendingMtaIp: maildns11Stranger,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reports.feed.Send(ctx, report); err != nil {
			t.Fatalf("a TLS report with failures: %v", err)
		}
		due = checks.requireTriggered(ctx, t, "a TLS report with failures")
		reports.flood(ctx, t, "second flood")
		if again := checks.due(ctx, t); !again.Equal(due) {
			t.Errorf("a flood moved the check of the policy host from %v to %v", due, again)
		}
		checks.await(ctx, t, "the check the TLS report asked for")
		quiet("after the check the TLS report asked for")
		if policy, mail := dials.count("443"), dials.count("25"); policy == 0 || mail == 0 {
			t.Errorf("that check met the policy host %d times and the mail host %d times", policy, mail)
		}
		section := maildnsFixDomain(t, fix.screen(ctx, t, "phone", phone.app), sam.domain)
		tlsaOwner := maildnsFixRead[string](ctx, t, `SELECT owner FROM network_dns_record WHERE network_id = $1 AND rrtype = $2`, samId, int(dns.TypeTLSA))
		for owner, rrtype := range map[string]string{"_mta-sts." + sam.domain: "TXT", tlsaOwner: "TLSA", selector.Owner: "TXT", "_smtp._tls." + sam.domain: "TXT"} {
			if row := maildnsFixRecord(section, owner, rrtype); row == nil || row.State != "ok" {
				t.Errorf("the check read %s %s as %+v", owner, rrtype, row)
			}
		}
		if len(checks.times) != 3 || checks.times[1].Sub(checks.times[0]) < maildns11Gap || checks.times[2].Sub(checks.times[1]) < maildns11Gap {
			t.Errorf("the reports had Sam's records checked at %v, not once a minute", checks.times)
		}

		// A provider that repeats itself, and a forger, ask for nothing.
		scheduled = checks.due(ctx, t)
		if run.Chaos {
			if err := world.Restart(WorldBlockMxedgePlatform); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		unverified := counted(smtpedgeservice.SmtpReportOutcomeUnverified)
		if err := reports.feed.Repeat(ctx, report, 3); err != nil {
			t.Errorf("a TLS report that came again: %v", err)
		}
		forged, err := reports.build(ctx, "forged", reports.record(9, "fail"))
		if err != nil {
			t.Fatal(err)
		}
		if err := reports.feed.Send(ctx, forged.Unsigned()); err != nil && !mailReportPermanent(err) {
			t.Errorf("a report nobody signed: %v", err)
		}
		if now := counted(smtpedgeservice.SmtpReportOutcomeUnverified); now != unverified+1 {
			t.Errorf("the intake did not tell a report that nobody signed: %v", world.PlatformReportOutcomes())
		}
		if due := checks.due(ctx, t); !due.Equal(scheduled) {
			t.Errorf("a repeated report or a forged one moved the next check from %v to %v", scheduled, due)
		}
		reports.requireCounts(ctx, t, selector.Selector)

		// 3. A receiver refuses Sam's message for its authentication. His laptop looks at its key on both name servers at
		// once and asks the server for a check. A message that is taken causes neither.
		calls := &maildns11Calls{}
		world.T3().Api().SetApiHook(calls.hook)
		defer world.T3().Api().SetApiHook(nil)
		looked := sam.looks(selector.Owner)
		outcome(letter("support"), sidecar.SmtpOutcomeSent)
		maildns11Quiet(ctx, t, func() int { return sam.looks(selector.Owner)["ns1"] + sam.looks(selector.Owner)["ns2"] })
		plain := sam.looks(selector.Owner)
		plain["ns1"], plain["ns2"] = plain["ns1"]-looked["ns1"], plain["ns2"]-looked["ns2"]
		if calls.count() != 0 {
			t.Fatalf("a message that was taken had the laptop ask for %d checks", calls.count())
		}
		refusals := maildns11Refusals()
		if run.Variant == "store" {
			// a network with its own store is on Community, which sends five messages a day (smtp_connections_per_day):
			// the two that are taken, one refusal for good and one for now, which goes a second time
			refusals = refusals[:2]
		}
		for index, refusal := range refusals {
			looked, asked := sam.looks(selector.Owner), calls.count()
			sendId := letter(refusal.mailbox())
			userRecoveryWait(ctx, t, "the laptop's look at its key after "+refusal.code, func() (bool, error) {
				now := sam.looks(selector.Owner)
				return looked["ns1"]+plain["ns1"] < now["ns1"] && looked["ns2"]+plain["ns2"] < now["ns2"] && asked < calls.count(),
					fmt.Errorf("it had looked %v times and has %v, a plain message takes %v, and it asked for %d checks after %d", looked, now, plain, calls.count(), asked)
			})
			outcome(sendId, refusal.outcome)
			if index == 0 {
				checks.await(ctx, t, "the check the laptop asked for")
				quiet("after the check the laptop asked for")
			}
			checks.pass(ctx, t)
		}
		for index := 4; index < len(checks.times); index++ {
			if checks.times[index].Sub(checks.times[index-1]) < maildns11Gap {
				t.Errorf("the refusals had Sam's records checked at %v, more than once a minute", checks.times[3:])
			}
		}
		quiet("after the refusals")

		// 4. The canary.
		canary := openMaildns11Canary(ctx, t, fix)
		canary.runDays(ctx, t, sam)

		if alarms := fix.hosts.Alarms(); len(alarms) != 0 {
			t.Errorf("the checks raised %+v", alarms)
		}
		closing.Screens().Says("phone", "Burner settings' mail records", sam.domain, "hidden")
		run.Complete()
		closing.finish(ctx, t)
	})
}

// A receiver's refusal of a message for its authentication, and how that message ends: a refusal for now is tried again
// and taken.
type maildns11Refusal struct {
	code    string
	reply   string
	outcome sidecar.SmtpOutcomeKind
}

// The four codes DESIGN 15.9.1 names, as Gmail, Yahoo and Outlook.com word them.
func maildns11Refusals() []*maildns11Refusal {
	return []*maildns11Refusal{
		{code: "5.7.26", reply: "550 5.7.26 Your email has been blocked because the sender is unauthenticated", outcome: sidecar.SmtpOutcomeRefused},
		{code: "4.7.27", reply: "451 4.7.27 Your email has been rate limited because SPF authentication did not pass", outcome: sidecar.SmtpOutcomeSent},
		{code: "5.7.27", reply: "550 5.7.27 Your email has been blocked because SPF authentication did not pass", outcome: sidecar.SmtpOutcomeRefused},
		{code: "5.7.515", reply: "550 5.7.515 Access denied, sending domain does not meet the required authentication level", outcome: sidecar.SmtpOutcomeRefused},
	}
}

// The mailbox at the shop that refuses with the code.
func (self *maildns11Refusal) mailbox() string {
	return "code-" + strings.ReplaceAll(self.code, ".", "-")
}

// How the shop's MX answers whole messages: each mailbox gives its answers in turn, then takes what comes.
type maildns11Shop struct {
	stateLock sync.Mutex
	answers   map[string][]string
}

// See sidecartest.MxScript.AnswerMessage.
func (self *maildns11Shop) answer(transaction *sidecartest.MxTransaction) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, recipient := range transaction.Recipients {
		mailbox, _, _ := strings.Cut(strings.Trim(recipient, "<>"), "@")
		if answers := self.answers[mailbox]; len(answers) != 0 {
			self.answers[mailbox] = answers[1:]
			return answers[0]
		}
	}
	return ""
}

// The connections the check of mail records opened, by port.
type maildns11Dials struct {
	dial func(ctx context.Context, network string, address string) (net.Conn, error)

	stateLock sync.Mutex
	counts    map[string]int
	// what each connection met, oldest first
	trail []string
}

// Opens the connection of a check, and notes it where it goes to a mail host or a policy host.
func (self *maildns11Dials) open(ctx context.Context, network string, address string) (net.Conn, error) {
	conn, err := self.dial(ctx, network, address)
	_, port, _ := net.SplitHostPort(address)
	// to a mail host or its policy host; what asks DNS tells a datagram socket by its type, so it keeps its own
	noted := port == "25" || port == "443"
	if err != nil {
		if noted {
			self.note(port, "was not opened: %v", err)
		}
		return nil, err
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.counts == nil {
			self.counts = map[string]int{}
		}
		self.counts[port]++
	}()
	if !noted {
		return conn, nil
	}
	self.note(port, "opened")
	return &maildns11Conn{Conn: conn, dials: self, port: port}, nil
}

// Adds a line to the trail of what each port did.
func (self *maildns11Dials) note(port string, format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trail = append(self.trail, time.Now().UTC().Format("15:04:05.000")+" "+port+" "+fmt.Sprintf(format, args...))
}

// The last of what the check's connections met. The check itself keeps one word for every way a policy's fetch can end.
func (self *maildns11Dials) last() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.trail[max(0, len(self.trail)-24):], "\n")
}

// A connection of the check, which notes how each read of it went.
type maildns11Conn struct {
	net.Conn
	dials *maildns11Dials
	port  string
}

// Keeps the first bytes of what was read in the trail.
func (self *maildns11Conn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	// a TLS record's type and an alert's own two bytes are its first
	self.dials.note(self.port, "read %d bytes, first % x: %v", n, b[:min(n, 7)], err)
	return n, err
}

// How often port was dialed.
func (self *maildns11Dials) count(port string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.counts[port]
}

// Counts from zero again.
func (self *maildns11Dials) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts = nil
}

// How often a device asked api for a check of its network's mail records.
type maildns11Calls struct {
	stateLock sync.Mutex
	asked     int
}

// Counts the checks of mail records that api answered.
func (self *maildns11Calls) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := serve()
	if request.URL.Path == "/mail/records/check" && err == nil && response.StatusCode == http.StatusOK {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.asked++
	}
	return response, err
}

// The checks counted so far.
func (self *maildns11Calls) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.asked
}

// Waits until count has not changed for a moment.
func maildns11Quiet(ctx context.Context, t testing.TB, count func() int) {
	t.Helper()
	last, changed := count(), time.Now()
	userRecoveryWait(ctx, t, "a quiet moment", func() (bool, error) {
		if now := count(); now != last {
			last, changed = now, time.Now()
		}
		return maildnsFixQuiet <= time.Since(changed), nil
	})
}

// Waits until a sender outside reads domain's MTA-STS policy, in force, under a certificate of roots.
func maildns11AwaitPolicy(ctx context.Context, t testing.TB, fix *maildnsFix, roots *x509.CertPool, domain string) {
	t.Helper()
	dial := fix.hosts.dialer("a sending MTA", fix.hosts.settings.CheckSource)
	edge := netip.AddrPortFrom(fix.world.Settings().LbAddress, 443).String()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) { return dial(ctx, network, edge) },
	}}
	userRecoveryWait(ctx, t, "Sam's policy host", func() (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://mta-sts."+domain+"/.well-known/mta-sts.txt", nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		if err != nil {
			return false, err
		}
		defer response.Body.Close()
		text, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		return err == nil && response.StatusCode == http.StatusOK && strings.Contains(string(text), "mode: enforce"),
			fmt.Errorf("it answers %d %q, %v", response.StatusCode, text, err)
	})
}

// How the case waits for a check of the network's records.
type maildns11Settings struct {
	// The most it waits for one, past the minute between two that signals ask for.
	CheckTimeout time.Duration
	// How often the taskworker's stand-in passes.
	PassInterval time.Duration
}

// The values the case runs with.
func defaultMaildns11Settings() *maildns11Settings {
	return &maildns11Settings{CheckTimeout: 90 * time.Second, PassInterval: 2 * time.Second}
}

// Production's check of the network's records as the taskworker runs it, every few seconds here, and each time it
// checked them.
type maildns11Checks struct {
	settings  *maildns11Settings
	fix       *maildnsFix
	networkId server.Id
	times     []time.Time
}

// When the last check ran.
func (self *maildns11Checks) last() time.Time {
	return self.times[len(self.times)-1]
}

// When the next check is due.
func (self *maildns11Checks) due(ctx context.Context, t testing.TB) time.Time {
	t.Helper()
	return maildnsFixRead[time.Time](ctx, t, `SELECT mail_records_due FROM network_dns_zone WHERE network_id = $1`, self.networkId)
}

// One pass now, which checks the network only when it is due.
func (self *maildns11Checks) pass(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.fix.hosts.RunCheck(ctx, time.Now()); err != nil {
		t.Fatalf("the check of mail records: %v", err)
	}
	last := maildnsFixRead[time.Time](ctx, t, `SELECT max(last_check_time) FROM mail_dns_check WHERE network_id = $1`, self.networkId)
	if len(self.times) == 0 || self.last().Before(last) {
		self.times = append(self.times, last)
	}
}

// Passes until the network is checked again.
func (self *maildns11Checks) await(ctx context.Context, t testing.TB, what string) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, self.settings.CheckTimeout)
	defer cancel()
	count := len(self.times)
	for self.pass(ctx, t); len(self.times) == count; self.pass(ctx, t) {
		select {
		case <-wait.Done():
			t.Fatalf("%s never came: the last was at %v, and the next is due at %v", what, self.last(), self.due(ctx, t))
		case <-time.After(self.settings.PassInterval):
		}
	}
}

// A signal made the next check due within the minute, and no sooner than a minute after the last.
func (self *maildns11Checks) requireTriggered(ctx context.Context, t testing.TB, what string) time.Time {
	t.Helper()
	due := self.due(ctx, t)
	if due.Before(self.last().Add(maildns11Gap)) || due.After(time.Now().Add(maildns11Gap)) {
		t.Errorf("%s made the next check due at %v, with the last at %v", what, due, self.last())
	}
	return due
}

// A mailbox provider that reports on Sam's mail to the address his policy names.
type maildns11Reports struct {
	fix       *maildnsFix
	feed      *sidecartest.MailReportsFeed
	networkId server.Id
	recipient string
	domain    string
	// URnetwork's sending address, and the selector the provider's records name
	source   string
	selector string
	begin    time.Time
}

// The reports about Sam's domain, sent to the address his network is given for them.
func openMaildns11Reports(ctx context.Context, t testing.TB, fix *maildnsFix, sam *maildnsFixNetwork, selector string) *maildns11Reports {
	t.Helper()
	token, err := worldNetworkReportToken(ctx, sam.network.NetworkId, sam.zone.Root)
	if err != nil {
		t.Fatal(err)
	}
	return &maildns11Reports{
		fix: fix, feed: openWorldMailReports(t, fix.world, defaultMailReportSealSettings()), networkId: sam.network.NetworkId,
		recipient: token + "@" + maildns11ReportHost, domain: sam.domain, source: fix.world.HostsSettings().SmtpAddress.String(),
		selector: selector, begin: time.Now().UTC().Truncate(24 * time.Hour),
	}
}

// count messages from URnetwork's sending address, whose signatures gave result.
func (self *maildns11Reports) record(count int, result string) *sidecartest.SmtpFixtureDmarcRecord {
	return sidecartest.DmarcRecordOf(self.domain, self.source, self.selector, count, result)
}

// count messages in Sam's name from an address that is not URnetwork's, none signed.
func (self *maildns11Reports) stranger(count int) *sidecartest.SmtpFixtureDmarcRecord {
	return sidecartest.DmarcRecordOf(self.domain, maildns11Stranger, "news", count, "fail")
}

// A DMARC report on Sam's domain with these records.
func (self *maildns11Reports) build(ctx context.Context, reportId string, records ...*sidecartest.SmtpFixtureDmarcRecord) (*sidecartest.MailReport, error) {
	return self.feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{Recipient: self.recipient, ReportId: reportId, Begin: self.begin, Records: records})
}

// Sends one aggregate once, and answers what the listener did.
func (self *maildns11Reports) send(ctx context.Context, t testing.TB, reportId string, records ...*sidecartest.SmtpFixtureDmarcRecord) error {
	t.Helper()
	report, err := self.build(ctx, reportId, records...)
	if err != nil {
		t.Fatal(err)
	}
	return self.feed.Send(ctx, report)
}

// Many aggregates at once, each of one failure from URnetwork's address and each eighth another's id again. It returns
// how many the listener took; it may only put the others off.
func (self *maildns11Reports) flood(ctx context.Context, t testing.TB, name string) int {
	t.Helper()
	sent := len(self.feed.Sent())
	taken, err := self.feed.Flood(ctx, maildns11Flood, func(ctx context.Context, index int) (*sidecartest.MailReport, error) {
		if index%8 == 7 {
			index--
		}
		return self.build(ctx, fmt.Sprintf("%s-%d", name, index), self.record(1, "fail"))
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, delivery := range self.feed.Sent()[sent:] {
		if delivery.Err != nil && mailReportPermanent(delivery.Err) {
			t.Errorf("the listener refused %s for good: %v", delivery.Report.ReportId, delivery.Err)
		}
	}
	if taken < maildns11Flood/2 {
		t.Errorf("the listener took %d reports of %d", taken, maildns11Flood)
	}
	return taken
}

// What the intake holds of Sam's aggregates.
type maildns11Stored struct {
	reports  int
	messages int
	signed   int
}

// What is stored of the network's reports.
func (self *maildns11Reports) stored(ctx context.Context, t testing.TB) maildns11Stored {
	t.Helper()
	read := func(what string) int {
		t.Helper()
		return maildnsFixRead[int](ctx, t, `SELECT `+what+` FROM smtp_dmarc_daily WHERE network_id = $1 AND kind = $2`, self.networkId, smtpedgeservice.SmtpAggregateKindDmarc)
	}
	return maildns11Stored{
		reports: read(`count(DISTINCT report_id)`), messages: read(`coalesce(sum(message_count), 0)::bigint`), signed: read(`coalesce(sum(dkim_pass_count), 0)::bigint`),
	}
}

// The intake kept counts for Sam's domain and URnetwork's own address alone: what others sent in his name is not among
// them, and no row names an address or a selector.
func (self *maildns11Reports) requireCounts(ctx context.Context, t testing.TB, selector string) {
	t.Helper()
	if stored := self.stored(ctx, t); stored.messages < 12+40+47 || stored.messages > 12+40+47+2*maildns11Flood || stored.signed != 12+40+40 {
		t.Errorf("the intake counts %+v", stored)
	}
	rows := maildnsFixRead[string](ctx, t, `SELECT string_agg(to_jsonb(daily)::text, E'\n') FROM smtp_dmarc_daily daily WHERE network_id = $1`, self.networkId)
	for _, private := range []string{maildns11Stranger, self.source, selector} {
		if strings.Contains(rows, private) {
			t.Errorf("the intake keeps %s: %s", private, rows)
		}
	}
	domains := maildnsFixRead[[]string](ctx, t, `SELECT array_agg(DISTINCT header_from::text) FROM smtp_dmarc_daily WHERE network_id = $1`, self.networkId)
	if !slices.Equal(domains, []string{self.domain}) {
		t.Errorf("the intake counts for %q", domains)
	}
}
