//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-14 (INTEGRATION.md section 7.17): the Team's own DMARC policy stays the Team's. URnetwork proposes the same
// record with adkim=s added and never offers its template over it. A domain with no policy gets p=none with reports, and
// after thirty days in which every source of its mail passed, Ana's app suggests the next step, which nothing takes
// until she approves and publishes it. A policy someone makes weaker is told to the admins, and nothing writes it back.
//
// The suggestions wait in production for the day from which every report is known to be whole, which an operator's
// release sets (sidecar.MailGuidedSettings.CoverageSince): Ana's app here is the store's under such a release.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

const (
	userMaildns14Policy   = "v=DMARC1; p=quarantine; rua=mailto:dmarc@acme.example; ruf=mailto:f@acme.example"
	userMaildns14Stricter = "v=DMARC1; p=reject; sp=quarantine; np=reject; adkim=r; aspf=s; fo=1; rua=mailto:dmarc@acme.example,mailto:reports@analyst.example; ruf=mailto:f@acme.example"
	userMaildns14Weaker   = "v=DMARC1; p=none; adkim=s; rua=mailto:dmarc@acme.example; ruf=mailto:f@acme.example"
	// The days a step takes, and one more so that the first of them is whole.
	userMaildns14Days = 31
	// How many reports the mailbox provider sends at once.
	userMaildns14Senders = 6
)

