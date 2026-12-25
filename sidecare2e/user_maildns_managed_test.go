//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-19 to MAILDNS-23 (INTEGRATION.md, DESIGN section 15.9.1): a Team hands URnetwork its domain's DMARC policy,
// clean reports step it up, a failing source holds it, the Team takes it back, and a CNAME that goes without notice ends
// nothing by surprise. The apps write the words a person reads. These cases hold the state, the policy, the hold and the
// history those words are written from.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A Team hands over its DMARC once: at a host with Domain Connect by one consent, at another by copying one record. It
// is never without a policy, nor under a weaker one, on the way.
func TestE2eUserMaildns19(t *testing.T) {
	settings := defaultMaildnsManagedSettings()
	settings.People = []string{"ben", "cleo"}
	runMaildnsManaged(t, "MAILDNS-19", settings, func(ctx context.Context, t testing.TB, acme *maildnsManaged) {
		const ownPolicy = "v=DMARC1; p=quarantine; rua=mailto:" + maildnsManagedAcmeReports
		connectHost, plainHost := acme.hosts.Internet().Host(WorldDnsHostConnect), acme.hosts.Internet().Host(WorldDnsHostPlain)
		acme.addDomain(ctx, t, maildnsManagedAcme, WorldDnsHostConnect, ownPolicy)
		acme.addDomain(ctx, t, maildnsManagedLabs, WorldDnsHostPlain, "")
		// acme's own mail host takes the reports its record asks for
		if err := connectHost.AddRecord(maildnsManagedAcme, "@", "MX", "10 "+acme.world.dnssec.sender.settings.MxHost+"."); err != nil {
			t.Fatal(err)
		}

		// 1. The card before the choice: the Team's own record, managed by nobody, so each step waits for approval.
		acme.checkNow(ctx, t, acme.ana)
		before := acme.ana.wantCard(ctx, t, maildnsManagedAcme)
		before.want(t, "before the choice", "", "", "", "TXT wrong strict_alignment", "")
		if row := before.dmarc(); row.Have != ownPolicy {
			t.Fatalf("Ana's card shows another record than the Team's own: %s", before)
		}

		// 2. Manage for me. The managed record answers before the Team's host changes.
		stop := acme.watchPolicy(ctx, t, maildnsManagedAcme, "quarantine")
		change := acme.ana.mustChange(t, map[string]any{"domain": maildnsManagedAcme, "manage": true})
		record := change.Records[0]
		name := "_dmarc." + maildnsManagedAcme + "."
		if record.Owner != name || record.Type != "CNAME" || record.Have != ownPolicy ||
			!strings.Contains(record.Want, "._dmarc.") || !strings.HasSuffix(record.Want, "."+acme.world.dnssec.root) {
			t.Fatalf("Manage for me asks for %+v", record)
		}
		acme.domainOwners[maildnsManagedAcme] = record.Want
		managed := acme.awaitManagedPolicy(ctx, t, maildnsManagedAcme, "quarantine")
		if rua := strings.Split(maildnsManagedTags(managed)["rua"], ","); len(rua) != 2 || !slices.Contains(rua, "mailto:"+maildnsManagedAcmeReports) {
			t.Fatalf("the managed record drops the Team's own reports: %s", managed)
		}
		if found := acme.discover(ctx, t, maildnsManagedAcme); found.Record != ownPolicy {
			t.Fatalf("the Team's host changed before its consent: %+v", found)
		}
		screen := acme.host(ctx, t, acme.ana, maildnsManagedAcme, WorldDnsHostConnect)
		if !slices.Equal(screen.Removed, []string{name + " TXT " + ownPolicy}) || !slices.Equal(screen.Added, []string{name + " CNAME " + record.Want}) ||
			len(screen.Refused) != 0 || len(screen.Kept) != 0 {
			t.Fatalf("the DNS host's consent screen shows %+v, not the TXT replaced by the CNAME", screen)
		}
		if found := acme.discover(ctx, t, maildnsManagedAcme); found.Record != managed {
			t.Fatalf("after the consent a receiver finds %+v, not %q", found, managed)
		}
		acme.elapse(ctx, t, acme.settings.CacheLife)
		asked := acme.authorityQueryCount(record.Want)
		acme.checkNow(ctx, t, acme.ana)
		stop()
		card := acme.ana.wantCard(ctx, t, maildnsManagedAcme)
		card.want(t, "the check after the consent", "managed", "quarantine", "", "CNAME ok", "manage.quarantine")
		if age := time.Since(time.UnixMilli(card.Since)); age < 0 || time.Hour < age {
			t.Fatalf("Ana's card is managed since %s, not today: %s", time.UnixMilli(card.Since), card)
		}
		if after := acme.authorityQueryCount(record.Want); after <= asked {
			t.Fatalf("the check never read the managed record at the Team's name servers: %d questions before, %d after", asked, after)
		}
		if events := acme.ana.mailEvents(t); !slices.Contains(events, "manage.quarantine") || !slices.Contains(events, "connect.managed") {
			t.Fatalf("the admin events hold neither the choice nor its request: %v", events)
		}
		acme.outage(ctx, t, maildnsManagedAcme)

		// 3. The other host offers no Domain Connect: Ben copies the CNAME.
		change = acme.ben.mustChange(t, map[string]any{"domain": maildnsManagedLabs, "manage": true})
		if change.Records[0].Have != "" {
			t.Fatalf("a domain with no record starts from %+v", change.Records[0])
		}
		acme.domainOwners[maildnsManagedLabs] = change.Records[0].Want
		started := acme.awaitManagedPolicy(ctx, t, maildnsManagedLabs, "none")
		if rua := maildnsManagedTags(started)["rua"]; rua != "mailto:"+acme.reportAddress {
			t.Fatalf("the new policy reports to %q, not to the Team's address alone", rua)
		}
		if acme.host(ctx, t, acme.ben, maildnsManagedLabs, WorldDnsHostPlain) != nil {
			t.Fatal("a host with no Domain Connect showed a consent screen")
		}
		if records, err := plainHost.Records(maildnsManagedLabs); err != nil ||
			!slices.Contains(records, "_dmarc."+maildnsManagedLabs+". CNAME "+change.Records[0].Want) {
			t.Fatalf("Ben's host holds %v: %v", records, err)
		}
		acme.elapse(ctx, t, acme.settings.CacheLife)
		acme.checkNow(ctx, t, acme.ben)
		acme.ben.wantCard(ctx, t, maildnsManagedLabs).want(t, "Ben's Check now", "managed", "none", "", "CNAME ok", "manage.none")

		// 4. A receiver of a forged message follows the CNAME, puts the message in spam, and reports it to both addresses.
		acme.judgeForgery(ctx, t, managed)
		acme.checkNow(ctx, t, acme.ana)
		if kept := acme.reported(ctx, t, maildnsManagedAcme); kept != "1 days, 1 reporters, 1 messages" {
			t.Fatalf("the ramp's reports hold %s", kept)
		}
		acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, "the first report", "managed", "quarantine", "waiting_for_reports", "CNAME ok", "reports.quarantine")

		// Also: a Member sees the record and who can change it, and has no choice.
		seen := acme.cleo.wantCard(ctx, t, maildnsManagedAcme)
		seen.want(t, "a Member's card", "", "", "", "CNAME ok", "")
		if seen.Prompt == "fix" {
			t.Fatalf("a Member is offered a fix: %s", seen)
		}
		for _, request := range []map[string]any{
			{"domain": maildnsManagedAcme, "manage": false},
			{"domain": maildnsManagedAcme, "groups": []string{"managed"}},
		} {
			if refused := acme.cleo.change(t, request); refused.Ok || refused.Code != "role" || len(refused.Records) != 0 || refused.ApplyUrl != "" {
				t.Fatalf("a Member's %v is answered %+v", request, refused)
			}
		}
		if roles, want := acme.cleo.adminRoles(ctx, t), map[string]string{
			acme.ana.member.MemberId.String(): "owner", acme.ben.member.MemberId.String(): "admin",
		}; !maps.Equal(roles, want) {
			t.Fatalf("Cleo's device knows %v as who can change this, not %v", roles, want)
		}
		acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, "after the Member's try", "managed", "quarantine", "waiting_for_reports", "CNAME ok", "reports.quarantine")
	})
}

