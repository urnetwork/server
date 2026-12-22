//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-18 (INTEGRATION.md, DESIGN section 15.9.1's "Who sees what"): a day of Sam's mail, with everything that watches
// its records running beside it. What the services keep is read as an operator would read it, and what the public
// resolvers and the DNS host were asked is read from their own logs. Last, an operator made to lie serves a forged
// record under the zone's own keys and says all is well, and Sam's laptop finds it out from outside.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// who asks, in the DNS logs: the laptop's mail, and its zone watch
	maildnsPrivateLaptop = "sam's laptop"
	maildnsPrivateWatch  = "sam's laptop's zone watch"
)

type maildnsPrivateSettings struct {
	*maildnsManagedSettings
	// how often the zone watch passes, for its six hours
	WatchPassInterval time.Duration
	Mail              *worldSmokeMailSettings
}

func defaultMaildnsPrivateSettings() *maildnsPrivateSettings {
	settings := &maildnsPrivateSettings{
		maildnsManagedSettings: defaultMaildnsManagedSettings(),
		WatchPassInterval:      2 * time.Second,
		Mail:                   defaultWorldSmokeMailSettings(),
	}
	settings.Mail.Mail.DeliveryTimeout = time.Minute
	return settings
}

// Sam's network: his laptop, which receives, sends and watches the zone, and his phone.
type maildnsPrivate struct {
	*maildnsManaged
	settings   *maildnsPrivateSettings
	network    *WorldNetwork
	laptop     *sidecart3.T3Device
	laptopMail *sidecar.MailClient
	phone      *maildnsManagedPerson
	zone       *sidecar.DnsZone
	spkiSha256 []byte
	capture    *sidecartest.PrivacyCapture
	closing    *caseClose
	// the laptop's own address, and its burners: one it replied from, and one that only receives
	personal  string
	replying  *sidecar.MailBurnerCreated
	receiving *sidecar.MailBurnerCreated
	// the zone watch's alarms on the laptop
	alarmCount atomic.Int64
}

// Nothing that checks, repairs, signals or fixes mail records reads mail, and no burner's name leaves for a third party.
func TestE2eUserMaildns18(t *testing.T) {
	requireUserSdkFixture(t)
	run := newSafeQualification(t, "MAILDNS-18", "hosted", 1)
	t.Cleanup(func() { run.report(t) })
	closing := newCaseClose(t, "MAILDNS-18", nil)
	closing.leaveOut("the case counts each message, apply and record where it reads them", sidecartest.CaseCheckOnce)
	closing.leaveOut("the checks draw on no balance, and what mail costs is MAIL-1's and TIER-22's to hold", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case changes no signed configuration of its own", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case holds the phone's mail records to the states it names", sidecartest.CaseCheckScreen)
	settings := defaultMaildnsPrivateSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, settings.configureWorld, func(settings *WorldSettings) {
			settings.Blocks = append(settings.Blocks, WorldBlockSmtpedge)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		sam := &maildnsPrivate{
			maildnsManaged: &maildnsManaged{settings: settings.maildnsManagedSettings, run: run, world: world, domainOwners: map[string]string{}},
			settings:       settings, closing: closing, capture: closing.currentCapture(),
		}
		defer sam.maildnsManaged.close(t)
		sam.open(ctx, t)
		sam.openDomain(ctx, t)

		// 1. A day of mail and replies, with every check and signal.
		sam.exchangeMail(ctx, t)
		sam.passDay(ctx, t)
		sam.outage(ctx, t, maildnsManagedAcme)

		// 2 to 4. What the public resolvers, the stores and the DNS host hold of it.
		sam.checkResolvers(t)
		sam.checkStores(ctx, t)
		sam.checkDnsHost(t)
		sam.checkMetadata(t)

		// Also: the operator lies.
		sam.checkForgery(ctx, t)
		closing.finish(ctx, t)
	})
}

