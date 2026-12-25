//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-16 (INTEGRATION.md section 7.17): a Team domain that is removed, or that the daily recheck drops, leaves safe
// answers at the names its DNS host still delegates to URnetwork: no DKIM selector, and for a day an MTA-STS policy at
// mode none under a new id, so that a mail server which kept the old policy finds the domain's new MX. The check goes
// on looking for 90 days, and lists the records to remove to the Team's admins until each is gone.

package sidecare2e

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const userMaildnsDay = 24 * time.Hour

// acme-labs.example, delegated by hand and in use: its selector is answered, its policy is served, and two mail servers
// outside hold that policy.
type userMaildnsLeaving struct {
	*userMaildnsWorld
	// closes Ana's app and the world
	end      func()
	host     *sidecartest.FakeDnsHost
	acme     *userMaildnsTeam
	ana      *userMaildnsApp
	receiver *userMaildnsReceiver
	// the records at the DNS host that lead to URnetwork, as "<type> <owner>"
	names    []string
	selector string
	// the TXT record that announced the policy
	announced []string
	// one sends to the domain on the day it leaves, the other not until the day after, each by its own clock
	sameDay, dayLater *userMaildnsMta
}

// One mail server outside and the clock it sends by.
type userMaildnsMta struct {
	*sidecartest.RetryingMta
	clock *sidecartest.FakeClock
}

// Sends one message to the domain and returns how it stands after the first try.
func (self *userMaildnsMta) try(ctx context.Context, t testing.TB, subject string) *sidecartest.RetryingMtaMail {
	t.Helper()
	const from, to = "news@sender.example", "hello@" + userMaildnsLabsDomain
	ids := self.Submit(from, []string{to}, worldMailMessageBytes(from, to, subject, strings.ReplaceAll(subject, " ", "-")+"@sender.example", "hello"))
	if len(ids) != 1 {
		t.Fatalf("the mail server took %d messages", len(ids))
	}
	self.RunDue(ctx)
	return self.Mail(ids[0])
}