// Judges a message that claims acme.example from an address that isn't its own, as an outside mailbox provider, and
// sends that provider's aggregate to each address of the policy: the Team's token at the platform listener, and the
// Team's own mailbox at its MX.
func (self *maildnsManaged) judgeForgery(ctx context.Context, t testing.TB, managed string) {
	t.Helper()
	receiver := self.hosts.NewReceiver(sidecartest.DmarcRfc7489, nil)
	verdict, err := receiver.Judge(ctx, &sidecartest.DmarcMail{
		Source: netip.MustParseAddr("203.0.113.66"), Helo: "mail.forger.example", MailFrom: "bounce@forger.example",
		Message: worldMailMessageBytes("news@"+maildnsManagedAcme, "reader@receiver.example", "The spring offer", "forged-1@"+maildnsManagedAcme, "Not from acme."),
	})
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Pass || verdict.Disposition != "quarantine" || verdict.Discovery.PolicyDomain != maildnsManagedAcme || verdict.Discovery.Record != managed {
		t.Fatalf("a receiver judges the forgery %+v by %+v, not to quarantine by the managed record", verdict, verdict.Discovery)
	}
	addresses := []string{}
	for _, destination := range verdict.Discovery.Destinations {
		if !destination.Authorized {
			t.Fatalf("%s doesn't take the domain's reports", destination.Address)
		}
		addresses = append(addresses, destination.Address)
	}
	slices.Sort(addresses)
	if want := slices.Sorted(slices.Values([]string{self.reportAddress, maildnsManagedAcmeReports})); !slices.Equal(addresses, want) {
		t.Fatalf("a receiver reports to %v, not to %v", addresses, want)
	}

	feed := self.reporters[0]
	aggregate := func(recipient string) *sidecartest.MailReport {
		t.Helper()
		report, err := feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{
			Recipient: recipient, ReportId: "maildns-19-forgery", Begin: self.today.AddDate(0, 0, -1), Records: receiver.ReportRecords(recipient),
			Text: maildnsManagedReportText,
		})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if err := feed.Send(ctx, aggregate(self.reportAddress)); err != nil {
		t.Fatalf("the aggregate to the Team's token: %v", err)
	}
	self.reportCount++
	sender := self.world.dnssec.sender
	mta := self.hosts.NewMta(sender.Source(worldSenderAligned), nil)
	ids := mta.Submit(sender.Address("noreply-dmarc"), []string{maildnsManagedAcmeReports}, aggregate(maildnsManagedAcmeReports).Raw)
	mta.RunDue(ctx)
	if !slices.ContainsFunc(sender.Mx().Transactions(), func(transaction *sidecartest.MxTransaction) bool {
		return slices.Contains(transaction.Recipients, "<"+maildnsManagedAcmeReports+">")
	}) {
		t.Fatalf("the Team's own mailbox got no aggregate: %+v", mta.Mail(ids[0]))
	}
}

// How often anyone asked the Team's name servers for name.
func (self *maildnsManaged) authorityQueryCount(name string) int {
	count := 0
	for _, server := range []string{"ns1", "ns2"} {
		for _, query := range self.hosts.Internet().Relay(server).Queries() {
			if query.Name == dns.CanonicalName(name) {
				count++
			}
		}
	}
	return count
}

// The members who can change a domain, by their id and role, as the person's own device reads them from the network's
// signed configuration. A Member's app can read them nowhere else: the Team's list of people is its admins' alone.
func (self *maildnsManagedPerson) adminRoles(ctx context.Context, t testing.TB) map[string]string {
	t.Helper()
	client, err := self.phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := client.State()
	roles := map[string]string{}
	for _, memberId := range state.AdminMemberIds() {
		roles[memberId.String()] = strings.ToLower(strings.TrimPrefix(state.Member(memberId).GetRole().String(), "MEMBER_ROLE_"))
	}
	return roles
}