// Sam's laptop with mail on, receiving, sending and watching its zone, and his phone beside it.
func (self *maildnsPrivate) open(ctx context.Context, t testing.TB) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	world, mail := self.world, self.settings.Mail
	var err error
	self.hosts, err = world.StartDnsHosts(nil)
	check(err)
	internet := self.hosts.Internet()
	// This resolver serves the zone watch too, which passes far more often here than once in six hours.
	internet.Resolver(worldDnsPublicResolver).Adjust(func(settings *sidecartest.FakeValidatingResolverSettings) { settings.KeepNothing = true })
	self.network, err = world.AddNetwork(ctx, "sam", 1, func(_ string, device *sidecar.SidecarSettings) {
		proverSettings := sidecartest.SmtpSendWorldProver(mail.Prover.DataProofByteCount)
		proverSettings.Measure = &sidecar.SmtpProverMeasure{
			DataProofBytes: mail.Prover.DataProofByteCount, DataBytesPerSecond: mail.Prover.DataBytesPerSecond,
			MeasureTime: time.Now(), UnitTime: mail.Prover.UnitTime, HeadByteCount: mail.Prover.HeadByteCount,
			HeaderRecordByteCount: mail.Prover.HeaderRecordByteCount, EnvelopeGroupCount: mail.Prover.EnvelopeGroupCount,
		}
		device.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(proverSettings)
		device.Connect.SmtpSender.OutboxPollInterval = time.Second
	})
	check(err)
	self.networkId, self.laptop = self.network.NetworkId, self.network.Owner()
	check(worldAgeNetwork(ctx, self.networkId, mail.SenderNetworkAge))
	check(world.VerifyNetwork(ctx, self.network, false, nil))
	_, err = world.SaveAclPolicy(ctx, self.network, self.laptop, worldAclPolicy(mail.AclGrants...))
	check(err)
	// Sam says yes on the laptop to his address and to each reply.
	_, err = world.InstallDeviceGate(ctx, self.laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail)
	check(err)
	root, signIn, err := model.MintNetworkSignIn(ctx, self.network.OwnerUserId, self.networkId, "password", false)
	check(err)
	if signIn == nil || root == "" {
		t.Fatal("Sam did not sign in")
	}
	self.root = "Bearer " + root

	core := self.laptop.Sidecar()
	watch := sidecar.DefaultDnsWatchComponentSettings()
	watch.Watch.Interval, watch.Watch.Jitter = self.settings.WatchPassInterval, 0
	watch.Doh.ForwarderFactory = func() (*sidecar.DnsWatchForwarders, error) {
		return &sidecar.DnsWatchForwarders{Forwarders: []sidecar.DnsWatchForwarder{
			internet.Resolver(worldDnsDeviceResolver).Forwarder(maildnsPrivateWatch), internet.Resolver(worldDnsPublicResolver).Forwarder(maildnsPrivateWatch),
		}}, nil
	}
	remove := core.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventDnsAlarm {
			self.alarmCount.Add(1)
		}
	})
	t.Cleanup(remove)
	_, err = core.AddComponent(core.NewDnsWatchComponent(watch))
	check(err)

	mailSettings, err := world.deviceMailSettings(maildnsPrivateLaptop, true, mail.Mail)
	check(err)
	anchors, err := world.dnssec.Anchors()
	check(err)
	party := world.dnssec.As(maildnsPrivateLaptop)
	mailSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
		return &sidecar.MailSenderResolver{Doh: party, Anchors: anchors, DialAuthority: party.DialAuthority}, nil
	}
	// before StartMail, which keeps the settings the first call gave
	_, err = core.MailWith(mailSettings)
	check(err)
	self.laptopMail, err = world.StartMail(ctx, self.laptop, true, mail.Mail)
	check(err)
	_, err = world.EnableMail(ctx, self.laptop, self.laptopMail, mail.Mail)
	check(err)
	check(worldAgeMailEnable(ctx, self.networkId, mail.SenderMailAge))
	check(world.AwaitSockets(ctx, self.laptop, nil))
	alias, err := self.laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
	check(err)
	if alias == nil || !alias.Known {
		t.Fatalf("Sam has no address: %+v", alias)
	}
	self.personal = alias.Address
	_, err = world.AwaitMailReceiver(ctx, self.laptop, self.laptopMail, mail.Mail)
	check(err)
	awaitBurnerSender(ctx, t, self.laptopMail, mail.Mail)
	self.spkiSha256, err = worldTlsKeySpkiSha256(self.laptop)
	check(err)
	self.zone, err = worldDeviceZone(ctx, self.laptop)
	check(err)
	self.phone = self.openPerson(ctx, t, "sam", self.root, self.laptop)
	// closed with the rest of the world's people
	self.ana = self.phone
	self.openOutside(ctx, t)
}