// Acme with its domain in use: the DNS host has every record, the policy is enforced, and two mail servers have read
// it. The caller ends it.
func newUserMaildnsLeaving(t testing.TB, closing *caseClose) (leaving *userMaildnsLeaving, ctx context.Context) {
	t.Helper()
	settings := defaultUserMaildnsSettings()
	settings.Blocks = []string{WorldBlockTlsedge, WorldBlockMxedge}
	settings.Certificates, settings.Sender = true, true
	world := newUserMaildnsWorld(t, closing, settings)
	closes := []func(){world.Close}
	end := func() {
		for index := len(closes) - 1; 0 <= index; index-- {
			closes[index]()
		}
	}
	opened := false
	defer func() {
		if !opened {
			end()
		}
	}()
	ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
	closes = append(closes, cancel)
	self := &userMaildnsLeaving{
		userMaildnsWorld: world, host: world.connectHost(),
		names: append(userMaildnsDelegated(userMaildnsLabsDomain), "MX "+userMaildnsLabsDomain),
	}
	self.acme = world.addTeam(ctx, t, "acme", nil, nil)
	self.acme.keepNote(ctx, t, closing, "Ana's laptop")
	self.acme.addDomain(ctx, t, userMaildnsLabsDomain, WorldDnsHostConnect)
	self.acme.addSite(ctx, t, userMaildnsLabsDomain, self.host)
	self.ana = self.acme.openApp(ctx, t, self.acme.team.Owner.Root, self.acme.laptop, nil)
	closes = append(closes, self.ana.close)
	self.receiver = self.acme.addReceiver(ctx, t, "acme-mx")

	// Ana copies each record the app lists to the DNS host by hand
	listed := self.ana.checkNow(ctx, t, userMaildnsLabsDomain)
	for _, name := range self.names {
		record := listed.records[name]
		if record == nil || record.Want == "" {
			t.Fatalf("the app lists no value to copy for %s:\n%s", name, listed)
		}
		for _, value := range strings.Split(record.Want, "\n") {
			if err := self.host.AddRecord(userMaildnsLabsDomain, record.Owner, record.Type, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	world.flush()
	self.ana.servePolicyHost(ctx, t, self.receiver, userMaildnsLabsDomain)
	self.selector, _ = self.acme.publishSelector(ctx, t, userMaildnsLabsDomain)
	world.flush()
	world.awaitPolicy(ctx, t, userMaildnsLabsDomain, func(policy string, err error) bool {
		return err == nil && slices.Contains(userMaildnsPolicyLines(policy), "mode: enforce")
	})
	inUse := self.ana.checkNowAfter(ctx, t, settings.CacheLife, userMaildnsLabsDomain)
	for _, name := range self.names {
		if state := inUse.state(name); state != "ok" {
			t.Errorf("in use, the app shows %s as %q", name, state)
		}
	}
	if self.announced = self.policyId(ctx, t); len(self.announced) != 1 {
		t.Fatalf("the domain's policy is announced by %q", self.announced)
	}
	if values := self.selectorKeys(ctx, t); len(values) != 1 {
		t.Fatalf("in use, the domain's selector answers %q", values)
	}

	open := func(source string) *userMaildnsMta {
		t.Helper()
		mta := &userMaildnsMta{clock: sidecartest.NewFakeClock(time.Now())}
		mta.RetryingMta = world.hosts.NewMta(netip.MustParseAddrPort(source), func(settings *sidecartest.RetryingMtaSettings) { settings.Clock = mta.clock })
		mail := mta.try(ctx, t, "Before the move")
		fetches := mta.PolicyFetches()
		if len(fetches) != 1 || fetches[0].Err != nil || fetches[0].Policy.Mode != "enforce" || !fetches[0].Policy.MatchesMx("mx."+self.acme.apex) {
			t.Fatalf("the mail server read the policy as %+v", fetches)
		}
		if len(mail.Attempts) == 0 || mail.Attempts[0].MxHost != "mx."+self.acme.apex || mail.Attempts[0].PolicyMode != "enforce" {
			t.Fatalf("the mail server tried %+v", mail.Attempts)
		}
		return mta
	}
	self.sameDay, self.dayLater = open("198.51.100.27:40027"), open("198.51.100.28:40028")
	if t.Failed() {
		t.Fatalf("before the domain leaves:\n%s\n%s", inUse, strings.Join(world.recordLines(t, self.host, userMaildnsLabsDomain), "\n"))
	}
	self.end, opened = end, true
	return self, ctx
}

// The MTA-STS records served for the domain, which hold its policy's id.
func (self *userMaildnsLeaving) policyId(ctx context.Context, t testing.TB) []string {
	t.Helper()
	values, _ := self.resolve(ctx, t, "_mta-sts."+userMaildnsLabsDomain, dns.TypeTXT)
	return values
}

// The DKIM keys served under the network's selector.
func (self *userMaildnsLeaving) selectorKeys(ctx context.Context, t testing.TB) []string {
	t.Helper()
	values, _ := self.resolve(ctx, t, self.selector+".ur._domainkey."+userMaildnsLabsDomain, dns.TypeTXT)
	return values
}

// The rows the check keeps of the domain, of any network's.
func (self *userMaildnsLeaving) rowCount(ctx context.Context, t testing.TB) (count int) {
	t.Helper()
	if err := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM mail_dns_check WHERE domain = $1) + (SELECT count(*) FROM mail_dns_observation WHERE domain = $1)
			`, userMaildnsLabsDomain).Scan(&count))
		})
	}); err != nil {
		t.Fatalf("count the check's rows: %v", err)
	}
	return count
}

// 1. The domain has just left. Its delegated names answer no selector and a policy at mode none under a new id, and
// the app lists the records to remove.
func (self *userMaildnsLeaving) left(ctx context.Context, t testing.TB) {
	t.Helper()
	self.flush()
	policy := self.awaitPolicy(ctx, t, userMaildnsLabsDomain, func(policy string, err error) bool {
		return err == nil && slices.Contains(userMaildnsPolicyLines(policy), "mode: none")
	})
	if lines := userMaildnsPolicyLines(policy); !slices.Equal(lines, []string{"version: STSv1", "mode: none", "max_age: 86400"}) {
		t.Errorf("the domain that left has the policy %q", lines)
	}
	// the edges learn of the change from the zone's next version
	if _, err := self.AwaitDnsAnswer(ctx, "_mta-sts."+self.acme.apex, dns.TypeTXT, func(answer *dns.Msg) bool {
		return slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
			txt, ok := rr.(*dns.TXT)
			return ok && !slices.Contains(self.announced, strings.Join(txt.Txt, ""))
		})
	}, nil); err != nil {
		t.Errorf("the policy's id never changed from %q: %v", self.announced, err)
	}
	if _, err := self.AwaitDnsAnswer(ctx, self.selector+".ur._domainkey."+userMaildnsLabsDomain, dns.TypeTXT, func(answer *dns.Msg) bool {
		return !slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeTXT })
	}, nil); err != nil {
		t.Errorf("URnetwork's name servers still answer the domain's selector: %v", err)
	}
	self.flush()
	if values := self.selectorKeys(ctx, t); len(values) != 0 {
		t.Errorf("the domain that left still has a DKIM key at %s: %q", self.selector, values)
	}
	if values := self.policyId(ctx, t); len(values) != 1 || slices.Equal(values, self.announced) {
		t.Errorf("the domain that left announces its policy as %q, before by %q", values, self.announced)
	}
	view := self.ana.view(ctx, t, userMaildnsLabsDomain)
	self.toRemove(ctx, t, view, self.names)
}

// The app lists exactly names of the domain as records to remove, with the value to look for and nothing of what stands
// there, and asks for no fix. Each value leads to acme's own names.
func (self *userMaildnsLeaving) toRemove(ctx context.Context, t testing.TB, view *userMaildnsView, names []string) {
	t.Helper()
	if len(names) == 0 {
		if view.SidecarMailDomain != nil {
			t.Errorf("with every record gone the app still lists\n%s", view)
		}
		return
	}
	if view.SidecarMailDomain == nil || view.Departed == 0 || view.Prompt != "hidden" || len(view.records) != len(names) {
		t.Errorf("of the domain that left the app lists\n%s\nnot %v", view, names)
		return
	}
	for _, name := range names {
		record := view.records[name]
		if record == nil || record.Reason != "remove_delegation" || record.Want == "" || record.Have != "" {
			t.Errorf("the app lists %s to remove as %+v", name, record)
		}
	}
	for _, fix := range view.fixes {
		if strings.Contains(fix, userMaildnsLabsDomain) {
			t.Errorf("the app offers to fix a domain that left: %s", fix)
		}
	}
	acmeLabel := "." + self.acme.apex
	for _, name := range names {
		if recordType, owner, _ := strings.Cut(name, " "); recordType == "CNAME" && owner != "_acme-challenge.mta-sts."+userMaildnsLabsDomain {
			if values, _ := self.resolve(ctx, t, owner, dns.TypeCNAME); len(values) != 1 || !strings.HasSuffix(strings.TrimSuffix(values[0], "."), acmeLabel) {
				t.Errorf("%s leads to %q, not to acme's own names", owner, values)
			}
		}
	}
}

// 2. The customer points the domain's MX at its new mail host. The server that sends on the same day reads mode none.
// A day on the policy host stops, and the other, whose kept policy has run out, finds no policy: both deliver.
func (self *userMaildnsLeaving) moveMail(ctx context.Context, t testing.TB) {
	t.Helper()
	const newMx = "mx.sender.example"
	if err := self.host.ReplaceRecord(userMaildnsLabsDomain, "@", "MX", "10 "+newMx+"."); err != nil {
		t.Fatal(err)
	}
	self.flush()
	delivers := func(mta *userMaildnsMta, subject, mode string) {
		t.Helper()
		mail := mta.try(ctx, t, subject)
		last := mail.Attempts[len(mail.Attempts)-1]
		if mail.State != sidecartest.RetryingMtaDelivered || last.MxHost != newMx || last.PolicyMode != mode {
			t.Errorf("%s: the message is %s after %+v", subject, mail.State, mail.Attempts)
		}
		taken := 0
		for _, transaction := range self.dnssec.sender.Mx().Transactions() {
			if strings.Contains(string(transaction.Message), "Subject: "+subject+"\r\n") {
				taken++
			}
		}
		if taken != 1 {
			t.Errorf("%s: the domain's new mail host took it %d times", subject, taken)
		}
	}
	delivers(self.sameDay, "On the day", "none")

	self.acme.age(ctx, t, userMaildnsDay)
	self.acme.runCheck(ctx, t)
	self.awaitPolicy(ctx, t, userMaildnsLabsDomain, func(_ string, err error) bool { return err != nil && ctx.Err() == nil })
	self.dayLater.clock.Advance(userMaildnsDay + time.Minute)
	delivers(self.dayLater, "The day after", "")
	fetches := self.dayLater.PolicyFetches()
	if len(fetches) != 2 || fetches[1].Err == nil {
		t.Errorf("the day after the mail server read the policy as %+v", fetches)
	}
}

// See the file's comment.
func TestE2eUserMaildns16(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-16", defaultPebbleCaseCloseSettings("MAILDNS-16"))
	run := newSafeQualification(t, "MAILDNS-16", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		leaving, ctx := newUserMaildnsLeaving(t, closing)
		defer leaving.end()
		acme, ana, host := leaving.acme, leaving.ana, leaving.host
		const domain = userMaildnsLabsDomain

		ana.removeDomain(t, domain)
		leaving.left(ctx, t)
		listed := ana.view(ctx, t, domain)
		closing.Screens().Showed("Ana's phone", "mail records", listed.String())
		closing.Screens().Says("Ana's phone", "mail records", domain, "remove_delegation")
		run.pass(t, leaving.World, 0)

		leaving.moveMail(ctx, t)
		run.pass(t, leaving.World, 1)

		// 3. The MX record leads elsewhere now, which the check has seen. Ana removes two more, and the rest stay listed for
		// as long as the check looks: until the last moment of the 90 days, after which no row of it is left.
		rest := slices.DeleteFunc(slices.Clone(leaving.names), func(name string) bool { return strings.HasPrefix(name, "MX ") })
		leaving.toRemove(ctx, t, ana.checkNowAfter(ctx, t, leaving.settings.CacheLife, domain), rest)
		for _, name := range []string{"CNAME _smtp._tls." + domain, "CNAME _acme-challenge.mta-sts." + domain} {
			recordType, owner, _ := strings.Cut(name, " ")
			if err := host.RemoveRecord(domain, owner+".", recordType); err != nil {
				t.Fatal(err)
			}
			rest = slices.DeleteFunc(rest, func(each string) bool { return each == name })
		}
		leaving.toRemove(ctx, t, ana.checkNowAfter(ctx, t, userMaildnsDay, domain), rest)
		departed := time.UnixMilli(ana.view(ctx, t, domain).Departed).UTC()
		ends := departed.AddDate(0, 0, leaving.checkSettings().DepartureDays)
		leaving.toRemove(ctx, t, ana.checkNowAfter(ctx, t, time.Until(ends)-time.Hour, domain), rest)
		if count := leaving.rowCount(ctx, t); count == 0 {
			t.Error("the check forgot the domain before its 90 days were over")
		}
		leaving.toRemove(ctx, t, ana.checkNowAfter(ctx, t, 2*time.Hour, domain), nil)
		if count := leaving.rowCount(ctx, t); count != 0 {
			t.Errorf("after the 90 days the check keeps %d rows of the domain", count)
		}
		asked := len(host.Queries())
		ana.checkNowAfter(ctx, t, userMaildnsDay, domain)
		for _, query := range host.Queries()[asked:] {
			if name := strings.TrimSuffix(query.Name, "."); strings.HasSuffix(name, domain) {
				t.Errorf("after the 90 days the check still asks for %s", name)
			}
		}
		run.pass(t, leaving.World, 2)

		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(), "acme's receiver": leaving.receiver.device.Sidecar().Identity().SidecarId,
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
			"repo_create(secret) by acme's receiver",
		).drew(sidecar.QuotaMeterMx, sidecar.QuotaMeterTls))
		closing.finish(ctx, t)
		run.report(t)
	})
}

// Nobody removes the domain: its ownership record goes from the DNS host, and after the seventh day of failed daily
// checks (section 7.6) the domain is dropped. The same answers follow, and the list shrinks to nothing as the records go.
func TestE2eUserMaildns16Dropped(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-16", defaultPebbleCaseCloseSettings("MAILDNS-16"))
	run := newSafeQualification(t, "MAILDNS-16", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		leaving, ctx := newUserMaildnsLeaving(t, closing)
		defer leaving.end()
		acme, ana, host := leaving.acme, leaving.ana, leaving.host
		const domain = userMaildnsLabsDomain

		if err := host.RemoveRecord(domain, model.NetworkDomainChallengeName(domain)+".", "TXT"); err != nil {
			t.Fatal(err)
		}
		settings := model.DefaultNetworkDomainSettings()
		for day := range int(settings.DropAfter/settings.RecheckInterval) + 1 {
			if held := model.GetNetworkDomain(ctx, acme.team.NetworkId, domain); held == nil || held.VerifyTime == nil {
				t.Fatalf("the domain was dropped after %d failed days", day)
			}
			if view := ana.view(ctx, t, domain); view.SidecarMailDomain == nil || view.Departed != 0 {
				t.Fatalf("after %d failed days the app shows the domain as\n%s", day, view)
			}
			acme.age(ctx, t, settings.RecheckInterval)
			if result := model.RecheckNetworkDomains(ctx, server.NowUtc(), nil, settings); result.CheckedCount != 1 || result.FailedCount != 1 {
				t.Fatalf("day %d's recheck of the domains found %+v", day+1, result)
			}
		}
		if held := model.GetNetworkDomain(ctx, acme.team.NetworkId, domain); held != nil {
			t.Fatalf("after seven failed days the Team still holds the domain: %+v", held)
		}
		leaving.left(ctx, t)
		listed := ana.view(ctx, t, domain)
		closing.Screens().Showed("Ana's phone", "mail records", listed.String())
		closing.Screens().Says("Ana's phone", "mail records", domain, "remove_delegation")
		run.pass(t, leaving.World, 0)

		leaving.moveMail(ctx, t)
		run.pass(t, leaving.World, 1)

		for _, name := range leaving.names {
			if recordType, owner, _ := strings.Cut(name, " "); recordType != "MX" {
				if err := host.RemoveRecord(domain, owner+".", recordType); err != nil {
					t.Fatal(err)
				}
			}
		}
		leaving.toRemove(ctx, t, ana.checkNowAfter(ctx, t, userMaildnsDay, domain), nil)
		run.pass(t, leaving.World, 2)

		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(), "acme's receiver": leaving.receiver.device.Sidecar().Identity().SidecarId,
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
			"repo_create(secret) by acme's receiver",
		).drew(sidecar.QuotaMeterMx, sidecar.QuotaMeterTls))
		closing.finish(ctx, t)
		run.report(t)
	})
}