// With enough clean reports a policy steps up by itself after thirty days at a step, none to quarantine to reject, and
// stays where it is when the reports stop. Nobody is asked.
func TestE2eUserMaildns20(t *testing.T) {
	runMaildnsManaged(t, "MAILDNS-20", defaultMaildnsManagedSettings(), func(ctx context.Context, t testing.TB, acme *maildnsManaged) {
		acme.addDomain(ctx, t, maildnsManagedLabs, WorldDnsHostPlain, "")
		// Also: a domain that started at reject.
		acme.addDomain(ctx, t, maildnsManagedAcme, WorldDnsHostConnect, "v=DMARC1; p=reject; rua=mailto:"+maildnsManagedAcmeReports)
		started := acme.manage(ctx, t, acme.ana, maildnsManagedLabs, WorldDnsHostPlain, "none")
		strictest := acme.manage(ctx, t, acme.ana, maildnsManagedAcme, WorldDnsHostConnect, "reject")
		writeCount := acme.policyWriteCount(ctx, t)

		// the reports of both domains for the days that passed, every source aligned
		clean := func(reporterCount int) {
			t.Helper()
			days := acme.takeDays()
			for _, domain := range []string{maildnsManagedLabs, maildnsManagedAcme} {
				acme.report(ctx, t, domain, days, reporterCount, func(int, int) []*sidecartest.SmtpFixtureDmarcRecord {
					return []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(domain, 50)}
				})
			}
		}
		// What holds after a check: no policy written past writeCount, the domain that started at reject as
		// it was, with kept as its reports, and nobody asked.
		quiet := func(what string, hold string, kept string) {
			t.Helper()
			acme.wantUnasked(ctx, t, what)
			if now := acme.policyWriteCount(ctx, t); now != writeCount {
				t.Fatalf("%s: policies were written %d times, not %d", what, now, writeCount)
			}
			card := acme.ana.wantCard(ctx, t, maildnsManagedAcme)
			if card.Management != "managed" || card.Stage != "reject" || card.Hold != hold || card.dmarc().State != "ok" {
				t.Fatalf("%s: a domain that started at reject is %s", what, card)
			}
			if text := acme.managedPolicy(ctx, t, maildnsManagedAcme); text != strictest {
				t.Fatalf("%s: its record went from %q to %q", what, strictest, text)
			}
			if got := acme.reported(ctx, t, maildnsManagedAcme); got != kept {
				t.Fatalf("%s: its reports are %s, not %s", what, got, kept)
			}
		}
		// what a step is: one write of the managed record, dated today, which receivers follow
		stepped := func(what string, policy string) {
			t.Helper()
			acme.awaitManagedPolicy(ctx, t, maildnsManagedLabs, policy)
			writeCount++
			if found := acme.discover(ctx, t, maildnsManagedLabs); found.Policy != policy {
				t.Fatalf("%s: a receiver finds %+v", what, found)
			}
			card := acme.ana.wantCard(ctx, t, maildnsManagedLabs)
			card.want(t, what, "managed", policy, "", "CNAME ok", "step."+policy)
			if age := time.Since(time.UnixMilli(card.Since)); age < 0 || time.Hour < age {
				t.Fatalf("%s: the step is dated %s", what, time.UnixMilli(card.Since))
			}
		}
		// the next check reads the new record behind the CNAME at the name servers
		reread := func(what string, policy string) {
			t.Helper()
			asked := acme.authorityQueryCount(acme.domainOwners[maildnsManagedLabs])
			acme.nextCheck(ctx, t, maildnsManagedDay+acme.settings.DailyJitter)
			if after := acme.authorityQueryCount(acme.domainOwners[maildnsManagedLabs]); after <= asked {
				t.Fatalf("%s: the next check never read the new record at the name servers", what)
			}
			acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, what+", at the next check", "managed", policy, "", "CNAME ok", "step."+policy)
		}

		// 1. Ten days, two reporters.
		acme.takeDays()
		acme.elapse(ctx, t, 10*maildnsManagedDay)
		clean(2)
		acme.check(ctx, t)
		acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, "ten days in", "managed", "none", "waiting_for_reports", "CNAME ok", "reports.none")
		if text := acme.managedPolicy(ctx, t, maildnsManagedLabs); text != started {
			t.Fatalf("ten days in, the policy went from %q to %q", started, text)
		}
		quiet("ten days in", "waiting_for_reports", "10 days, 2 reporters, 1000 messages")
		acme.outage(ctx, t, maildnsManagedLabs)

		// 2. The reports are enough before the thirty days are over, and the step waits for its day.
		acme.elapseToAge(ctx, t, maildnsManagedLabs, 29)
		clean(3)
		acme.check(ctx, t)
		acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, "a day before the step", "managed", "none", "", "CNAME ok", "resume.none")
		quiet("a day before the step", "", "29 days, 3 reporters, 3850 messages")
		acme.elapseToAge(ctx, t, maildnsManagedLabs, 30)
		clean(3)
		acme.check(ctx, t)
		stepped("thirty days in", "quarantine")
		quiet("thirty days in", "", "30 days, 3 reporters, 4000 messages")
		reread("thirty days in", "quarantine")

		// 3. Thirty clean days later.
		acme.elapseToAge(ctx, t, maildnsManagedLabs, 29)
		clean(3)
		acme.check(ctx, t)
		acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, "a day before the next step", "managed", "quarantine", "", "CNAME ok", "step.quarantine")
		acme.elapseToAge(ctx, t, maildnsManagedLabs, 30)
		clean(3)
		acme.check(ctx, t)
		stepped("sixty days in", "reject")
		quiet("sixty days in", "", "30 days, 3 reporters, 4500 messages")
		reread("sixty days in", "reject")

		// 4. The reports stop.
		for _, days := range []int{20, 40} {
			acme.elapseToAge(ctx, t, maildnsManagedLabs, days)
			acme.check(ctx, t)
			what := fmt.Sprintf("%d days with no report", days)
			acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, what, "managed", "reject", "waiting_for_reports", "CNAME ok", "reports.reject")
			if found := acme.discover(ctx, t, maildnsManagedLabs); found.Policy != "reject" {
				t.Fatalf("%s: a receiver finds %+v", what, found)
			}
			quiet(what, "waiting_for_reports", map[int]string{20: "10 days, 3 reporters, 1500 messages", 40: "0 days, 0 reporters, 0 messages"}[days])
		}
		steps := slices.DeleteFunc(acme.ana.mailEvents(t), func(action string) bool { return !strings.HasPrefix(action, "step.") })
		if !slices.Equal(steps, []string{"step.quarantine", "step.reject"}) {
			t.Fatalf("the Team's admin events hold the steps %v", steps)
		}
	})
}