// The network's own mail domain, <label>.<root> without a final dot.
func (self *maildnsPrivate) domain() string {
	return self.zone.Label + "." + strings.TrimSuffix(self.zone.Root, ".")
}

// acme.example at the DNS host with Domain Connect, under Manage for me by one approval there.
func (self *maildnsPrivate) openDomain(ctx context.Context, t testing.TB) {
	t.Helper()
	self.addDomain(ctx, t, maildnsManagedAcme, WorldDnsHostConnect, "v=DMARC1; p=quarantine; rua=mailto:"+maildnsManagedAcmeReports)
	host := self.hosts.Internet().Host(WorldDnsHostConnect)
	self.checkNow(ctx, t, self.phone)
	change := userTeamDomainCall[model.MailDnsChange](t, ctx, self.world, http.MethodPost, "/network/dns/dmarc-manage", self.root,
		&model.MailDnsManageArgs{Domain: maildnsManagedAcme, Manage: true})
	if len(change.Records) != 1 {
		t.Fatalf("Manage for me answers %+v", change)
	}
	self.domainOwners[maildnsManagedAcme] = change.Records[0].Want
	self.awaitManagedPolicy(ctx, t, maildnsManagedAcme, "quarantine")
	change = userTeamDomainCall[model.MailDnsChange](t, ctx, self.world, http.MethodPost, "/network/dns/connect", self.root,
		&model.MailDnsConnectArgs{Domain: maildnsManagedAcme, Groups: []string{"managed"}})
	consent, err := host.OpenApply(ctx, change.ApplyUrl, host.Account(maildnsManagedAcme))
	if err != nil {
		t.Fatalf("the DNS host refuses %+v: %v", change, err)
	}
	if err := consent.Approve(ctx); err != nil {
		t.Fatal(err)
	}
	// The password Sam typed at his DNS host and the session it gave him, which nothing of URnetwork's may see.
	secrets := host.Secrets()
	if len(secrets) == 0 {
		t.Fatal("the DNS host took no sign-in")
	}
	for _, secret := range secrets {
		self.capture.AddSecret("a sign-in at the DNS host", []byte(secret))
	}
	self.elapse(ctx, t, self.settings.CacheLife)
	self.checkNow(ctx, t, self.phone)
	self.phone.wantCard(ctx, t, maildnsManagedAcme).want(t, "Manage for me", "managed", "quarantine", "", "CNAME ok", "manage.quarantine")
}