// Opens the app a release whose operator knows its reports to be whole since coverage would ship.
func userMaildnsGuidedApp(coverage time.Time) func(testing.TB, *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithMailSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, nil, func() (*sidecar.MailSettings, error) {
			settings := sidecar.DefaultMailSettings()
			settings.Guided.CoverageSince = coverage
			return settings, nil
		})
		if err != nil {
			t.Fatalf("open the SDK app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// acme with two domains at the DNS host: acme.example, whose DMARC policy is its own, and acme-labs.example, which has
// none. Ana's app is one that suggests steps.
type userMaildnsPolicies struct {
	*userMaildnsWorld
	host *sidecartest.FakeDnsHost
	acme *userMaildnsTeam
	ana  *userMaildnsApp
	// the selector the laptop signs acme-labs.example's mail under
	selector string
	// where the policies URnetwork writes send their reports
	token string
}

const (
	userMaildnsOwnPolicyName  = "TXT _dmarc." + userMaildnsDomain
	userMaildnsLabsPolicyName = "TXT _dmarc." + userMaildnsLabsDomain
)

// Acme with two domains at one DNS host, one of which already has a policy of its own.
func newUserMaildnsPolicies(ctx context.Context, t testing.TB, closing *caseClose, world *userMaildnsWorld) *userMaildnsPolicies {
	t.Helper()
	// the Team's document names tag:mail, which its admin@ inbox takes its mail through
	acme := world.addTeam(ctx, t, "acme", func(settings *WorldTeamSettings) { settings.Tags = []string{"mail"} }, nil)
	self := &userMaildnsPolicies{userMaildnsWorld: world, host: world.connectHost(), acme: acme}
	self.acme.keepNote(ctx, t, closing, "Ana's laptop")
	for _, domain := range []string{userMaildnsDomain, userMaildnsLabsDomain} {
		self.acme.addDomain(ctx, t, domain, WorldDnsHostConnect)
	}
	if err := self.host.AddRecord(userMaildnsDomain, "_dmarc", "TXT", userMaildns14Policy); err != nil {
		t.Fatal(err)
	}
	self.selector, _ = self.acme.publishSelector(ctx, t, userMaildnsLabsDomain)
	var err error
	if self.token, err = worldNetworkReportToken(ctx, self.acme.team.NetworkId, world.HostsSettings().DnsRoot); err != nil {
		t.Fatal(err)
	}
	self.ana = self.acme.openApp(ctx, t, self.acme.team.Owner.Root, self.acme.laptop, userMaildnsGuidedApp(time.Now().AddDate(0, 0, -4*userMaildns14Days)))
	return self
}

// Ana sets groups of domain up from the app: she approves what the DNS host shows her, and this answers what that was.
func (self *userMaildnsPolicies) apply(ctx context.Context, t testing.TB, domain string, groups ...string) *sidecartest.FakeDnsHostConsentScreen {
	t.Helper()
	change := self.ana.connect(t, domain, groups...)
	if change.ApplyUrl == "" {
		t.Fatalf("the app opens nothing at the DNS host for %v of %s: %+v", groups, domain, change)
	}
	consent, err := self.host.OpenApply(ctx, change.ApplyUrl, self.host.Account(domain))
	if err != nil {
		t.Fatalf("the DNS host refused %v of %s: %v", groups, domain, err)
	}
	if err := consent.Approve(ctx); err != nil {
		t.Fatal(err)
	}
	return consent.Screen
}

// The DMARC records served for domain.
func (self *userMaildnsPolicies) policyAt(ctx context.Context, t testing.TB, domain string) []string {
	t.Helper()
	values, _ := self.resolve(ctx, t, "_dmarc."+domain, dns.TypeTXT)
	return values
}

// 2. acme-labs.example has no policy, so the template writes one that changes no mail's fate and asks for reports, among
// the rest of the setup. Answers that policy.
func (self *userMaildnsPolicies) setUpLabs(ctx context.Context, t testing.TB) string {
	t.Helper()
	const labs = userMaildnsLabsDomain
	screen := self.apply(ctx, t, labs, "delegate", "mx", "dmarc")
	first := "v=DMARC1; p=none; adkim=s; rua=mailto:" + self.token + "@" + userMaildnsReportHost
	if !slices.ContainsFunc(screen.Added, func(record string) bool {
		return strings.HasPrefix(record, "_dmarc."+labs+". TXT ") && strings.Contains(record, first)
	}) || len(screen.Removed)+len(screen.Refused) != 0 {
		t.Fatalf("the consent screen adds %v", screen.Added)
	}
	self.flush()
	set := self.ana.checkNowAfter(ctx, t, self.settings.CacheLife, labs)
	if state := set.state(userMaildnsLabsPolicyName); state != "note monitor_policy" || set.Prompt != "hidden" || set.records[userMaildnsLabsPolicyName].Have != first {
		t.Fatalf("with the template applied the app shows acme-labs.example as\n%s", set)
	}
	return first
}

// What Ana's app answers when she asks for the next step of acme-labs.example's policy, which a check of the last ten
// minutes has read. It presses no Check now itself: that press passes a minute for the Team's rows (checkNow), and a
// report is sealed to the time it arrived, so one whose arrival moved afterwards opens to nobody.
func (self *userMaildnsPolicies) nextStep(t testing.TB) *userMaildnsChange {
	t.Helper()
	return self.ana.change(t, map[string]any{"domain": userMaildnsLabsDomain, "guided_policy": "preview"})
}

// See the file's comment.
func TestE2eUserMaildns14(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-14", nil)
	run := newSafeQualification(t, "MAILDNS-14", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.CaseTimeout = 4*time.Minute + 30*time.Second
		settings.Blocks = []string{WorldBlockMxedge}
		settings.Sender = true
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		policies := newUserMaildnsPolicies(ctx, t, closing, world)
		defer policies.ana.close()
		host, acme, ana := policies.host, policies.acme, policies.ana
		const own, labs = userMaildnsDomain, userMaildnsLabsDomain

		// 1. acme.example has its own policy, without strict DKIM alignment. The proposal is that record with adkim=s added
		// and nothing else, to copy: the template's DMARC group is not offered for it, and its other groups leave it alone.
		before := ana.checkNow(ctx, t, own)
		if record := before.records[userMaildnsOwnPolicyName]; before.state(userMaildnsOwnPolicyName) != "wrong strict_alignment" || record.Have != userMaildns14Policy ||
			record.Want != userMaildns14Policy+"; adkim=s" {
			t.Fatalf("the app's proposal for acme's own policy:\n%s", before)
		}
		closing.Screens().Showed("Ana's phone", "mail records", before.String())
		closing.Screens().Says("Ana's phone", "mail records", userMaildns14Policy+"; adkim=s")
		for _, groups := range [][]string{{"dmarc"}, {"delegate", "mx", "dmarc"}} {
			if refused := ana.change(t, map[string]any{"domain": own, "groups": groups}); refused.Ok || refused.ApplyUrl != "" || len(refused.Records) != 0 {
				t.Errorf("over acme's own policy the app offers %v: %+v", groups, refused)
			}
		}
		screen := policies.apply(ctx, t, own, "delegate", "mx")
		for _, record := range slices.Concat(screen.Added, screen.Removed, screen.Refused) {
			if strings.HasPrefix(record, "_dmarc.") {
				t.Errorf("the template's other groups touch acme's own policy: %s", record)
			}
		}
		if values := policies.policyAt(ctx, t, own); !slices.Equal(values, []string{userMaildns14Policy}) {
			t.Errorf("after the template acme's policy is %q", values)
		}
		// A stricter policy with more in it keeps its place, every tag and every destination.
		if err := host.ReplaceRecord(own, "_dmarc", "TXT", userMaildns14Stricter); err != nil {
			t.Fatal(err)
		}
		strict := strings.Replace(userMaildns14Stricter, "adkim=r", "adkim=s", 1)
		// from the first check that sees it on, while caches may still hold the last one, the proposal is of the new policy
		if view := ana.checkNowAfter(ctx, t, settings.CacheLife, own); view.state(userMaildnsOwnPolicyName) != "propagating waiting_for_dns" || view.records[userMaildnsOwnPolicyName].Want != strict {
			t.Errorf("as the app first sees %q it proposes:\n%s", userMaildns14Stricter, view)
		}
		if view := ana.checkNowAfter(ctx, t, settings.CacheLife, own); view.state(userMaildnsOwnPolicyName) != "wrong strict_alignment" || view.records[userMaildnsOwnPolicyName].Want != strict {
			t.Errorf("the app proposes for %q:\n%s", userMaildns14Stricter, view)
		}
		if err := host.ReplaceRecord(own, "_dmarc", "TXT", strict); err != nil {
			t.Fatal(err)
		}
		if view := ana.settled(ctx, t, own); view.state(userMaildnsOwnPolicyName) != "ok" {
			t.Errorf("with the proposal published acme's policy reads\n%s", view)
		}

		policy := policies.setUpLabs(ctx, t)
		if both := ana.view(ctx, t, own); both.state(userMaildnsOwnPolicyName) != "ok" {
			t.Errorf("once acme-labs.example is set up acme.example's own policy reads\n%s", both)
		}
		run.pass(t, world.World, 0)
		// No step is suggested on the first day, nor thirty days on while no report has come.
		ana.checkNow(ctx, t, userMaildnsLabsDomain)
		if early := policies.nextStep(t); early.Ok || early.Next != "" || early.Record != "" {
			t.Errorf("on its first day the app suggests a step: %+v", early)
		}
		acme.age(ctx, t, userMaildns14Days*24*time.Hour)
		ana.checkNow(ctx, t, userMaildnsLabsDomain)
		if without := policies.nextStep(t); without.Ok || without.Next != "" || without.Record != "" {
			t.Errorf("without the reports of thirty days the app suggests %+v", without)
		}
		run.pass(t, world.World, 1)

		// 3. Someone at acme sets acme.example's policy back. The admins are told that it got weaker and when, and neither
		// the check, a press of Fix nor the template writes it back.
		if err := host.ReplaceRecord(own, "_dmarc", "TXT", userMaildns14Weaker); err != nil {
			t.Fatal(err)
		}
		edits := len(host.Edits())
		faults := userMaildnsCount(ana.adminActions(t), "mail.records.fault")
		changed := time.Now()
		ana.settled(ctx, t, own)
		told := ana.after(ctx, t, world.comesAfter(world.checkSettings().FirstRetry), own)
		if state := told.state(userMaildnsOwnPolicyName); state != "wrong dmarc_weakened" || told.Prompt != "fix" {
			t.Errorf("a weaker policy reads\n%s", told)
		}
		since := false
		for index := range told.History.Len() {
			entry := told.History.Get(index)
			since = since || entry.Action == "check.dmarc_weakened" && strings.TrimSuffix(entry.Owner, ".") == "_dmarc."+own &&
				changed.Add(-2*time.Hour).UnixMilli() < entry.Time && entry.Time <= time.Now().UnixMilli()
		}
		if !since {
			t.Error("the app has no day on which the policy got weaker")
		}
		if count := userMaildnsCount(ana.adminActions(t), "mail.records.fault"); count != faults+1 {
			t.Errorf("a weaker policy told the admins %d times", count-faults)
		}
		// what Fix shows of it is a record for Ana to copy: the policy she had, with every destination she has now
		restored := "_dmarc." + own + ". TXT  " + userMaildns14Weaker + " → " + strings.Replace(userMaildns14Weaker, "p=none", "p=reject", 1) + "; sp=quarantine; np=reject"
		for _, fix := range ana.pressFix(ctx, t) {
			if strings.Contains(fix, "_dmarc."+own) && fix != restored {
				t.Errorf("over the weaker policy Fix shows %q, not %q", fix, restored)
			}
		}
		if refused := ana.change(t, map[string]any{"domain": own, "groups": []string{"dmarc"}}); refused.Ok {
			t.Errorf("over the weaker policy the app offers the template: %+v", refused)
		}
		ana.checkNow(ctx, t, own)
		if values := policies.policyAt(ctx, t, own); !slices.Equal(values, []string{userMaildns14Weaker}) || len(host.Edits()) != edits {
			t.Errorf("the weaker policy was changed to %q", values)
		}

		// Also: beside the steps she approves, Ana may hand a policy to URnetwork, by a record that is hers to publish.
		managed := ana.change(t, map[string]any{"domain": labs, "manage": true})
		if !managed.Ok || !slices.Equal(managed.names(), []string{"CNAME _dmarc." + labs}) || len(host.Edits()) != edits {
			t.Errorf("the app's Manage for me answers %+v", managed)
		}
		if values := policies.policyAt(ctx, t, labs); !slices.Equal(values, []string{policy}) {
			t.Errorf("Manage for me changed the policy at the DNS host to %q", values)
		}
		run.pass(t, world.World, 2)

		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(),
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop",
		))
		closing.finish(ctx, t)
		run.report(t)
	})
}