// A source that fails with real volume holds the policy where it is, before a step and after one. What a mailing list
// breaks, and what is too little to tell, hold nothing, and no input brings a policy below where its Team started.
func TestE2eUserMaildns21(t *testing.T) {
	runMaildnsManaged(t, "MAILDNS-21", defaultMaildnsManagedSettings(), func(ctx context.Context, t testing.TB, acme *maildnsManaged) {
		const (
			// Also: 8 failing messages in a month, and failures of 0.4%.
			fewDomain   = "acme-parts.example"
			smallDomain = "acme-news.example"
			newsletter  = "203.0.113.17"
			mailingList = "198.51.100.77"
			newSource   = "2001:db8:bad::25"
		)
		acme.addDomain(ctx, t, maildnsManagedAcme, WorldDnsHostConnect, "v=DMARC1; p=quarantine; rua=mailto:"+maildnsManagedAcmeReports)
		acme.addDomain(ctx, t, fewDomain, WorldDnsHostPlain, "")
		acme.addDomain(ctx, t, smallDomain, WorldDnsHostPlain, "")
		started := acme.manage(ctx, t, acme.ana, maildnsManagedAcme, WorldDnsHostConnect, "quarantine")
		acme.manage(ctx, t, acme.ana, fewDomain, WorldDnsHostPlain, "none")
		acme.manage(ctx, t, acme.ana, smallDomain, WorldDnsHostPlain, "none")
		grid := newMaildnsManagedGrid(ctx, t, acme)
		writeCount := acme.policyWriteCount(ctx, t)

		from := func(domain string, address string, count int, result string) *sidecartest.SmtpFixtureDmarcRecord {
			return sidecartest.DmarcRecordOf(domain, address, "news", count, result)
		}
		// a month of acme's mail: 6,750 signed messages, the newsletter's 210, which it signs or not, and 40 that a
		// mailing list changed, as their reporter says
		month := func(domain string, newsletterResult string) func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord {
			return func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord {
				records := []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(domain, 75)}
				if reporter == 0 && 5 <= day && day <= 25 {
					records = append(records, from(domain, newsletter, 10, newsletterResult))
				}
				if reporter == 1 && 6 <= day && day <= 10 {
					changed := from(domain, mailingList, 8, "fail")
					changed.OverrideReason = "mailing_list"
					records = append(records, changed)
				}
				return records
			}
		}
		held := func(what string, hold string, stage string) {
			t.Helper()
			acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, what, "managed", stage, hold, "CNAME ok", "unsigned."+stage)
			if events := acme.ana.mailEvents(t); !slices.Contains(events, "unsigned."+stage) {
				t.Fatalf("%s: the admin events hold no such hold: %v", what, events)
			}
			acme.wantUnasked(ctx, t, what)
		}

		// 1. The newsletter fails: 3% of a month's 7,000 messages.
		acme.elapseToAge(ctx, t, maildnsManagedAcme, 30)
		days := acme.takeDays()
		acme.report(ctx, t, maildnsManagedAcme, days, 3, month(maildnsManagedAcme, "fail"))
		acme.report(ctx, t, fewDomain, days, 3, func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord {
			records := []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(fewDomain, 10)}
			if reporter == 0 && 5 <= day && day <= 8 {
				records = append(records, from(fewDomain, newsletter, 2, "fail"))
			}
			return records
		})
		acme.report(ctx, t, smallDomain, days, 3, func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord {
			records := []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(smallDomain, 83)}
			if reporter == 0 && 5 <= day && day <= 14 {
				records = append(records, from(smallDomain, newsletter, 3, "fail"))
			}
			return records
		})
		if kept := acme.reported(ctx, t, maildnsManagedAcme); kept != "30 days, 3 reporters, 7000 messages" {
			t.Fatalf("the month's reports are %s", kept)
		}
		acme.check(ctx, t)
		held("the newsletter fails", "unsigned 210 203.0.113.0/24", "quarantine")
		// Also: neither few failures nor a small share holds a step
		for _, domain := range []string{fewDomain, smallDomain} {
			acme.awaitManagedPolicy(ctx, t, domain, "quarantine")
			acme.ana.wantCard(ctx, t, domain).want(t, "a month of small failures", "managed", "quarantine", "", "CNAME ok", "step.quarantine")
		}
		if now := acme.policyWriteCount(ctx, t); now != writeCount+2 || acme.managedPolicy(ctx, t, maildnsManagedAcme) != started {
			t.Fatalf("the hold wrote: %d policies, then %d, record %q to %q", writeCount, now, started, acme.managedPolicy(ctx, t, maildnsManagedAcme))
		}
		acme.outage(ctx, t, maildnsManagedAcme)

		// 2. The newsletter signs. Half a month on, the last month still holds the failures; after a whole one, the
		// mailing list's alone, and the policy steps.
		acme.elapse(ctx, t, 15*maildnsManagedDay)
		acme.report(ctx, t, maildnsManagedAcme, acme.takeDays(), 3, month(maildnsManagedAcme, "pass"))
		acme.check(ctx, t)
		held("half a month signed", "unsigned 110 203.0.113.0/24", "quarantine")
		acme.elapse(ctx, t, 15*maildnsManagedDay)
		acme.report(ctx, t, maildnsManagedAcme, acme.takeDays(), 3, month(maildnsManagedAcme, "pass"))
		acme.check(ctx, t)
		rejecting := acme.awaitManagedPolicy(ctx, t, maildnsManagedAcme, "reject")
		acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, "a clean month", "managed", "reject", "", "CNAME ok", "step.reject")

		// 3. A new source fails after the step.
		writeCount = acme.policyWriteCount(ctx, t)
		acme.elapse(ctx, t, 10*maildnsManagedDay)
		acme.report(ctx, t, maildnsManagedAcme, acme.takeDays(), 3, func(day int, reporter int) []*sidecartest.SmtpFixtureDmarcRecord {
			records := month(maildnsManagedAcme, "pass")(day, reporter)
			if reporter == 2 && day <= 10 {
				records = append(records, from(maildnsManagedAcme, newSource, 12, "fail"))
			}
			return records
		})
		acme.check(ctx, t)
		held("a new source fails", "unsigned 120 2001:db8:bad::/48", "reject")
		if now := acme.managedPolicy(ctx, t, maildnsManagedAcme); now != rejecting || acme.policyWriteCount(ctx, t) != writeCount {
			t.Fatalf("a failing source moved the policy from %q to %q", rejecting, now)
		}

		// 4. Every combination of what a Team started with, how long it has been there and what its reports say.
		grid.run(ctx, t)
		acme.wantUnasked(ctx, t, "at the end")
	})
}

// Fifteen domains at one check: what a Team may start with, crossed with what the ramp's reports may say. The product of
// every input's edges is a model test (TestMailDnsDmarcRampNeverWeakensAPolicy). These go through api, the check and the
// dns edge.
type maildnsManagedGrid struct {
	acme  *maildnsManaged
	cells []*maildnsManagedCell
}