// Mail to Sam's address and to two burners, a reply from one, and what it is answered. Each subject and body holds a
// canary.
func (self *maildnsPrivate) exchangeMail(ctx context.Context, t testing.TB) {
	t.Helper()
	settings, shop := self.settings.Mail.Mail, self.world.dnssec.sender
	support := shop.Address("support")
	create := func(site string) (*sidecar.MailBurnerCreated, *WorldMailDns) {
		t.Helper()
		created, err := self.laptopMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
		if err != nil || created == nil || created.Info == nil || !created.Info.Granted {
			t.Fatalf("a burner for %s: %+v, %v", site, created, err)
		}
		awaitBurnerRecipient(ctx, t, self.laptopMail, created.Info, settings)
		return created, self.lookup(ctx, t, created.Address)
	}
	deliver := func(to string, route *WorldMailDns, messageId string) string {
		t.Helper()
		subject, body := self.capture.CanaryText("mail subject"), self.capture.CanaryText("mail body")
		message, err := shop.Message(ctx, worldSenderAligned, support, to, subject, messageId, body)
		if err != nil {
			t.Fatal(err)
		}
		deliverOfflineMailBeforeDataRetries(t, ctx, self.world, &WorldMailDelivery{Dns: route, From: support, To: []string{to}, Message: message}, settings)
		got, err := self.world.AwaitMailMessage(ctx, self.laptop, self.laptopMail, subject, nil, settings)
		if err != nil || strings.TrimSpace(got.Read.Text) != body {
			t.Fatalf("Sam's laptop reads another message than %s: %v", messageId, err)
		}
		self.closing.Screens().Showed(maildnsPrivateLaptop, "mail", got.Header("Subject")+"\n"+got.Read.Text)
		return subject
	}

	deliver(self.personal, self.lookup(ctx, t, self.personal), "letter@"+shop.Domain())
	var receivingRoute, replyingRoute *WorldMailDns
	self.receiving, receivingRoute = create("https://newsletter.example/")
	self.replying, replyingRoute = create("https://notebook-shop.example/account")
	deliver(self.receiving.Address, receivingRoute, "issue@"+shop.Domain())
	orderId := "order@" + shop.Domain()
	subject := deliver(self.replying.Address, replyingRoute, orderId)

	body := self.capture.CanaryText("reply body")
	sent, err := self.laptopMail.Reply(ctx, &sidecar.MailReplyArgs{
		From: self.replying.Address, To: []string{support}, Subject: "Re: " + subject, Text: body, InReplyTo: orderId,
	})
	if err != nil || sent == nil || len(sent.Recipients) != 1 {
		t.Fatalf("Sam's reply: %+v, %v", sent, err)
	}
	awaitBurnerSendResult(ctx, t, self.world, self.laptop, self.laptopMail, sent.SendId, shop.Domain(), settings)
	transactions := shop.Mx().Transactions()
	if len(transactions) != 1 {
		t.Fatalf("the shop took %d messages of Sam's one reply", len(transactions))
	}
	checkBurnerWireReply(ctx, t, self.world, transactions[0], self.replying.Address, support, self.personal, replyingRoute, "Re: "+subject, body, orderId)
	self.closing.Screens().Showed(maildnsPrivateLaptop, "the reply", body)
	deliver(self.replying.Address, replyingRoute, "answer@"+shop.Domain())
	checkBurnerDnsRecords(ctx, t, self.zone.Root, self.network, replyingRoute.Domain, true)
	checkBurnerDnsRecords(ctx, t, self.zone.Root, self.network, receivingRoute.Domain, false)
}

