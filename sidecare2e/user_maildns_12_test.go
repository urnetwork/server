//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-12 (INTEGRATION.md section 7.17): Ana sets acme.example's mail up once, by one approval at the domain's DNS
// host, and from then on URnetwork keeps it. The check believes the host's name servers and nothing the approval says.
// The Team's receivers serve the domain's policy host under a certificate they order through the delegated challenge
// name, the laptop's next DKIM selector is answered with no change at the host, and the domain's mail passes DKIM and
// DMARC at a server outside. At a host that takes no NS record at an underscore name, each selector is owed as a CNAME
// before it signs.

package sidecare2e

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// Another sender's selector, which acme used before URnetwork, and its key.
	userMaildnsForeignSelector = "s1._domainkey"
	userMaildnsForeignKey      = "v=DKIM1; k=rsa; p=Zm9yZWlnbiBrZXkgb2YgYW5vdGhlciBzZW5kZXI="
	// acme's own policy, in force before it came.
	userMaildnsOwnPolicy = "v=DMARC1; p=reject; adkim=s; rua=mailto:dmarc@acme.example"
)

// The names the template's delegate group writes under domain, as "<type> <owner>".
func userMaildnsDelegated(domain string) []string {
	return []string{
		"CNAME _acme-challenge.mta-sts." + domain, "CNAME _mta-sts." + domain, "CNAME _smtp._tls." + domain,
		"CNAME mta-sts." + domain, "NS ur._domainkey." + domain,
	}
}