// One domain of the grid, and the policy the dns edge answers for it.
type maildnsManagedCell struct {
	domain string
	own    string
	// where in maildnsManagedInputs the domain's reports begin
	start int
	// The last policy the dns edge answered, and whether a clean month has passed since the Team's own.
	policy  string
	stepped bool
}

// What a domain's reports say of its last 30 days.
type maildnsManagedInput struct {
	name          string
	dayCount      int
	reporterCount int
	// the signed messages of one report, and one other source's unsigned ones
	signedCount  int
	failingCount int
}

// What a domain's reports may show when URnetwork decides whether its policy may be raised.
func maildnsManagedInputs() []maildnsManagedInput {
	return []maildnsManagedInput{
		{name: "no reports"},
		{name: "too few days", dayCount: 13, reporterCount: 3, signedCount: 50},
		{name: "one reporter", dayCount: 30, reporterCount: 1, signedCount: 50},
		{name: "a failing source", dayCount: 30, reporterCount: 3, signedCount: 50, failingCount: 5},
		{name: "clean", dayCount: 30, reporterCount: 3, signedCount: 50},
	}
}

// Puts each cell's domain under Manage for me from its own policy.
func newMaildnsManagedGrid(ctx context.Context, t testing.TB, acme *maildnsManaged) *maildnsManagedGrid {
	t.Helper()
	self := &maildnsManagedGrid{acme: acme}
	host := acme.hosts.Internet().Host(WorldDnsHostPlain)
	for _, own := range []string{"v=DMARC1; p=quarantine", "v=DMARC1; p=quarantine; sp=reject", "v=DMARC1; p=reject; sp=quarantine"} {
		for start := range maildnsManagedInputs() {
			cell := &maildnsManagedCell{domain: fmt.Sprintf("cell-%d.example", len(self.cells)+1), own: own, start: start, policy: own}
			acme.addDomain(ctx, t, cell.domain, WorldDnsHostPlain, own)
			self.cells = append(self.cells, cell)
		}
	}
	acme.checkNow(ctx, t, acme.ana)
	for _, cell := range self.cells {
		record := acme.ana.mustChange(t, map[string]any{"domain": cell.domain, "manage": true}).Records[0]
		acme.domainOwners[cell.domain] = record.Want
		if err := host.RemoveRecord(cell.domain, record.Owner, "TXT"); err != nil {
			t.Fatal(err)
		}
		if err := host.AddRecord(cell.domain, record.Owner, record.Type, record.Want); err != nil {
			t.Fatal(err)
		}
	}
	for _, cell := range self.cells {
		self.read(ctx, t, cell, "the choice", maildnsManagedTags(cell.own)["p"])
	}
	acme.elapse(ctx, t, acme.settings.CacheLife)
	acme.checkNow(ctx, t, acme.ana)
	return self
}

// Reads cell's record at the dns edge once its p is policy, and holds that none of its tags fell, neither below what its
// Team started with nor below the last one read.
func (self *maildnsManagedGrid) read(ctx context.Context, t testing.TB, cell *maildnsManagedCell, what string, policy string) {
	t.Helper()
	answer, err := self.acme.world.AwaitDnsAnswer(ctx, self.acme.domainOwners[cell.domain], dns.TypeTXT, func(answer *dns.Msg) bool {
		return maildnsManagedTags(maildnsManagedTxt(answer))["p"] == policy
	}, nil)
	if err != nil {
		t.Fatalf("%s: %s from %q is not at %s: %v", what, cell.domain, cell.own, policy, err)
	}
	text := maildnsManagedTxt(answer)
	own, before, after := maildnsManagedTags(cell.own), maildnsManagedTags(cell.policy), maildnsManagedTags(text)
	for _, tag := range []string{"p", "sp", "np"} {
		level := maildnsManagedLevel(after[tag])
		if level < maildnsManagedLevel("quarantine") || level < maildnsManagedLevel(own[tag]) || level < maildnsManagedLevel(before[tag]) {
			t.Fatalf("%s: %s from %q: %s fell from %q to %q", what, cell.domain, cell.own, tag, cell.policy, text)
		}
	}
	cell.policy = text
}

// A month of reports for each cell, in place of those it had, as the intake keeps them.
func (self *maildnsManagedGrid) writeReports(ctx context.Context, t testing.TB, round int) {
	t.Helper()
	self.acme.keepReportDays(ctx, t)
	inputs := maildnsManagedInputs()
	maildnsManagedTx(ctx, t, "write the grid's reports", func(tx server.PgTx) {
		for _, cell := range self.cells {
			input := inputs[(cell.start+round)%len(inputs)]
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM smtp_dmarc_source WHERE network_id = $1 AND domain = $2`, self.acme.networkId, cell.domain))
			for _, source := range []struct {
				prefix string
				pass   bool
				count  int
			}{{prefix: "192.0.2.0/24", pass: true, count: input.signedCount}, {prefix: "203.0.113.0/24", count: input.failingCount}} {
				if source.count == 0 {
					continue
				}
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO smtp_dmarc_source (network_id, domain, day, reporter, source_prefix, dmarc_pass, dkim_pass, spf_pass, override_reason, message_count)
					SELECT $1, $2, $3::date - day, 'mailbox-' || reporter || '.example', $4::cidr, $5, $5, false, '', $6
					FROM generate_series(1, $7::int) day, generate_series(1, $8::int) reporter
				`, self.acme.networkId, cell.domain, self.acme.today, source.prefix, source.pass, source.count, input.dayCount, input.reporterCount))
			}
		}
	})
}

// Runs a month at a time, each cell's reports going through every input, so that every start meets each one before its
// step and after it. Only a clean month steps a policy.
func (self *maildnsManagedGrid) run(ctx context.Context, t testing.TB) {
	t.Helper()
	inputs := maildnsManagedInputs()
	for round := range len(inputs) + 1 {
		self.acme.elapse(ctx, t, 31*maildnsManagedDay)
		self.writeReports(ctx, t, round)
		self.acme.check(ctx, t)
		for _, cell := range self.cells {
			input := inputs[(cell.start+round)%len(inputs)]
			cell.stepped = cell.stepped || input.name == "clean"
			policy := maildnsManagedTags(cell.own)["p"]
			if cell.stepped {
				policy = "reject"
			}
			what := fmt.Sprintf("month %d, %s", round+1, input.name)
			self.read(ctx, t, cell, what, policy)
			if card := self.acme.ana.wantCard(ctx, t, cell.domain); card.Management != "managed" || card.Stage != policy {
				t.Fatalf("%s: from %q: %s", what, cell.own, card)
			}
		}
	}
	for _, cell := range self.cells {
		if tagValues := maildnsManagedTags(cell.policy); tagValues["p"] != "reject" || tagValues["sp"] != "reject" || tagValues["np"] != "reject" {
			t.Fatalf("%s from %q ends its clean months at %q", cell.domain, cell.own, cell.policy)
		}
	}
}