// 2. Thirty days of reports in which every source passes, twice: Ana's app suggests the next policy, and nothing changes
// until she approves and publishes it.
func TestE2eUserMaildns14Guided(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-14", nil)
	run := newSafeQualification(t, "MAILDNS-14", "hosted", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.CaseTimeout = 4*time.Minute + 30*time.Second
		settings.Blocks = []string{WorldBlockMxedge, WorldBlockMxedgePlatform}
		settings.Sender = true
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		policies := newUserMaildnsPolicies(ctx, t, closing, world)
		defer policies.ana.close()
		host, acme, ana := policies.host, policies.acme, policies.ana
		const labs = userMaildnsLabsDomain

		feed := openWorldMailReports(t, world.World, defaultMailReportSealSettings())
		inboxId := acme.openAdminInbox(ctx, t)
		ana.awaitAdminInbox(ctx, t, acme, inboxId)
		// the app offers to set up a domain that a check has just read
		if view := ana.checkNow(ctx, t, labs); view.state(userMaildnsLabsPolicyName) != "missing no_record" {
			t.Fatalf("before the setup the app shows acme-labs.example as\n%s", view)
		}
		policy := policies.setUpLabs(ctx, t)
		for _, step := range []struct{ current, next string }{{"none", "quarantine"}, {"quarantine", "reject"}} {
			// Thirty days pass, and until the reports of each are in there is nothing to suggest.
			acme.age(ctx, t, userMaildns14Days*24*time.Hour)
			ana.checkNow(ctx, t, userMaildnsLabsDomain)
			if without := policies.nextStep(t); without.Ok || without.Next != "" {
				t.Errorf("without the reports of thirty days the app suggests %+v", without)
			}
			world.sendReports(ctx, t, feed, policies.token+"@"+userMaildnsReportHost, labs, step.current, policies.selector+".ur")
			edits := len(host.Edits())
			suggested := policies.nextStep(t)
			if !suggested.Ok || suggested.Domain != labs || suggested.Current != step.current || suggested.Next != step.next || suggested.Challenge == "" || suggested.Record != "" {
				t.Fatalf("after thirty days at p=%s with every source aligned the app suggests %+v", step.current, suggested)
			}
			if refused := ana.change(t, map[string]any{"domain": labs, "guided_policy": "copy", "challenge": strings.Repeat("0", len(suggested.Challenge)), "accepted": true}); refused.Ok || refused.Record != "" {
				t.Errorf("a step nobody approved gives its record: %+v", refused)
			}
			if values := policies.policyAt(ctx, t, labs); !slices.Equal(values, []string{policy}) || len(host.Edits()) != edits {
				t.Fatalf("before Ana approves a step the policy is %q", values)
			}
			// the refused try took the review with it, so Ana reads it again and approves that one
			suggested = policies.nextStep(t)
			approved := ana.change(t, map[string]any{"domain": labs, "guided_policy": "copy", "challenge": suggested.Challenge, "accepted": true})
			want := strings.Replace(policy, "p="+step.current, "p="+step.next, 1)
			if !approved.Ok || approved.Record != want {
				t.Fatalf("the approved step is to publish %q, not %q: %+v", approved.Record, want, approved)
			}
			if len(host.Edits()) != edits {
				t.Error("the approval itself changed the DNS host")
			}
			policy = approved.Record
			if err := host.ReplaceRecord(labs, "_dmarc", "TXT", policy); err != nil {
				t.Fatal(err)
			}
			if view := ana.settled(ctx, t, labs); view.state(userMaildnsLabsPolicyName) != "ok" || view.records[userMaildnsLabsPolicyName].Have != policy {
				t.Errorf("after the step the app shows\n%s", view)
			}
		}
		run.pass(t, world.World, 0)

		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(),
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop",
			// the admin@ inbox, which takes the platform's reports and which every administrator reads
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "repo_grant by Ana's laptop",
		))
		closing.finish(ctx, t)
		run.report(t)
	})
}