// See the file's comment.
func TestE2eUserMaildns12(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-12", defaultPebbleCaseCloseSettings("MAILDNS-12"))
	run := newSafeQualification(t, "MAILDNS-12", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.Blocks = []string{WorldBlockTlsedge, WorldBlockMxedge, WorldBlockSmtpedge}
		settings.Certificates, settings.Sender = true, true
		settings.World = userMaildnsSendWorld
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		host := world.connectHost()

		acme := world.addTeam(ctx, t, "acme", userMaildnsSends(func(sender *sidecar.SmtpSenderSettings) {
			// a selector's 83 days pass between two messages
			sender.DkimRotateTimeout = sender.DkimRetiredKeepTimeout + time.Millisecond
		}), world.sendSettings(t))
		acme.keepNote(ctx, t, closing, "Ana's laptop")
		acme.addDomain(ctx, t, userMaildnsDomain, WorldDnsHostConnect)
		acme.addSite(ctx, t, userMaildnsDomain, host)
		for _, own := range []struct{ owner, value string }{{userMaildnsForeignSelector, userMaildnsForeignKey}, {"_dmarc", userMaildnsOwnPolicy}} {
			if err := host.AddRecord(userMaildnsDomain, own.owner, "TXT", own.value); err != nil {
				t.Fatal(err)
			}
		}
		ana := acme.openApp(ctx, t, acme.team.Owner.Root, acme.laptop, nil)
		defer ana.close()
		// 1. Before anything is set, the screen shows the names missing. The app's one button opens a request signed with
		// the template's key, whose variables are acme's own.
		before := ana.checkNow(ctx, t, userMaildnsDomain)
		wanted := append(userMaildnsDelegated(userMaildnsDomain), "MX "+userMaildnsDomain)
		for _, name := range wanted {
			if state := before.state(name); state != "missing no_record" {
				t.Fatalf("before the setup the app shows %s as %q:\n%s", name, state, before)
			}
		}
		change := ana.connect(t, userMaildnsDomain, "delegate", "mx")
		apply, err := url.Parse(change.ApplyUrl)
		if err != nil || change.Provider != "Example DNS" || apply.Host != "connect.examplehost.example" {
			t.Fatalf("the app's request opens at %q of %q: %v", change.ApplyUrl, change.Provider, err)
		}
		console := acme.console(ctx, t)
		if len(console.CustomDomains) != 1 {
			t.Fatalf("the Team's console shows the domains %+v", console.CustomDomains)
		}
		acmeTarget := console.CustomDomains[0].AcmeChallengeTarget
		acmeToken, _, _ := strings.Cut(acmeTarget, ".")
		token, err := worldNetworkReportToken(ctx, acme.team.NetworkId, world.HostsSettings().DnsRoot)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"domain": userMaildnsDomain, "groupId": "delegate,mx", "net": acme.label, "acme": acmeToken, "tok": token, "key": "_dck1",
		} {
			if values := apply.Query()[name]; len(values) != 1 || values[0] != want || want == "" {
				t.Errorf("the request's %s is %q, not %q", name, values, want)
			}
		}
		if len(apply.Query()) != 7 || apply.Query().Get("sig") == "" {
			t.Errorf("the request carries %v, not its six variables and a signature", apply.Query())
		}

		// 2. The host's consent screen names every record, underscore names too. Its servers answer nothing new yet when it
		// sends Ana back, and the check marks nothing until they do.
		for _, server := range []string{userMaildnsConnectNs1, userMaildnsConnectNs2} {
			if err := host.Freeze(server); err != nil {
				t.Fatal(err)
			}
		}
		consent, err := host.OpenApply(ctx, change.ApplyUrl, host.Account(userMaildnsDomain))
		if err != nil {
			t.Fatalf("the DNS host refused the app's request: %v", err)
		}
		root := strings.TrimSuffix(world.dnssec.root, ".") + "."
		apex := acme.apex + "."
		added := []string{
			"ur._domainkey.acme.example. NS ns1." + root, "ur._domainkey.acme.example. NS ns2." + root,
			"_mta-sts.acme.example. CNAME _mta-sts." + apex, "_smtp._tls.acme.example. CNAME _smtp._tls." + apex,
			"_acme-challenge.mta-sts.acme.example. CNAME " + dns.Fqdn(acmeTarget), "mta-sts.acme.example. CNAME mta-sts." + apex,
			"acme.example. MX 10 mx." + apex,
		}
		slices.Sort(added)
		shown := slices.Sorted(slices.Values(consent.Screen.Added))
		if !slices.Equal(shown, added) || len(consent.Screen.Removed)+len(consent.Screen.Refused) != 0 {
			t.Fatalf("the consent screen adds %v, removes %v and refuses %v, not only to add %v", shown, consent.Screen.Removed, consent.Screen.Refused, added)
		}
		if err := consent.Approve(ctx); err != nil {
			t.Fatal(err)
		}
		edits := len(host.Edits())
		poll := settings.PollInterval
		returned := ana.after(ctx, t, poll, userMaildnsDomain)
		for _, name := range wanted {
			if state := returned.state(name); strings.HasPrefix(state, "ok") {
				t.Errorf("the redirect alone marked %s as %q", name, state)
			}
		}
		acme.runEarlyCheck(ctx, t)
		run.pass(t, world.World, 0)

		// One of the host's two servers has the new zone: still nothing is set.
		if err := host.Thaw(userMaildnsConnectNs1); err != nil {
			t.Fatal(err)
		}
		half := ana.after(ctx, t, poll, userMaildnsDomain)
		for _, name := range wanted {
			if state := half.state(name); strings.HasPrefix(state, "ok") {
				t.Errorf("one of the host's servers alone marked %s as %q", name, state)
			}
		}
		if err := host.Thaw(userMaildnsConnectNs2); err != nil {
			t.Fatal(err)
		}
		asked := len(host.Queries())
		waiting := ana.after(ctx, t, poll, userMaildnsDomain)
		for _, name := range wanted {
			if state := waiting.state(name); state != "propagating waiting_for_dns" {
				t.Errorf("with both of the host's servers right the app shows %s as %q", name, state)
			}
		}
		if waiting.Prompt != "hidden" && waiting.Prompt != "checking" {
			t.Errorf("while the answers spread the app asks for %q", waiting.Prompt)
		}
		servers := map[string]map[string]bool{}
		for _, query := range host.Queries()[asked:] {
			name := strings.TrimSuffix(query.Name, ".")
			if servers[name] == nil {
				servers[name] = map[string]bool{}
			}
			servers[name][query.Server] = true
		}
		for _, name := range wanted {
			_, owner, _ := strings.Cut(name, " ")
			if len(servers[owner]) != 2 {
				t.Errorf("the check asked %d of the host's 2 servers for %s", len(servers[owner]), owner)
			}
		}
		closing.Screens().Showed("Ana's phone", "mail records", waiting.String())
		closing.Screens().Says("Ana's phone", "mail records", userMaildnsDomain, "propagating")

		// 3. A receiver of the Team's takes its certificate for the policy host through the delegated challenge name, and
		// serves the domain's policy, which the check then fetches as a sender does.
		receiver := acme.addReceiver(ctx, t, "acme-mx")
		ana.servePolicyHost(ctx, t, receiver, userMaildnsDomain)
		world.flush()
		policy := world.awaitPolicy(ctx, t, userMaildnsDomain, func(policy string, err error) bool { return err == nil && policy != "" })
		if lines := userMaildnsPolicyLines(policy); !slices.Equal(lines, []string{"version: STSv1", "mode: enforce", "mx: mx." + acme.apex, "max_age: 86400"}) {
			t.Errorf("the receivers serve the policy %q", lines)
		}
		if !slices.ContainsFunc(host.Queries(), func(query sidecartest.FakeDnsQuery) bool {
			return strings.TrimSuffix(query.Name, ".") == "_acme-challenge.mta-sts."+userMaildnsDomain
		}) {
			t.Error("the certificate authority never asked the DNS host for the policy host's challenge name")
		}
		run.pass(t, world.World, 1)

		// 4. The laptop sends under its first selector, and once that has served its time under the next. Both are answered
		// under the domain at once, and nobody touches the DNS host.
		acme.openSender(ctx, t, "hello")
		const from = "hello@" + userMaildnsDomain
		first := acme.awaitDelivery(ctx, t, acme.send(ctx, t, from, "Spring list"), from, "Spring list")
		world.judge(ctx, t, first, userMaildnsDomain)
		next := first
		for _, subject := range []string{"Summer list", "Autumn list", "Winter list"} {
			if next = acme.awaitDelivery(ctx, t, acme.send(ctx, t, from, subject), from, subject); next.selector != first.selector {
				break
			}
		}
		if next.selector == first.selector {
			t.Fatalf("the laptop still signs under %s after its rotation was due", first.selector)
		}
		for _, delivery := range []*userMaildnsDelivery{first, next} {
			if selector, middle, _ := strings.Cut(delivery.selector, "."); selector == "" || middle != "ur" {
				t.Errorf("the laptop signs acme.example's mail under the selector %q", delivery.selector)
			}
			world.awaitSelector(ctx, t, delivery.selector+"._domainkey."+userMaildnsDomain, "p=")
		}
		// 5. The correspondent finds each the domain's own, and the other sender's selector answers as before.
		world.judge(ctx, t, next, userMaildnsDomain)
		if values, _ := world.resolve(ctx, t, userMaildnsForeignSelector+"."+userMaildnsDomain, dns.TypeTXT); !slices.Equal(values, []string{userMaildnsForeignKey}) {
			t.Errorf("the other sender's selector answers %q", values)
		}
		if made := host.Edits()[edits:]; len(made) != 0 {
			t.Errorf("after the one approval the DNS host was changed again: %+v", made)
		}

		done := ana.after(ctx, t, settings.CacheLife, userMaildnsDomain)
		for _, name := range append(wanted, "TXT _dmarc."+userMaildnsDomain) {
			if state := done.state(name); state != "ok" {
				t.Errorf("past the resolvers' window the app shows %s as %q", name, state)
			}
		}
		if done.Prompt != "hidden" || len(done.fixes) != 0 {
			t.Errorf("a domain that is set up asks for %q: %v", done.Prompt, done.fixes)
		}
		if t.Failed() {
			t.Logf("the app at the end:\n%s\n%s", done, strings.Join(world.recordLines(t, host, userMaildnsDomain), "\n"))
		}
		run.pass(t, world.World, 2)

		// Nothing of the customer's sign-in at the host is in what URnetwork was sent or keeps, which the close reads; and
		// the host was asked for the change only by the customer's browser.
		secrets := host.Secrets()
		if len(secrets) < 2 {
			t.Errorf("the DNS host made %d secrets for the customer's sign-in and session", len(secrets))
		}
		for _, secret := range secrets {
			world.T3().Net().Capture().Forbid("DNS host secret", []byte(secret))
		}
		for _, request := range host.Requests() {
			if request.From != "browser" && strings.Contains(request.Path, "/apply") {
				t.Errorf("%s asked the DNS host for a change itself: %s %s", request.From, request.Method, request.Path)
			}
		}
		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(), "acme's receiver": receiver.device.Sidecar().Identity().SidecarId,
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
			"repo_create(secret) by acme's receiver",
		).drew(sidecar.QuotaMeterMx, sidecar.QuotaMeterSmtp, sidecar.QuotaMeterTls))
		closing.finish(ctx, t)
		run.report(t)
	})
}