// A Team that takes its policy back keeps the step the ramp reached: the managed record answers, frozen, until the
// Team's own record is at its host, and a day longer. After that nothing here touches what the Team writes.
func TestE2eUserMaildns22(t *testing.T) {
	runMaildnsManaged(t, "MAILDNS-22", defaultMaildnsManagedSettings(), func(ctx context.Context, t testing.TB, acme *maildnsManaged) {
		const ownPolicy = "v=DMARC1; p=reject; rua=mailto:" + maildnsManagedAcmeReports
		hostNames := map[string]string{maildnsManagedAcme: WorldDnsHostConnect, maildnsManagedLabs: WorldDnsHostPlain}
		managed := map[string]string{}
		for domain, host := range hostNames {
			acme.addDomain(ctx, t, domain, host, ownPolicy)
		}
		for domain, host := range hostNames {
			managed[domain] = acme.manage(ctx, t, acme.ana, domain, host, "reject")
		}
		writeCount := acme.policyWriteCount(ctx, t)
		// replaces domain's CNAME with text at its host, as a person does: one record out, the other in
		replace := func(domain string, text string) {
			t.Helper()
			at, name := acme.hosts.Internet().Host(hostNames[domain]), "_dmarc."+domain+"."
			if err := at.RemoveRecord(domain, name, "CNAME"); err != nil {
				t.Fatal(err)
			}
			if err := at.AddRecord(domain, name, "TXT", text); err != nil {
				t.Fatal(err)
			}
		}
		// the record at domain's own host, and whether nothing but the Team's own hand wrote there since
		hosted := func(domain string, text string) {
			t.Helper()
			records, err := acme.hosts.Internet().Host(hostNames[domain]).Records(domain)
			if err != nil || !slices.Contains(records, "_dmarc."+domain+". TXT "+text) {
				t.Fatalf("%s's host holds %v, not the Team's %q: %v", domain, records, text, err)
			}
		}

		// 1. Stop managing.
		stop := acme.watchPolicy(ctx, t, maildnsManagedAcme, "reject")
		wants := map[string]string{}
		for domain := range hostNames {
			record := acme.ana.mustChange(t, map[string]any{"domain": domain, "manage": false}).Records[0]
			tagValues := maildnsManagedTags(record.Want)
			if record.Owner != "_dmarc."+domain+"." || record.Type != "TXT" || record.Have != acme.domainOwners[domain] || tagValues["v"] != "DMARC1" ||
				tagValues["p"] != "reject" || tagValues["sp"] != "reject" || tagValues["adkim"] != "s" || tagValues["rua"] != "mailto:"+maildnsManagedAcmeReports {
				t.Fatalf("Stop managing gives the Team %+v to host", record)
			}
			wants[domain] = record.Want
			acme.ana.wantCard(ctx, t, domain).want(t, "Stop managing", "leaving", "reject", "", "TXT propagating waiting_for_dns", "leave.reject")
		}
		stop()
		// a receiver may find no answer while the dns edge is down, so nobody watches then
		acme.outage(ctx, t, maildnsManagedAcme)

		// 2. Two days, with nothing done at the host.
		stop = acme.watchPolicy(ctx, t, maildnsManagedAcme, "reject")
		for day := range 2 {
			acme.elapse(ctx, t, maildnsManagedDay)
			// the CNAME still names the managed record, so the receivers go on reporting to it
			acme.report(ctx, t, maildnsManagedAcme, []int{1}, 2, func(int, int) []*sidecartest.SmtpFixtureDmarcRecord {
				return []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(maildnsManagedAcme, 50)}
			})
			acme.check(ctx, t)
			for domain := range hostNames {
				if text := acme.managedPolicy(ctx, t, domain); text != managed[domain] {
					t.Fatalf("%d days after Stop managing, %s's managed record went from %q to %q", day+1, domain, managed[domain], text)
				}
				if card := acme.ana.wantCard(ctx, t, domain); card.Management != "leaving" || card.Stage != "reject" || card.newest() != "leave.reject" {
					t.Fatalf("%d days after Stop managing: %s", day+1, card)
				}
			}
		}
		if now := acme.policyWriteCount(ctx, t); now != writeCount {
			t.Fatalf("leaving wrote a policy: %d, then %d", writeCount, now)
		}
		stop()

		// 3. Ana hosts the record, and a day later the managed one goes. Also: on the other domain she writes p=none.
		const weaker = "v=DMARC1; p=none; adkim=s"
		replace(maildnsManagedAcme, wants[maildnsManagedAcme])
		replace(maildnsManagedLabs, weaker)
		stop = acme.watchPolicy(ctx, t, maildnsManagedAcme, "reject")
		acme.elapse(ctx, t, acme.settings.CacheLife)
		acme.checkNow(ctx, t, acme.ana)
		acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, "Ana's own record", "leaving", "reject", "cache", "TXT ok", "leave.reject")
		weakened := acme.ana.wantCard(ctx, t, maildnsManagedLabs)
		weakened.want(t, "Ana's weaker record", "leaving", "reject", "cache", "TXT wrong dmarc_weakened", "leave.reject")
		if weakened.dmarc().Have != weaker {
			t.Fatalf("the check reads another record than Ana's: %s", weakened)
		}
		acme.elapse(ctx, t, 23*time.Hour)
		acme.checkNow(ctx, t, acme.ana)
		for domain := range hostNames {
			if text := acme.managedPolicy(ctx, t, domain); text != managed[domain] {
				t.Fatalf("within the day for caches, %s's managed record went from %q to %q", domain, managed[domain], text)
			}
		}
		acme.elapse(ctx, t, time.Hour)
		acme.checkNow(ctx, t, acme.ana)
		for domain := range hostNames {
			acme.awaitManagedPolicy(ctx, t, domain, "")
		}
		acme.ana.wantCard(ctx, t, maildnsManagedAcme).want(t, "a day later", "", "", "", "TXT ok", "stop.reject")
		acme.ana.wantCard(ctx, t, maildnsManagedLabs).want(t, "a day later", "", "", "", "TXT wrong dmarc_weakened", "stop.reject")

		// From here on the policies are the Team's own.
		writeCount = acme.policyWriteCount(ctx, t)
		for range 3 {
			acme.elapse(ctx, t, 15*maildnsManagedDay)
			acme.check(ctx, t)
			hosted(maildnsManagedAcme, wants[maildnsManagedAcme])
			hosted(maildnsManagedLabs, weaker)
			for domain := range hostNames {
				if text := acme.managedPolicy(ctx, t, domain); text != "" {
					t.Fatalf("%s's managed record came back as %q", domain, text)
				}
			}
		}
		stop()
		if now := acme.policyWriteCount(ctx, t); now != writeCount {
			t.Fatalf("after leaving, the policies written went from %d to %d", writeCount, now)
		}
		if found := acme.discover(ctx, t, maildnsManagedLabs); found.Policy != "none" {
			t.Fatalf("Ana's own p=none reads %+v", found)
		}
		if count := len(acme.hosts.Internet().Host(WorldDnsHostConnect).Applies()); count != 1 {
			t.Fatalf("the Team's DNS host applied %d templates, not Manage for me's alone", count)
		}
	})
}