// Where the internet sends address's mail, once the laptop's key is in DNS.
func (self *maildnsPrivate) lookup(ctx context.Context, t testing.TB, address string) *WorldMailDns {
	t.Helper()
	_, domain, _ := strings.Cut(address, "@")
	route, err := self.world.AwaitMailDns(ctx, domain, [][]byte{self.spkiSha256}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return route
}

// Everything that watches mail records, over a day: receivers' reports on the network's own mail and on acme.example's,
// a TLS report, the check at each of its times, a person's Check now, and the monitor's signals.
func (self *maildnsPrivate) passDay(ctx context.Context, t testing.TB) {
	t.Helper()
	reports := func(domain string, records ...*sidecartest.SmtpFixtureDmarcRecord) {
		t.Helper()
		self.report(ctx, t, domain, []int{1}, len(self.reporters), func(int, int) []*sidecartest.SmtpFixtureDmarcRecord { return records })
	}
	unsigned := sidecartest.DmarcRecordOf(maildnsManagedAcme, "203.0.113.17", "news", 12, "fail")
	reports(maildnsManagedAcme, maildnsManagedSigned(maildnsManagedAcme, 40), unsigned)
	reports(self.domain(), maildnsManagedSigned(self.domain(), 3))
	tls, err := self.reporters[0].Tls(ctx, &sidecartest.TlsReportArgs{
		Recipient: self.reportAddress, ReportId: "maildns-tls", Begin: self.today.AddDate(0, 0, -1),
		Policies: []*sidecartest.SmtpFixtureTlsRptPolicy{{PolicyType: "tlsa", PolicyDomain: self.domain(), SuccessCount: 3, FailureCount: 1}},
	})
	if err == nil {
		err = self.reporters[0].Send(ctx, tls)
	}
	if err != nil {
		t.Fatalf("a receiver's TLS report: %v", err)
	}
	now := time.Now()
	for hour := range 4 {
		if hour != 0 {
			self.elapse(ctx, t, maildnsManagedDay/4)
		}
		self.checkNow(ctx, t, self.phone)
		if _, err := self.hosts.RunMonitor(ctx, now.Add(time.Duration(hour)*maildnsManagedDay/4)); err != nil {
			t.Fatalf("the monitor's checks of mail records: %v", err)
		}
	}
	self.nextCheck(ctx, t, maildnsManagedDay+self.settings.DailyJitter)
	own := self.phone.wantCard(ctx, t, self.domain())
	for i := range own.Records.Len() {
		if record := own.Records.Get(i); record.State != "ok" && record.State != "note" {
			t.Logf("Sam's phone shows %s %s as %s (%s)", record.Owner, record.Type, record.State, record.Reason)
		}
	}
	if own.Records.Len() == 0 || own.Checked == 0 {
		t.Fatalf("Sam's phone shows no checked records of his own: %s", own)
	}
	if count := self.alarmCount.Load(); count != 0 {
		t.Fatalf("Sam's zone watch raised %d alarms over records he asked for", count)
	}
}

// The labels no third party may learn.
func (self *maildnsPrivate) burnerLabels() []string {
	return []string{self.replying.Label, self.receiving.Label}
}

// The public resolvers were asked for the network's own mail names, by the zone watch, and for no burner's. The laptop
// asked the name servers themselves for the selector it signs with.
func (self *maildnsPrivate) checkResolvers(t testing.TB) {
	t.Helper()
	internet := self.hosts.Internet()
	apex := dns.CanonicalName(self.domain())
	// the network's mail host and the wildcard every burner's mail is routed by
	own := []string{apex, "*." + apex, "mx." + apex, "_25._tcp.mx." + apex}
	watched := map[string]bool{}
	for _, resolver := range []string{worldDnsDeviceResolver, worldDnsPublicResolver} {
		for _, query := range internet.Resolver(resolver).Queries() {
			if query.From != maildnsPrivateLaptop && query.From != maildnsPrivateWatch {
				continue
			}
			for _, label := range self.burnerLabels() {
				if strings.Contains(query.Name, label) {
					t.Errorf("%s asked the public resolver %q for a burner: %s %s", query.From, resolver, query.Name, query.Type)
				}
			}
			if query.From == maildnsPrivateLaptop && strings.Contains(query.Name, "._domainkey.") && dns.IsSubDomain(apex, query.Name) {
				t.Errorf("the laptop checked its selector at the public resolver %q: %s", resolver, query.Name)
			}
			if query.From == maildnsPrivateWatch {
				watched[query.Name] = true
				if !slices.Contains(own, query.Name) && !strings.HasSuffix(query.Name, "._domainkey."+apex) {
					t.Errorf("the zone watch asked %q for %s %s, which is none of the network's own mail names", resolver, query.Name, query.Type)
				}
			}
		}
	}
	for _, name := range own {
		if !watched[name] {
			t.Errorf("the zone watch never asked for %s: %v", name, watched)
		}
	}
	unasked := []string{}
	for _, relay := range []string{"ns1", "ns2"} {
		if !slices.ContainsFunc(internet.Relay(relay).Queries(), func(query sidecartest.FakeDnsQuery) bool {
			return query.From == maildnsPrivateLaptop && strings.Contains(query.Name, "._domainkey.")
		}) {
			unasked = append(unasked, relay)
		}
	}
	if len(unasked) != 0 {
		t.Errorf("the laptop never checked its selector at %v", unasked)
	}
}

// Every row of table for the network, as an operator reads it.
func (self *maildnsPrivate) rows(ctx context.Context, t testing.TB, table string) []map[string]any {
	t.Helper()
	rows := []map[string]any{}
	maildnsManagedTx(ctx, t, "read "+table, func(tx server.PgTx) {
		rows = rows[:0]
		result, err := tx.Query(ctx, `SELECT to_jsonb(held)::text FROM `+table+` held WHERE network_id = $1`, self.networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var text string
				server.Raise(result.Scan(&text))
				row := map[string]any{}
				server.Raise(json.Unmarshal([]byte(text), &row))
				rows = append(rows, row)
			}
		})
	})
	return rows
}