// The host takes no NS record at an underscore name. The template sets the rest, and each selector is a CNAME of the
// domain's own: the first signs nothing until the host answers it, and the next is owed while the first still signs.
func TestE2eUserMaildns12RefusedNs(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-12", nil)
	run := newSafeQualification(t, "MAILDNS-12", "hosted", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.Blocks = []string{WorldBlockSmtpedge}
		settings.Sender = true
		settings.World = userMaildnsSendWorld
		settings.Hosts = func(hosts *WorldDnsHostsSettings) { hosts.Internet.Hosts[0].RefuseUnderscoreNs = true }
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		host := world.connectHost()
		acme := world.addTeam(ctx, t, "acme", userMaildnsSends(func(sender *sidecar.SmtpSenderSettings) {
			sender.DkimRotateTimeout = sender.DkimRetiredKeepTimeout + time.Millisecond
		}), world.sendSettings(t))
		acme.keepNote(ctx, t, closing, "Ana's laptop")
		acme.addDomain(ctx, t, userMaildnsDomain, WorldDnsHostConnect)
		if err := host.AddRecord(userMaildnsDomain, "_dmarc", "TXT", userMaildnsOwnPolicy); err != nil {
			t.Fatal(err)
		}
		ana := acme.openApp(ctx, t, acme.team.Owner.Root, acme.laptop, nil)
		defer ana.close()

		ana.checkNow(ctx, t, userMaildnsDomain)
		change := ana.connect(t, userMaildnsDomain, "delegate", "mx")
		if change.ApplyUrl == "" {
			t.Fatalf("a host that takes no NS at an underscore name was offered no request: %+v", change)
		}
		consent, err := host.OpenApply(ctx, change.ApplyUrl, host.Account(userMaildnsDomain))
		if err != nil {
			t.Fatalf("the DNS host refused the app's request: %v", err)
		}
		if len(consent.Screen.Refused) != 2 || len(consent.Screen.Added) != 5 ||
			slices.ContainsFunc(consent.Screen.Refused, func(record string) bool { return !strings.HasPrefix(record, "ur._domainkey.acme.example. NS ") }) {
			t.Fatalf("the host sets %v and refuses %v", consent.Screen.Added, consent.Screen.Refused)
		}
		if err := consent.Approve(ctx); err != nil {
			t.Fatal(err)
		}
		rest := slices.DeleteFunc(append(userMaildnsDelegated(userMaildnsDomain), "MX "+userMaildnsDomain), func(name string) bool { return strings.HasPrefix(name, "NS ") })
		applied := ana.after(ctx, t, settings.CacheLife, userMaildnsDomain)
		for _, name := range rest {
			if state := applied.state(name); !strings.HasPrefix(state, "ok") && !strings.HasPrefix(state, "by_design") && name != "CNAME mta-sts."+userMaildnsDomain && name != "CNAME _mta-sts."+userMaildnsDomain {
				t.Errorf("the app shows %s, which the template set, as %q", name, state)
			}
		}
		if state := applied.state("NS ur._domainkey." + userMaildnsDomain); state != "none" {
			t.Errorf("the app still asks for the NS record the host refuses: %q", state)
		}
		run.pass(t, world.World, 0)

		// The first message makes the first selector, which the app asks the Team for, and nothing is signed without it.
		acme.openSender(ctx, t, "hello")
		const from = "hello@" + userMaildnsDomain
		waiting := acme.send(ctx, t, from, "Opening day")
		first := acme.awaitOwedSelector(ctx, t, nil)
		if transactions := world.dnssec.sender.Mx().Transactions(); len(transactions) != 0 {
			t.Fatalf("a message went out before its selector was answered: %d", len(transactions))
		}
		owed := func(selector string) {
			t.Helper()
			name := "CNAME " + selector + ".ur._domainkey." + userMaildnsDomain
			ana.checkNowAfter(ctx, t, settings.CacheLife, userMaildnsDomain)
			view := ana.after(ctx, t, world.comesAfter(world.checkSettings().FirstRetry), userMaildnsDomain)
			record := view.records[name]
			if record == nil || record.State != "missing" || strings.TrimSuffix(record.Want, ".") != selector+"._domainkey."+acme.apex || view.Prompt != "fix" {
				t.Fatalf("two checks on, the app does not ask for %s:\n%s", name, view)
			}
			if lines := slices.DeleteFunc(slices.Clone(view.fixes), func(line string) bool { return !strings.Contains(line, selector) }); len(lines) != 1 {
				t.Errorf("the owed selector %s is in %d prompts of %v", selector, len(lines), view.fixes)
			}
			closing.Screens().Showed("Ana's phone", "mail records", view.String())
			closing.Screens().Says("Ana's phone", "mail records", userMaildnsDomain, "missing", selector)
			if err := host.AddRecord(userMaildnsDomain, selector+".ur._domainkey", "CNAME", record.Want); err != nil {
				t.Fatal(err)
			}
			world.flush()
		}
		owed(first)
		delivered := acme.awaitDelivery(ctx, t, waiting, from, "Opening day")
		if delivered.selector != first+".ur" {
			t.Fatalf("the message is signed under %q, not under the selector the Team added, %s", delivered.selector, first)
		}
		world.judge(ctx, t, delivered, userMaildnsDomain)

		// Its successor is owed while it still signs, and takes over once the host answers it.
		during := acme.awaitDelivery(ctx, t, acme.send(ctx, t, from, "Second day"), from, "Second day")
		second := acme.awaitOwedSelector(ctx, t, []string{first})
		if during.selector != first+".ur" {
			t.Fatalf("with its successor unanswered the laptop signs under %q, not %s", during.selector, first)
		}
		owed(second)
		last := during
		for _, subject := range []string{"Third day", "Fourth day"} {
			if last = acme.awaitDelivery(ctx, t, acme.send(ctx, t, from, subject), from, subject); last.selector != first+".ur" {
				break
			}
		}
		if last.selector != second+".ur" {
			t.Fatalf("with its successor %s answered the laptop signs under %q", second, last.selector)
		}
		world.judge(ctx, t, last, userMaildnsDomain)
		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ana's phone": ana.sidecarId(),
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Ana's laptop",
		).drew(sidecar.QuotaMeterSmtp))
		closing.finish(ctx, t)
		run.report(t)
	})
}