// A managed CNAME that goes without Stop managing: one failed check changes nothing, two an hour apart bring the choice
// back, the CNAME put back resumes the ramp, another service's ends it, and ninety days without one take the managed
// record away, as they do for a domain that left the Team.
func TestE2eUserMaildns23(t *testing.T) {
	settings := defaultMaildnsManagedSettings()
	settings.People = []string{"ben"}
	runMaildnsManaged(t, "MAILDNS-23", settings, func(ctx context.Context, t testing.TB, acme *maildnsManaged) {
		// Also: a domain that leaves the Team altogether
		const shopDomain = "acme-shop.example"
		connectHost, plainHost := acme.hosts.Internet().Host(WorldDnsHostConnect), acme.hosts.Internet().Host(WorldDnsHostPlain)
		acme.addDomain(ctx, t, maildnsManagedAcme, WorldDnsHostConnect, "v=DMARC1; p=quarantine; rua=mailto:"+maildnsManagedAcmeReports)
		acme.addDomain(ctx, t, maildnsManagedLabs, WorldDnsHostPlain, "")
		acme.addDomain(ctx, t, shopDomain, WorldDnsHostPlain, "v=DMARC1; p=reject")
		managed := map[string]string{
			maildnsManagedAcme: acme.manage(ctx, t, acme.ben, maildnsManagedAcme, WorldDnsHostConnect, "quarantine"),
			maildnsManagedLabs: acme.manage(ctx, t, acme.ben, maildnsManagedLabs, WorldDnsHostPlain, "none"),
			shopDomain:         acme.manage(ctx, t, acme.ben, shopDomain, WorldDnsHostPlain, "reject"),
		}
		writeCount := acme.policyWriteCount(ctx, t)
		unchanged := func(what string, domain string) {
			t.Helper()
			if text := acme.managedPolicy(ctx, t, domain); text != managed[domain] {
				t.Fatalf("%s: %s's managed record went from %q to %q", what, domain, managed[domain], text)
			}
			if now := acme.policyWriteCount(ctx, t); now != writeCount {
				t.Fatalf("%s: the policies written went from %d to %d", what, writeCount, now)
			}
		}
		// The checks after a change at domain's host: while a resolver may still hold the old record, once it can't, and an
		// hour after that. Only the third says anything.
		fails := func(what string, domain string, stage string) {
			t.Helper()
			before := acme.ben.wantCard(ctx, t, domain)
			for _, wait := range []time.Duration{0, acme.settings.CacheLife, time.Hour + acme.settings.RetryJitter} {
				card := acme.ben.wantCard(ctx, t, domain)
				if card.Management != "managed" || card.Stage != stage || card.Hold != before.Hold || !slices.Equal(card.actions(), before.actions()) {
					t.Fatalf("%s, before the check %s on: from %s to %s", what, wait, before, card)
				}
				if slices.ContainsFunc(acme.ben.fixes(ctx, t), func(fix string) bool { return strings.HasPrefix(fix, "_dmarc."+domain+". ") }) {
					t.Fatalf("%s, before the check %s on: Ben is asked to fix it already", what, wait)
				}
				acme.elapse(ctx, t, wait)
				acme.checkNow(ctx, t, acme.ben)
				unchanged(what, domain)
			}
		}
		acmeName, labsName := "_dmarc."+maildnsManagedAcme+".", "_dmarc."+maildnsManagedLabs+"."

		// 1. Someone deletes the CNAME.
		if err := connectHost.RemoveRecord(maildnsManagedAcme, acmeName, "CNAME"); err != nil {
			t.Fatal(err)
		}
		fails("the CNAME is gone", maildnsManagedAcme, "quarantine")
		gone := acme.ben.wantCard(ctx, t, maildnsManagedAcme)
		gone.want(t, "after two failures an hour apart", "managed", "quarantine", "removed", "CNAME missing no_record", "removed.quarantine")
		if gone.Prompt != "fix" || !slices.ContainsFunc(acme.ben.fixes(ctx, t), func(fix string) bool { return strings.HasPrefix(fix, acmeName+" CNAME") }) {
			t.Fatalf("Ben isn't asked about the record that is gone: %s", gone)
		}
		acme.outage(ctx, t, maildnsManagedAcme)

		// 2. Within the week Ben puts it back, and the ramp goes on from its step.
		acme.elapse(ctx, t, 5*maildnsManagedDay)
		acme.check(ctx, t)
		unchanged("five days without the CNAME", maildnsManagedAcme)
		if err := connectHost.AddRecord(maildnsManagedAcme, acmeName, "CNAME", acme.domainOwners[maildnsManagedAcme]); err != nil {
			t.Fatal(err)
		}
		acme.elapse(ctx, t, acme.settings.CacheLife)
		acme.checkNow(ctx, t, acme.ben)
		back := acme.ben.wantCard(ctx, t, maildnsManagedAcme)
		back.want(t, "the CNAME is back", "managed", "quarantine", "", "CNAME ok", "resume.quarantine")
		if actions := back.actions(); !slices.Equal(actions, []string{"resume.quarantine", "removed.quarantine", "manage.quarantine"}) {
			t.Fatalf("the history came back as %v", actions)
		}
		unchanged("the CNAME is back", maildnsManagedAcme)
		acme.takeDays()
		acme.elapseToAge(ctx, t, maildnsManagedAcme, 30)
		acme.report(ctx, t, maildnsManagedAcme, acme.takeDays(), 2, func(int, int) []*sidecartest.SmtpFixtureDmarcRecord {
			return []*sidecartest.SmtpFixtureDmarcRecord{maildnsManagedSigned(maildnsManagedAcme, 50)}
		})
		acme.check(ctx, t)
		managed[maildnsManagedAcme] = acme.awaitManagedPolicy(ctx, t, maildnsManagedAcme, "reject")
		writeCount++
		acme.ben.wantCard(ctx, t, maildnsManagedAcme).want(t, "thirty days from the choice", "managed", "reject", "", "CNAME ok", "step.reject")

		// 3. Someone points the other domain at another DMARC service.
		const service = "dmarc-watch.example"
		if err := acme.hosts.Internet().AddDomain(service, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}); err != nil {
			t.Fatal(err)
		}
		if err := plainHost.AddRecord(service, "acme-labs."+service+".", "TXT", "v=DMARC1; p=none; rua=mailto:in@"+service); err != nil {
			t.Fatal(err)
		}
		if err := plainHost.ReplaceRecord(maildnsManagedLabs, labsName, "CNAME", "acme-labs."+service+"."); err != nil {
			t.Fatal(err)
		}
		fails("another service's CNAME", maildnsManagedLabs, "none")
		if card := acme.ben.wantCard(ctx, t, maildnsManagedLabs); card.Management != "leaving" || card.Stage != "none" || card.Hold != "cache" || card.newest() != "changed.none" {
			t.Fatalf("another service's CNAME didn't end Manage for me: %s", card)
		}
		acme.elapse(ctx, t, 23*time.Hour)
		acme.checkNow(ctx, t, acme.ben)
		unchanged("within the day for caches", maildnsManagedLabs)
		acme.elapse(ctx, t, time.Hour)
		acme.checkNow(ctx, t, acme.ben)
		acme.awaitManagedPolicy(ctx, t, maildnsManagedLabs, "")
		writeCount++
		if card := acme.ben.wantCard(ctx, t, maildnsManagedLabs); card.Management != "" || card.Stage != "" || card.newest() != "stop.none" {
			t.Fatalf("a day later: %s", card)
		}

		// 4. The first CNAME goes again, for good. Also: the shop leaves the Team, its CNAME still at its host.
		if err := connectHost.RemoveRecord(maildnsManagedAcme, acmeName, "CNAME"); err != nil {
			t.Fatal(err)
		}
		fails("the CNAME is gone again", maildnsManagedAcme, "reject")
		acme.ben.wantCard(ctx, t, maildnsManagedAcme).want(t, "gone again", "managed", "reject", "removed", "CNAME missing no_record", "removed.reject")
		acme.ana.removeDomain(t, shopDomain)
		writeCount = acme.policyWriteCount(ctx, t)
		acme.elapse(ctx, t, 45*maildnsManagedDay)
		acme.check(ctx, t)
		for _, domain := range []string{maildnsManagedAcme, shopDomain} {
			unchanged("45 days on", domain)
		}
		left := acme.ben.wantCard(ctx, t, shopDomain)
		if row := left.dmarc(); left.Departed == 0 || left.Management != "" || row == nil || row.Type != "CNAME" ||
			row.Want != acme.domainOwners[shopDomain] || row.Reason != "remove_delegation" {
			t.Fatalf("Ben's list doesn't name the CNAME to remove: %s", left)
		}

		// Another network verifies the shop: from then on nothing of acme's answers for it, or lists it.
		rival, err := acme.world.NewPerson(ctx, "rival")
		if err != nil {
			t.Fatal(err)
		}
		acme.verifyElsewhere(ctx, t, rival, shopDomain, plainHost)
		managed[shopDomain] = acme.awaitManagedPolicy(ctx, t, shopDomain, "")
		writeCount++
		acme.elapse(ctx, t, 40*maildnsManagedDay)
		acme.check(ctx, t)
		for _, domain := range []string{maildnsManagedAcme, shopDomain} {
			unchanged("85 days on", domain)
		}
		if card := acme.ben.card(ctx, t, shopDomain); card != nil {
			t.Fatalf("acme still lists a domain verified to another network: %s", card)
		}
		acme.elapse(ctx, t, 6*maildnsManagedDay)
		acme.check(ctx, t)
		acme.awaitManagedPolicy(ctx, t, maildnsManagedAcme, "")
		// The line of the end belongs to the Team's own TXT record, which the check after it is the first to read.
		acme.checkNow(ctx, t, acme.ben)
		if card := acme.ben.wantCard(ctx, t, maildnsManagedAcme); card.Management != "" || card.newest() != "stop.reject" {
			t.Fatalf("ninety days on: %s, and the Team's admin events say %v", card, acme.ana.mailEvents(t))
		}
	})
}