// What the check and the ramp keep: names the zones publish, and a sender's /24 with its counts and results.
func (self *maildnsPrivate) checkStores(ctx context.Context, t testing.TB) {
	t.Helper()
	domain := self.domain()
	checks := self.rows(ctx, t, "mail_dns_check")
	replyingSeen := false
	for _, row := range checks {
		text := fmt.Sprint(row["domain"], " ", row["owner"], " ", row["want"], " ", row["have"])
		if strings.Contains(text, self.receiving.Label) {
			t.Errorf("mail_dns_check holds a burner whose records are nowhere public: %v", row)
		}
		replyingSeen = replyingSeen || strings.Contains(text, self.replying.Label)
		owner, rrtype := dns.Fqdn(fmt.Sprint(row["owner"])), fmt.Sprint(row["rrtype"])
		if row["state"] != "ok" || !dns.IsSubDomain(dns.Fqdn(domain), owner) {
			continue
		}
		answer, err := self.world.DnsQuery(ctx, owner, dns.StringToType[rrtype], nil)
		if err != nil || !slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool { return dns.TypeToString[rr.Header().Rrtype] == rrtype }) {
			t.Errorf("mail_dns_check holds %s %s as ok, which the zone doesn't publish: %v, %v", owner, rrtype, answer, err)
		}
	}
	if len(checks) == 0 || !replyingSeen {
		t.Errorf("the check read %d rows, the replying burner's public copy among them: %t", len(checks), replyingSeen)
	}

	sources := self.rows(ctx, t, "smtp_dmarc_source")
	columns := []string{"day", "dkim_pass", "dmarc_pass", "domain", "message_count", "network_id", "override_reason", "reporter", "source_prefix", "spf_pass"}
	prefixes := map[string]bool{}
	for _, row := range sources {
		names := []string{}
		for name := range row {
			names = append(names, name)
		}
		slices.Sort(names)
		prefix, err := netip.ParsePrefix(fmt.Sprint(row["source_prefix"]))
		if !slices.Equal(names, columns) || row["domain"] != maildnsManagedAcme || err != nil || prefix.Bits() != 24 || prefix.Masked() != prefix {
			t.Errorf("smtp_dmarc_source holds more than a sender's /24 with its counts and results: %v", row)
		}
		prefixes[prefix.String()] = true
	}
	if len(prefixes) != 2 || !prefixes["192.0.2.0/24"] || !prefixes["203.0.113.0/24"] {
		t.Errorf("smtp_dmarc_source holds the senders %v", prefixes)
	}
}

// The DNS host was asked for acme.example's mail names, by the check, and took the template once, at Sam's own hand.
func (self *maildnsPrivate) checkDnsHost(t testing.TB) {
	t.Helper()
	host := self.hosts.Internet().Host(WorldDnsHostConnect)
	mailNames := []string{"", "_dmarc.", "mta-sts.", "_mta-sts.", "_smtp._tls.", "ur._domainkey.", "_acme-challenge.mta-sts."}
	serverNames := []string{}
	for _, server := range host.Servers() {
		serverNames = append(serverNames, dns.CanonicalName(server.Name))
	}
	asked := map[string]bool{}
	for _, query := range host.Queries() {
		prefix, ok := strings.CutSuffix(query.Name, maildnsManagedAcme+".")
		for _, label := range self.burnerLabels() {
			if strings.Contains(query.Name, label) {
				t.Errorf("the DNS host was asked for a burner: %s from %s", query.Name, query.From)
			}
		}
		if query.From != "urnetwork" || slices.Contains(serverNames, query.Name) {
			continue
		}
		asked[prefix] = true
		if !ok || !slices.Contains(mailNames, prefix) && !strings.HasSuffix(prefix, ".ur._domainkey.") && prefix != "_domainconnect." {
			t.Errorf("URnetwork asked the DNS host for %s %s, no mail name of acme's", query.Name, query.Type)
		}
	}
	for _, name := range []string{"", "_dmarc.", "ur._domainkey."} {
		if !asked[name] {
			t.Errorf("the check never asked the DNS host for %s%s: %v", name, maildnsManagedAcme, asked)
		}
	}
	if applies := host.Applies(); len(applies) != 1 || applies[0].Domain != maildnsManagedAcme || !slices.Equal(applies[0].Groups, []string{"managed"}) {
		t.Errorf("the DNS host applied %+v, not Manage for me's record alone", applies)
	}
	for _, request := range host.Requests() {
		for name, values := range request.Parameters {
			for _, value := range values {
				if slices.ContainsFunc(host.Secrets(), func(secret string) bool { return strings.Contains(value, secret) }) {
					t.Errorf("%s %s from %s carried a sign-in of Sam's in %s", request.Method, request.Path, request.From, name)
				}
			}
		}
	}
}