// Waits until the Team's console owes the domain a selector not in known, which it lists as the CNAME to add.
func (self *userMaildnsTeam) awaitOwedSelector(ctx context.Context, t testing.TB, known []string) string {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.world.settings.Timeout)
	defer cancel()
	for {
		console := self.console(waitCtx, t)
		for _, domain := range console.CustomDomains {
			for _, record := range domain.DkimCnames {
				selector, _, _ := strings.Cut(record.Name, ".")
				if !slices.Contains(known, selector) {
					return selector
				}
			}
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("the console owes no selector past %v: %+v", known, console.CustomDomains)
		case <-time.After(self.world.settings.Interval):
		}
	}
}

// The records the DNS host serves for domain.
func (self *userMaildnsWorld) recordLines(t testing.TB, host *sidecartest.FakeDnsHost, domain string) []string {
	t.Helper()
	records, err := host.Records(domain)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

// The phone's own id.
func (self *userMaildnsApp) sidecarId() sidecar.Id {
	return self.phone.app.Core().Identity().SidecarId
}

// The network whose data also went through these meters: mail it took or sent, and the policy its receivers served.
func (self *caseNetwork) drew(meters ...string) *caseNetwork {
	for _, meter := range meters {
		self.draws[meter] = 1
	}
	return self
}

// What the close holds the Team's network to: these devices, by the names statements signs with.
func (self *userMaildnsTeam) caseNetwork(deviceNames map[string]sidecar.Id, statements ...string) *caseNetwork {
	names := map[sidecar.Id]string{}
	for name, id := range deviceNames {
		names[id] = name
	}
	return &caseNetwork{
		network: self.team.T3Network, client: self.laptop.Follower().Client(), deviceNames: names,
		files: self.files, draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: statements,
	}
}