// Ana makes the Team's admin@ inbox on her laptop, as `ur id admin-create` does once she confirms: the platform seals the
// Team's DMARC reports to that inbox's key, so none can arrive before the key is published. Answers the inbox's repo.
func (self *userMaildnsTeam) openAdminInbox(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	client, err := self.laptop.Sidecar().Mail()
	if err != nil {
		t.Fatal(err)
	}
	// the address is an outward act, which waits for Ana's own yes
	if _, err := self.world.InstallDeviceGate(ctx, self.laptop, sidecar.SidecarActionAliasCreate); err != nil {
		t.Fatal(err)
	}
	inbox, err := client.CreateAdminInbox(ctx, &sidecar.MailCreateAdminInboxArgs{Confirmed: true}, nil)
	if err != nil {
		t.Fatalf("Ana makes the Team's admin@ inbox: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the admin@ inbox's report seal key", func(ctx context.Context) (bool, error) {
		acl := self.laptop.Follower().AclEngine().State()
		if acl == nil {
			return false, nil
		}
		repoId, found := acl.NetworkMailKeyRepo()
		if !found {
			return false, nil
		}
		if repoId != inbox.MailboxRepoId {
			return false, fmt.Errorf("the Team's reports are sealed to %s, not to its admin@ inbox %s", repoId, inbox.MailboxRepoId)
		}
		_, err := self.laptop.Gkm.DropKey(ctx, repoId)
		return err == nil, nil
	})
	return inbox.MailboxRepoId
}

// Ana's phone reads the admin@ inbox her laptop made some time after it follows it: the laptop seals the phone its key.
// Thirty days of reports are far longer than that, and the app opens each report itself before it suggests a step.
func (self *userMaildnsApp) awaitAdminInbox(ctx context.Context, t testing.TB, team *userMaildnsTeam, inboxId sidecar.Id) {
	t.Helper()
	core := self.phone.app.Core()
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, team.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the admin@ inbox on Ana's phone: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "Ana's phone to hold the admin@ inbox's key", func(context.Context) (bool, error) {
		return core.GkmRepoKeyHeld(inboxId), nil
	})
}