// The metadata list names what the case saw kept and asked (invariant I-18).
func (self *maildnsPrivate) checkMetadata(t testing.TB) {
	t.Helper()
	list, err := sidecartest.LoadMetadataList()
	if err != nil {
		t.Fatal(err)
	}
	for table, rowId := range map[string]string{"mail_dns_check": "dns-1", "smtp_dmarc_source": "smtp-5"} {
		rows := list.RowsNaming(sidecartest.MetadataFamily{Kind: sidecartest.MetadataFamilyTable, Name: table})
		if len(rows) != 1 || rows[0].Id != rowId {
			t.Errorf("the metadata list names %s in %d rows, not in %s alone", table, len(rows), rowId)
		}
	}
	if row := list.Row("ext-16"); row == nil || !row.Live() || !strings.Contains(row.Sees, "the signed template") {
		t.Errorf("the metadata list doesn't say what a custom domain's DNS host sees: %+v", row)
	}
}

// A compelled operator points the laptop's mail host at a key of its own, signed by the zone's key, and has the check
// call it right. The phone, which asks the operator, sees nothing wrong. The laptop's zone watch asks the public
// resolvers, and raises the alarm.
func (self *maildnsPrivate) checkForgery(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.closing.Surprises().Expect("the operator serves a forged TLSA record, and the zone watch says so at every pass", sidecartest.CaseSurpriseAlarm, "dns_alarm", 1, 1000); err != nil {
		t.Fatal(err)
	}
	owner := "_25._tcp.mx." + dns.Fqdn(self.domain())
	served, err := self.world.DnsQuery(ctx, owner, dns.TypeTLSA, nil)
	if err != nil {
		t.Fatal(err)
	}
	var forged *dns.TLSA
	var signature *dns.RRSIG
	for _, rr := range served.Answer {
		switch rr := rr.(type) {
		case *dns.TLSA:
			forged = dns.Copy(rr).(*dns.TLSA)
		case *dns.RRSIG:
			signature = dns.Copy(rr).(*dns.RRSIG)
		}
	}
	if forged == nil || signature == nil {
		t.Fatalf("the edge answers no signed TLSA to forge: %v", served)
	}
	forged.Certificate = hex.EncodeToString(slices.Repeat([]byte{0x5a}, len(self.spkiSha256)))
	if err := signature.Sign(self.world.credentials.dnsZsk, []dns.RR{forged}); err != nil {
		t.Fatal(err)
	}
	faults := []*sidecartest.FakeDnsFaultHandle{}
	for _, relay := range []string{"ns1", "ns2"} {
		faults = append(faults, self.hosts.Internet().Relay(relay).AddFault(sidecartest.FakeDnsFault{
			Kind: sidecartest.FakeDnsFaultForge, Name: owner, Type: dns.TypeTLSA, Records: []dns.RR{forged, signature},
		}))
	}
	maildnsManagedTx(ctx, t, "have the check call every record right", func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE mail_dns_check SET state = 'ok', reason = '', first_fail_time = NULL, fail_count = 0 WHERE network_id = $1
		`, self.networkId))
	})
	card := self.phone.wantCard(ctx, t, self.domain())
	for i := range card.Records.Len() {
		if record := card.Records.Get(i); record.State != "ok" {
			t.Fatalf("the operator's lie doesn't reach the phone: %s %s is %s", record.Owner, record.Type, record.State)
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.Mail.Mail.Timeout)
	defer cancel()
	for self.alarmCount.Load() == 0 {
		select {
		case <-waitCtx.Done():
			t.Fatalf("Sam's laptop never found the forged record, which ns1 and ns2 gave %d and %d times: %v",
				faults[0].ActedCount(), faults[1].ActedCount(), waitCtx.Err())
		case <-time.After(self.settings.WatchPassInterval):
		}
	}
	for _, fault := range faults {
		fault.Remove()
	}
}
