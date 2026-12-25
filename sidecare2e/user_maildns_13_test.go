//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-13 (INTEGRATION.md section 7.17): acme-labs.example's DNS host has no Domain Connect, so Ben copies the
// records and adds them by hand. The check marks each as the host's own servers serve it. The MX record, left out, is
// asked for once two checks an hour apart have missed it, by one prompt and one admin event, and hides once it is there.
// In strict mode the mail host's and the policy host's own records become the Team's too, and a receiver's new key is
// owed at the domain before that key serves. A second SPF record stays advice.

package sidecare2e

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
)

// See the file's comment.
func TestE2eUserMaildns13(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MAILDNS-13", nil)
	run := newSafeQualification(t, "MAILDNS-13", "hosted", 3)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserMaildnsSettings()
		settings.Blocks = []string{WorldBlockMxedge}
		// the routers have both address families, as production's do
		settings.World = func(world *WorldSettings) { world.LbIpv6Router = true }
		world := newUserMaildnsWorld(t, closing, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		host := world.plainHost()
		const domain = userMaildnsLabsDomain

		acme := world.addTeam(ctx, t, "acme", nil, nil)
		acme.keepNote(ctx, t, closing, "Ana's laptop")
		benMember := acme.addMember(ctx, t, "ben", true)
		caiMember := acme.addMember(ctx, t, "cai", false)
		acme.addDomain(ctx, t, domain, WorldDnsHostPlain)
		// a DMARC policy of the domain's own, which leaves nothing to ask for but what Ben has yet to copy
		if err := host.AddRecord(domain, "_dmarc", "TXT", userMaildnsOwnPolicy); err != nil {
			t.Fatal(err)
		}
		routerIpv6 := world.World.settings.LbIpv6Address
		ben := acme.openApp(ctx, t, benMember.Root, benMember.Devices()[0], nil)
		defer ben.close()
		cai := acme.openApp(ctx, t, caiMember.Root, caiMember.Devices()[0], nil)
		defer cai.close()

		// 1. The host answers no _domainconnect record, so the app has nothing to open: it names the host and lists each
		// record to copy, whose every value names acme's own network.
		const mxName = "MX " + domain
		delegated := userMaildnsDelegated(domain)
		before := ben.checkNow(ctx, t, domain)
		for _, name := range append(slices.Clone(delegated), mxName) {
			if state := before.state(name); state != "missing no_record" {
				t.Fatalf("before the setup the app shows %s as %q:\n%s", name, state, before)
			}
		}
		change := ben.connect(t, domain, "delegate", "mx")
		names := append(slices.Clone(delegated), mxName)
		slices.Sort(names)
		if change.ApplyUrl != "" || change.Provider != "Plain DNS" || !slices.Equal(change.names(), names) {
			t.Fatalf("the app offers %q at %q and lists %v, not the records %v", change.ApplyUrl, change.Provider, change.names(), names)
		}
		console := acme.console(ctx, t)
		if len(console.CustomDomains) != 1 || console.CustomDomains[0].AcmeChallengeTarget == "" {
			t.Fatalf("the Team's console shows the domains %+v", console.CustomDomains)
		}
		acmeTarget := console.CustomDomains[0].AcmeChallengeTarget
		root := strings.TrimSuffix(world.dnssec.root, ".") + "."
		apex := acme.apex + "."
		wants := map[string]string{
			"NS ur._domainkey." + domain: "ns1." + root + "\nns2." + root, "CNAME _mta-sts." + domain: "_mta-sts." + apex,
			"CNAME _smtp._tls." + domain: "_smtp._tls." + apex, "CNAME mta-sts." + domain: "mta-sts." + apex,
			"CNAME _acme-challenge.mta-sts." + domain: dns.Fqdn(acmeTarget), mxName: "10 mx." + apex,
		}
		for _, record := range change.Records {
			if name := record.Type + " " + strings.TrimSuffix(record.Owner, "."); record.Want != wants[name] {
				t.Errorf("the record to copy %s is %q, not %q", name, record.Want, wants[name])
			}
			if foreign := acme.foreignNames(acmeTarget, record.Want); len(foreign) != 0 {
				t.Errorf("the record to copy %s %s names another network: %v", record.Type, record.Owner, foreign)
			}
		}
		if refused := cai.change(t, map[string]any{"domain": domain, "groups": []string{"delegate", "mx"}}); refused.Ok || len(refused.Records) != 0 || refused.ApplyUrl != "" {
			t.Errorf("a member who may not change the domain got %+v", refused)
		}

		// 2. Ben adds them one after the other, the MX record not at all. Every 30 seconds the check asks the host's own
		// servers, and what is there is marked while the rest still reads missing.
		added := []string{}
		for _, name := range delegated {
			world.copyRecords(t, host, change, slices.DeleteFunc(slices.Clone(names), func(other string) bool { return other == name })...)
			added = append(added, name)
			asked := len(host.Queries())
			view := ben.after(ctx, t, settings.PollInterval, domain)
			if len(host.Queries()) == asked {
				t.Fatal("the check asked the host's own servers nothing")
			}
			for _, other := range names {
				state := view.state(other)
				if there := slices.Contains(added, other); there == strings.HasPrefix(state, "missing") {
					t.Errorf("with %d records added the app shows %s as %q", len(added), other, state)
				}
			}
			if view.Prompt == "fix" || len(view.fixes) != 0 {
				t.Errorf("while Ben is adding records the app asks for %v", view.fixes)
			}
			acme.runEarlyCheck(ctx, t)
		}
		setUp := ben.after(ctx, t, settings.PollDuration, domain)
		for _, name := range names {
			state := setUp.state(name)
			switch name {
			case mxName:
				if state != "missing no_record" {
					t.Errorf("ten minutes on the app shows the MX record as %q", state)
				}
			case "CNAME _mta-sts." + domain:
				// no receiver of the Team's is online to serve the policy yet
				if state != "ok" && state != "by_design no_receiver" {
					t.Errorf("ten minutes on the app shows %s as %q", name, state)
				}
			default:
				if state != "ok" {
					t.Errorf("ten minutes on the app shows %s as %q", name, state)
				}
			}
		}
		if setUp.Prompt == "fix" || len(setUp.fixes) != 0 || userMaildnsCount(ben.adminActions(t), "mail.records.fault") != 0 {
			t.Errorf("ten minutes on the app asks already for %q: %v", setUp.Prompt, setUp.fixes)
		}
		acme.runEarlyCheck(ctx, t)
		run.pass(t, world.World, 0)

		// 3. An hour later the MX record is missing again: one prompt with its value, and one admin event. Cai sees the
		// same states and that an admin can fix them.
		missed := ben.after(ctx, t, world.comesAfter(world.checkSettings().FirstRetry), domain)
		record := missed.records[mxName]
		if missed.Prompt != "fix" || record == nil || record.State != "missing" || record.Want != "10 mx."+apex ||
			len(missed.fixes) != 1 || !strings.Contains(missed.fixes[0], "10 mx."+apex) {
			t.Fatalf("two checks an hour apart missed the MX record and the app asks for %v:\n%s", missed.fixes, missed)
		}
		closing.Screens().Showed("Ben's phone", "mail records", missed.String())
		closing.Screens().Says("Ben's phone", "mail records", domain, "missing", "10 mx."+apex)
		member := cai.view(ctx, t, domain)
		if member.SidecarMailDomain == nil || member.Prompt != "ask_admin" || len(member.fixes) != 0 {
			t.Errorf("a member who may not fix is shown the prompt %q and the fixes %v", member.Prompt, member.fixes)
		}
		for _, name := range names {
			if member.state(name) != missed.state(name) {
				t.Errorf("a member is shown %s as %q, an admin as %q", name, member.state(name), missed.state(name))
			}
		}
		ben.checkNowAfter(ctx, t, world.checkSettings().SecondRetry, domain)
		if count := userMaildnsCount(ben.adminActions(t), "mail.records.fault"); count != 1 {
			t.Errorf("one missing MX record told the admins %d times: %q\n%s\n%s", count, ben.adminActions(t), ben.view(ctx, t, domain), ben.view(ctx, t, acme.apex))
		}

		// 4. Ben adds it: the next check passes, and nothing is asked any more.
		world.copyRecords(t, host, change, delegated...)
		fixed := ben.checkNowAfter(ctx, t, settings.CacheLife, domain)
		if state := fixed.state(mxName); state != "ok" || fixed.Prompt != "hidden" || len(fixed.fixes) != 0 {
			t.Fatalf("with the MX record added the app shows it as %q and asks for %q %v:\n%s", state, fixed.Prompt, fixed.fixes, fixed)
		}
		if count := userMaildnsCount(ben.adminActions(t), "mail.records.clear"); count != 1 {
			t.Errorf("the end of the fault told the admins %d times", count)
		}

		// A second SPF record at the domain is advice alone, however long it stands: URnetwork's mail does not use it.
		for _, spf := range []string{"v=spf1 include:_spf.mailhost.example ~all", "v=spf1 include:_spf.newsletter.example ~all"} {
			if err := host.AddRecord(domain, "@", "TXT", spf); err != nil {
				t.Fatal(err)
			}
		}
		const spfName = "TXT " + domain
		for _, by := range []time.Duration{settings.CacheLife, world.comesAfter(world.checkSettings().Daily)} {
			view := ben.checkNowAfter(ctx, t, by, domain)
			if state := view.state(spfName); state != "note customer_spf" || view.Prompt != "hidden" || len(view.fixes) != 0 {
				t.Errorf("two SPF records at the domain read %q and ask for %q %v", state, view.Prompt, view.fixes)
			}
		}
		run.pass(t, world.World, 1)

		// 5. Ana maps the domain's own mail host. Its addresses and key, the bounce name and the policy host's addresses are
		// now the Team's to add, at the values the check knows.
		device, receiver := acme.addPlainReceiver(ctx, t, "acme-mx", nil)
		if _, err := world.AwaitMailReceiver(ctx, device, receiver, nil); err != nil {
			t.Fatal(err)
		}
		const mxHost = "mx1." + domain
		mapped := userTeamDomainCall[sidecar.DnsCustomHostAnswer](t, ctx, world.World, http.MethodPost, "/network/dns/custom-host-add", acme.team.Owner.Root,
			&sidecar.DnsCustomHostAddRequest{Host: mxHost, Owner: "mx." + acme.apex, Mode: sidecar.DnsCustomHostModeStrong})
		if host := mapped.CustomHost; host == nil || host.Host != mxHost || host.State != sidecar.DnsCustomHostStateActive || host.CaaMode != sidecar.DnsCustomHostModeStrong {
			t.Fatalf("Ana's mapping of %s answered %+v", mxHost, host)
		}
		strictNames := []string{
			"A " + mxHost, "AAAA " + mxHost, "TLSA _25._tcp." + mxHost, "MX b." + domain, "TXT b." + domain, "A mta-sts." + domain, "AAAA mta-sts." + domain,
		}
		asked, complete := ben.checkNowAfter(ctx, t, settings.CacheLife, domain), true
		for _, name := range strictNames {
			if state := asked.state(name); state != "missing no_record" {
				complete = false
				t.Errorf("once the mail host is mapped the app shows %s as %q", name, state)
			}
		}
		if state := asked.state("CNAME mta-sts." + domain); state != "none" {
			t.Errorf("the app still asks for the policy host's CNAME beside its addresses: %q", state)
		}
		if !complete {
			t.Fatalf("the app once the mail host is mapped:\n%s", asked)
		}
		strictWants := map[string]string{
			"A " + mxHost: world.World.settings.LbAddress.String(), "AAAA " + mxHost: routerIpv6.String(),
			"A mta-sts." + domain: world.World.settings.LbAddress.String(), "AAAA mta-sts." + domain: routerIpv6.String(),
			"MX b." + domain: "10 " + mxHost + ".", "TXT b." + domain: "v=spf1 include:_spf." + strings.TrimSuffix(root, ".") + " ~all",
			mxName: "10 " + mxHost + ".",
		}
		for name, want := range strictWants {
			if asked.records[name] == nil || asked.records[name].Want != want {
				t.Errorf("the app wants %s to be %+v, not %q", name, asked.records[name], want)
			}
		}
		strict := ben.connect(t, domain, "delegate")
		if strict.ApplyUrl != "" || slices.ContainsFunc(strictNames, func(name string) bool { return !slices.Contains(strict.names(), name) }) {
			t.Fatalf("the app lists %v to copy, not %v among them", strict.names(), strictNames)
		}
		if err := host.RemoveRecord(domain, "mta-sts", "CNAME"); err != nil {
			t.Fatal(err)
		}
		kept := slices.DeleteFunc(strict.names(), func(name string) bool { return slices.Contains(strictNames, name) })
		world.copyRecords(t, host, strict, kept...)
		if err := host.ReplaceRecord(domain, "@", "MX", "10 "+mxHost+"."); err != nil {
			t.Fatal(err)
		}
		inPlace := ben.checkNowAfter(ctx, t, settings.CacheLife, domain)
		for _, name := range append(slices.Clone(strictNames), mxName) {
			if state := inPlace.state(name); state != "ok" {
				t.Errorf("with the mail host's records added the app shows %s as %q", name, state)
			}
		}

		// A second receiver publishes its key and waits before it serves: the domain owes the key already.
		slow := DefaultWorldMailSettings()
		slow.TlsaTtl = settings.CaseTimeout
		secondDevice, second := acme.addPlainReceiver(ctx, t, "acme-mx-2", slow)
		tlsaName := "TLSA _25._tcp." + mxHost
		acme.awaitHostKeys(ctx, t, 2)
		owed := ben.checkNowAfter(ctx, t, settings.CacheLife, domain)
		status, err := second.Status(ctx)
		if err != nil || status.Receiver.Serving {
			t.Fatalf("the second receiver serves before its key's records could be read: %+v, %v", status, err)
		}
		if row := owed.records[tlsaName]; row == nil || row.State != "wrong" || len(strings.Split(row.Want, "\n")) != 2 || len(strings.Split(row.Have, "\n")) != 1 ||
			!slices.Contains(strings.Split(row.Want, "\n"), row.Have) {
			t.Errorf("before the second receiver's key serves the domain does not owe it:\n%s", owed)
		} else if err := host.ReplaceRecord(domain, "_25._tcp."+mxHost+".", "TLSA", strings.Split(row.Want, "\n")...); err != nil {
			t.Fatal(err)
		}
		both := ben.checkNowAfter(ctx, t, settings.CacheLife, domain)
		if state := both.state(tlsaName); state != "ok" {
			t.Errorf("with both keys at the domain the app shows them as %q", state)
		}
		values := []string{}
		for _, record := range both.records {
			values = append(values, record.Want)
		}
		if foreign := acme.foreignNames(acmeTarget, values...); len(foreign) != 0 {
			t.Errorf("a record of the domain's names another network: %v", foreign)
		}
		if t.Failed() {
			t.Logf("the app at the end:\n%s\n%s", both, strings.Join(world.recordLines(t, host, domain), "\n"))
		}
		run.pass(t, world.World, 2)

		closing.expect(acme.caseNetwork(map[string]sidecar.Id{
			"Ana's laptop": acme.laptop.Sidecar().Identity().SidecarId, "Ben's laptop": benMember.Devices()[0].Sidecar().Identity().SidecarId,
			"Cai's laptop": caiMember.Devices()[0].Sidecar().Identity().SidecarId, "Ben's phone": ben.sidecarId(), "Cai's phone": cai.sidecarId(),
			"acme's receiver": device.Sidecar().Identity().SidecarId, "acme's second receiver": secondDevice.Sidecar().Identity().SidecarId,
		},
			"repo_create(directory) by Ana's laptop", "repo_create(mailcfg) by Ana's laptop", "repo_create(mailbox) by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop",
			"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "admin_set by Ana's laptop", "repo_create(mailbox) by Ben's laptop",
			"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop", "repo_create(mailbox) by Cai's laptop",
			"sidecar_admit by Ben's laptop", "sidecar_admit by Cai's laptop", "sidecar_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
		).drew(sidecar.QuotaMeterMx))
		closing.finish(ctx, t)
		run.report(t)
	})
}