// A mailbox provider's reports of the last thirty days about domain at level, one a day, each of mail URnetwork sent
// and of mail the Team's own server signed.
func (self *userMaildnsWorld) sendReports(ctx context.Context, t testing.TB, feed *sidecartest.MailReportsFeed, recipient, domain, level, selector string) {
	t.Helper()
	settings := defaultMailReportSealSettings()
	before := self.PlatformReportOutcomes()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	days := make(chan int, userMaildns14Days)
	for day := 1; day < userMaildns14Days; day++ {
		days <- day
	}
	close(days)
	errs := make(chan error, userMaildns14Senders)
	for range userMaildns14Senders {
		go func() {
			var err error
			for day := range days {
				if err != nil {
					continue
				}
				begin := today.AddDate(0, 0, -day)
				report, buildErr := feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{
					Recipient: recipient, ReportId: fmt.Sprintf("labs-%s-%s", level, begin.Format(time.DateOnly)), Begin: begin,
					Records: []*sidecartest.SmtpFixtureDmarcRecord{
						sidecartest.DmarcRecordOf(domain, self.HostsSettings().SmtpAddress.String(), selector, 7+day, "pass"),
						sidecartest.DmarcRecordOf(domain, "198.51.100.77", "own", 3, "pass"),
					},
					Policy: &sidecartest.SmtpFixtureDmarcPolicy{Domain: domain, Adkim: "s", Aspf: "r", Level: level},
				})
				if buildErr != nil {
					err = buildErr
					continue
				}
				err = mailReportAwaitDelivery(ctx, self.World, settings, &sync.RWMutex{}, report.Recipient, report.Raw)
			}
			errs <- err
		}()
	}
	var failed error
	for range userMaildns14Senders {
		failed = errors.Join(failed, <-errs)
	}
	if failed != nil {
		t.Fatalf("the mailbox provider's reports at p=%s: %v", level, failed)
	}
	outcomes := self.PlatformReportOutcomes()
	if counted := outcomes[smtpedgeservice.SmtpReportOutcomeCounted] - before[smtpedgeservice.SmtpReportOutcomeCounted]; counted != userMaildns14Days-1 {
		t.Fatalf("the platform counted %d of the %d reports at p=%s: %v before, %v after", counted, userMaildns14Days-1, level, before, outcomes)
	}
}