// The person takes domain off the Team.
func (self *maildnsManagedPerson) removeDomain(t testing.TB, domain string) {
	t.Helper()
	reply, err := self.phone.app.Team().RemoveDomain(fmt.Sprintf(`{"domain":%q}`, domain))
	if err != nil {
		t.Fatal(err)
	}
	answer := struct {
		Ok      bool `json:"ok"`
		Removed bool `json:"removed"`
	}{}
	if err := json.Unmarshal([]byte(reply), &answer); err != nil || !answer.Ok || !answer.Removed {
		t.Fatalf("%s removes %s: %s (%v)", self.name, domain, reply, err)
	}
}

// person proves domain, which is at host already, for a network of their own.
func (self *maildnsManaged) verifyElsewhere(ctx context.Context, t testing.TB, person *WorldPerson, domain string, host *sidecartest.FakeDnsHost) {
	t.Helper()
	args := &model.NetworkDomainArgs{Domain: domain}
	added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.world, http.MethodPost, "/network/domain-add", person.PersonalRoot, args)
	if added.Error != nil || added.Domain == nil {
		t.Fatalf("%s adds %s: %+v", person.Name, domain, added)
	}
	if err := host.AddRecord(domain, dns.Fqdn(added.Domain.TxtName), "TXT", added.Domain.TxtValue); err != nil {
		t.Fatal(err)
	}
	verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, self.world, http.MethodPost, "/network/domain-verify", person.PersonalRoot, args)
	if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified {
		t.Fatalf("%s verifies %s: %+v", person.Name, domain, verified)
	}
}
