//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/pager"
)

// The DNS hosts' own check (world_dns_hosts_test.go): a Team verifies a domain at a host with Domain Connect, api's
// signed request passes the host's check of its signature, and once the customer approves, the domain's names lead
// through the host, the registry and the relays to records the world's own dns edge serves, for a resolver, for the
// world's devices and for production's check, which reads each record at both name servers' IPv4 and IPv6 addresses. A
// device's own check of its selector is at the relays, and its other questions are in the devices' resolver, where a
// forged answer reaches it. A root answer that does not validate then pages the rota once, and its repair resolves the
// page, and so does one in the network's own zone, which asks nothing of the person.
func TestE2eWorldDnsHosts(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		const domain = "acme.example"
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		// dns.yml with a report host, and the lb's address sending with its PTR at the world's own edge
		worldSettings.AdjustDns = func(settings *dnsservice.DnsSettings) {
			for _, records := range settings.RootRecords {
				records.ReportMx = "rpt.reports.example."
			}
			// the switch dns.yml turns on with custom domains' mail
			settings.Delegated.Enabled = true
			settings.SendingAddresses = []dnsservice.DnsSendingAddress{{Address: worldSettings.LbAddress, Name: "o1.out.reports.example."}}
			octets := worldSettings.LbAddress.As4()
			settings.Reverse.Zones = []dnsservice.DnsReverseZoneSettings{{
				Zone:   fmt.Sprintf("%d.%d.%d.in-addr.arpa.", octets[2], octets[1], octets[0]),
				Prefix: netip.PrefixFrom(worldSettings.LbAddress, 24).Masked().String(),
			}}
		}
		worldSettings.Hosts.DnsNsGlue = map[string][]string{"ns1": {"192.0.2.53", "2001:db8::53"}, "ns2": {"198.51.100.53", "2001:db8:1::53"}}
		worldSettings.LbIpv6Router = true
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		hosts, err := world.StartDnsHosts(nil)
		check(err)
		internet := hosts.Internet()
		host := internet.Host(WorldDnsHostConnect)

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "acme"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Grants = defaultWorldSmokeMailSettings().AclGrants
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		check(err)
		owner := team.Owner.Devices()[0]
		mail, err := world.StartMail(ctx, owner, false, nil)
		check(err)
		_, err = world.EnableMail(ctx, owner, mail, nil)
		check(err)

		check(hosts.AddVerifiedDomain(ctx, team.Owner.Root, domain, WorldDnsHostConnect, sidecartest.FakeDnsHostZoneSettings{Signed: true}))
		change := userTeamDomainCall[model.MailDnsChange](t, ctx, world, http.MethodPost, "/network/dns/connect", team.Owner.Root,
			&model.MailDnsConnectArgs{Domain: domain, Groups: []string{"delegate"}})
		if change.ApplyUrl == "" || change.Provider != "Example DNS" {
			t.Fatalf("api gave no signed request for the domain's DNS host: %+v", change)
		}
		consent, err := host.OpenApply(ctx, change.ApplyUrl, host.Account(domain))
		if err != nil {
			t.Fatalf("the DNS host refused api's request: %v", err)
		}
		check(consent.Approve(ctx))
		applies := host.Applies()
		if len(applies) != 1 {
			t.Fatalf("one approval applied %d templates", len(applies))
		}
		apex := applies[0].Parameters.Get("net") + "." + strings.TrimSuffix(world.dnssec.root, ".")

		// the world's dns edge answers under the customer's name, validated from the registry's root key
		reports := func(answer *dns.Msg) bool {
			return slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
				txt, ok := rr.(*dns.TXT)
				return ok && strings.HasPrefix(strings.Join(txt.Txt, ""), "v=TLSRPTv1") && strings.HasSuffix(txt.Txt[0], "@rpt.reports.example")
			})
		}
		_, err = world.AwaitDnsAnswer(ctx, "_smtp._tls."+apex, dns.TypeTXT, reports, nil)
		check(err)
		reply, err := internet.Resolver(worldDnsPublicResolver).Resolve(ctx, "_smtp._tls."+domain, dns.TypeTXT)
		check(err)
		if !reports(reply) || !reply.AuthenticatedData {
			t.Fatalf("the delegated name does not validate to the world's record: %v (%v)", reply, internet.Resolver(worldDnsPublicResolver).BogusReasons())
		}
		if len(internet.Relay("ns1").Queries())+len(internet.Relay("ns2").Queries()) == 0 {
			t.Fatal("the world's name servers were read around their relays")
		}

		// The laptop publishes a selector for the domain, which the edge then answers under the customer's delegation,
		// and checks it at each address of ns1 and ns2 itself, where no resolver sees it.
		random := make([]byte, 16)
		_, err = rand.Read(random)
		check(err)
		selector := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random))
		dkimKey, err := rsa.GenerateKey(rand.Reader, sidecar.SmtpDkimRsaKeyBitCount)
		check(err)
		dkimPublic, err := x509.MarshalPKIXPublicKey(&dkimKey.PublicKey)
		check(err)
		_, err = (&worldDkimPublisher{world: world, device: owner}).SmtpDkimKeys(ctx, &sidecar.SmtpDkimKeysArgs{
			Publish: []*sidecar.SmtpDkimKeyPublish{{Selector: selector, Domain: domain, PublicKey: dkimPublic}},
		})
		check(err)
		selectorName := dns.Fqdn(selector + ".ur._domainkey." + domain)
		isKey := func(answer *dns.Msg) bool {
			return slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
				txt, ok := rr.(*dns.TXT)
				return ok && strings.Contains(strings.Join(txt.Txt, ""), base64.StdEncoding.EncodeToString(dkimPublic))
			})
		}
		_, err = world.AwaitDnsAnswer(ctx, selectorName, dns.TypeTXT, isKey, nil)
		check(err)
		laptop := world.dnssec.As("laptop")
		for _, network := range []string{"udp", "tcp"} {
			for _, addresses := range worldSettings.Hosts.DnsNsGlue {
				for _, address := range addresses {
					conn, err := laptop.DialAuthority(ctx, network, net.JoinHostPort(address, "53"))
					check(err)
					question := new(dns.Msg)
					question.SetQuestion(selectorName, dns.TypeTXT)
					question.SetEdns0(4096, true)
					answer, _, err := (&dns.Client{Net: network, UDPSize: 4096}).ExchangeWithConnContext(ctx, question, &dns.Conn{Conn: conn, UDPSize: 4096})
					conn.Close()
					if err != nil || !isKey(answer) {
						t.Fatalf("%s over %s answers the laptop %v: %v", address, network, answer, err)
					}
				}
			}
		}
		direct := map[netip.Addr]int{}
		for _, name := range []string{"ns1", "ns2"} {
			for _, query := range internet.Relay(name).Queries() {
				if query.From == "laptop" && query.Name == selectorName {
					direct[query.Address] += 1
				}
			}
		}
		resolved := slices.ContainsFunc(internet.Resolver(worldDnsDeviceResolver).Queries(), func(query sidecartest.FakeDnsQuery) bool { return query.Name == selectorName })
		if len(direct) != 4 || resolved {
			t.Fatalf("the laptop's checks of its selector reached %v, and the devices' resolver: %v", direct, resolved)
		}

		// a device and smtpedge find the domain's mail host in their own resolver
		check(host.AddRecord(domain, "@", "MX", "10 mx."+apex+"."))
		anchors, err := world.dnssec.Anchors()
		check(err)
		mx, err := sidecar.NewSmtpMxDnsResolver(laptop, anchors, nil, sidecar.RealClock{}).LookupMx(ctx, domain)
		if err != nil || !mx.Secure || len(mx.Hosts) != 1 || mx.Hosts[0].Host != "mx."+apex {
			t.Fatalf("a sending device read the domain's MX as %+v: %v", mx, err)
		}
		// a record forged at both name servers reaches a device through its resolver, and is in the log as the laptop's
		forgedName := "_smtp._tls." + apex + "."
		forgeries := []*sidecartest.FakeDnsFaultHandle{}
		for _, name := range []string{"ns1", "ns2"} {
			forgeries = append(forgeries, internet.Relay(name).AddFault(sidecartest.FakeDnsFault{
				Kind: sidecartest.FakeDnsFaultForge, From: worldDnsDeviceResolver, Name: forgedName, Type: dns.TypeTXT,
				Records: []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: forgedName, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 300}, Txt: []string{"forged"}}},
			}))
		}
		packed, ok := laptop.Forward(ctx, dnsmessage.TypeTXT, forgedName)
		forged := new(dns.Msg)
		if !ok || forged.Unpack(packed) != nil || len(forged.Answer) != 1 || forgeries[0].ActedCount()+forgeries[1].ActedCount() != 1 {
			t.Fatalf("the laptop read the forged record as %v", forged)
		}
		for _, forgery := range forgeries {
			forgery.Remove()
		}
		if packed, ok = laptop.Forward(ctx, dnsmessage.TypeTXT, forgedName); !ok || forged.Unpack(packed) != nil || !reports(forged) {
			t.Fatalf("with the forgery gone the laptop read %v", forged)
		}
		if !slices.ContainsFunc(internet.Resolver(worldDnsDeviceResolver).Queries(), func(query sidecartest.FakeDnsQuery) bool {
			return query.From == "laptop" && query.Name == forgedName
		}) {
			t.Fatal("the devices' resolver did not log the laptop's question")
		}

		now := time.Now()
		check(hosts.RunCheck(ctx, now))
		records := userTeamDomainCall[model.MailRecords](t, ctx, world, http.MethodGet, "/mail/records", owner.Bearer(), nil)
		recordStates := map[string]string{}
		for _, listed := range records.Domains {
			for _, record := range listed.Records {
				recordStates[record.Type+" "+record.Owner] = record.State + " " + record.Reason
			}
		}
		// the template's delegation and aliases, and the customer's MX
		for _, name := range []string{"NS ur._domainkey.", "CNAME _smtp._tls.", "CNAME mta-sts.", "CNAME _acme-challenge.mta-sts.", "MX "} {
			if state, ok := recordStates[name+domain+"."]; !ok || !strings.HasPrefix(state, "ok ") {
				t.Fatalf("the check read %s%s as %q of %v", name, domain, state, recordStates)
			}
		}
		// the zone's own mail host, whose address of each family the edges answer from the routers they probe
		for _, address := range []struct {
			rrtype uint16
			want   netip.Addr
		}{{rrtype: dns.TypeA, want: worldSettings.LbAddress}, {rrtype: dns.TypeAAAA, want: worldSettings.LbIpv6Address}} {
			key := dns.TypeToString[address.rrtype] + " mx." + apex + "."
			if state := recordStates[key]; !strings.HasPrefix(state, "ok ") {
				t.Fatalf("the check read %s as %q of %v", key, state, recordStates)
			}
			answer, err := internet.Resolver(worldDnsPublicResolver).Resolve(ctx, "mx."+apex, address.rrtype)
			if err != nil || len(answer.Answer) == 0 || !strings.HasSuffix(answer.Answer[0].String(), "\t"+address.want.String()) {
				t.Fatalf("a sender finds %s at %v: %v", key, answer, err)
			}
		}
		if findings := worldDnsFindings(hosts); len(findings) != 0 {
			t.Fatalf("a world with no fault gave %q", findings)
		}

		// each name outside a network's zone that the shared check reads, since one failure alone never alarms it
		reader := model.MailDnsReaderFor(world.dnssec.root, hosts.DnsSettings())
		reverse, err := dns.ReverseAddr(worldSettings.LbAddress.String())
		check(err)
		for _, question := range []model.MailDnsQuestion{
			{Owner: world.dnssec.root, Type: "MX", Want: "10 rpt.reports.example.", Kind: "root"},
			{Owner: reverse, Type: "PTR", Want: "o1.out.reports.example.", Kind: "root"},
			{Owner: "o1.out.reports.example.", Type: "A", Want: worldSettings.LbAddress.String(), Kind: "platform"},
			{Owner: "o1.out.reports.example.", Type: "TXT", Want: "v=spf1 a -all", Kind: "platform"},
			{Owner: world.dnssec.root + "_report._dmarc.rpt.reports.example.", Type: "TXT", Want: "v=DMARC1", Kind: "platform"},
		} {
			question.Domain = strings.TrimSuffix(world.dnssec.root, ".")
			evidence := reader.ReadMailRecord(ctx, question)
			for _, answer := range append(slices.Clone(evidence.Authorities), evidence.Validators[:]...) {
				if answer.State != "ok" {
					t.Fatalf("%s %s reads %+v", question.Owner, question.Type, evidence)
				}
			}
			if len(evidence.Authorities) == 0 {
				t.Fatalf("no name server answered %s %s", question.Owner, question.Type)
			}
			// its own names at ns1 and ns2, each over IPv4 and IPv6
			if question.Kind == "root" && question.Type == "MX" && len(evidence.Authorities) != 4 {
				t.Fatalf("%s was read at %d addresses: %+v", question.Owner, len(evidence.Authorities), evidence)
			}
		}

		alerts, err := hosts.RunMonitor(ctx, now)
		check(err)
		if len(alerts) != 0 || len(hosts.Pager().Notifications()) != 0 {
			t.Fatalf("a whole root paged: %+v", alerts)
		}
		policy := "_dmarc." + world.dnssec.root
		faults := []*sidecartest.FakeDnsFaultHandle{}
		for _, name := range []string{"ns1", "ns2"} {
			faults = append(faults, internet.Relay(name).AddFault(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultBadSignature, Name: policy}))
		}
		flush := func(owner string) {
			for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver} {
				internet.Resolver(name).Flush(owner)
			}
		}
		flush(policy)
		_, err = hosts.RunMonitor(ctx, now.Add(time.Hour))
		check(err)
		if notifications := hosts.Pager().Notifications(); len(notifications) != 1 || notifications[0].Page.Class != "mail-dns-platform" || faults[0].ActedCount()+faults[1].ActedCount() == 0 {
			t.Fatalf("a root policy that does not validate gave the pages %+v", notifications)
		}
		hosts.Pager().Acknowledge(hosts.Pager().OpenKeys()[0])
		for _, fault := range faults {
			fault.Remove()
		}
		flush(policy)
		_, err = hosts.RunMonitor(ctx, now.Add(2*time.Hour))
		check(err)
		if open := hosts.Pager().OpenKeys(); len(open) != 0 || len(hosts.Pager().Notifications()) != 1 {
			t.Fatalf("after the repair: open %v, %d pages", open, len(hosts.Pager().Notifications()))
		}

		// the next day's check finds the same in the network's own zone, where the job's alarm pages at once
		own := "_smtp._tls." + apex + "."
		// the label's prompt, and own's state in the person's records
		label := func() (string, string) {
			t.Helper()
			records := userTeamDomainCall[model.MailRecords](t, ctx, world, http.MethodGet, "/mail/records", owner.Bearer(), nil)
			for _, listed := range records.Domains {
				for _, record := range listed.Records {
					if record.Owner == own && record.Type == "TXT" {
						return listed.Prompt, record.State
					}
				}
			}
			t.Fatalf("the person's records leave out %s", own)
			return "", ""
		}
		if prompt, state := label(); state != "ok" {
			t.Fatalf("before its fault %s reads %s, and the prompt is %s", own, state, prompt)
		}
		faults = faults[:0]
		for _, name := range []string{"ns1", "ns2"} {
			faults = append(faults, internet.Relay(name).AddFault(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultBadSignature, Name: own}))
		}
		flush(own)
		check(hosts.RunCheck(ctx, now.Add(25*time.Hour)))
		alarms := hosts.Alarms()
		if !slices.ContainsFunc(alarms, func(alarm WorldDnsAlarm) bool { return alarm.Page && alarm.Reason == "hosted_dnssec" }) || faults[0].ActedCount()+faults[1].ActedCount() == 0 {
			t.Fatalf("a record of the network's that does not validate raised %+v", alarms)
		}
		if prompt, state := label(); prompt != "ours" || state != "bogus" {
			t.Fatalf("the person reads %s as %s, with the prompt %s", own, state, prompt)
		}
		_, err = hosts.RunMonitor(ctx, now.Add(25*time.Hour))
		check(err)
		if notifications := hosts.Pager().Notifications(); len(notifications) != 2 || notifications[1].Page.Class != "mail-dns-hosted-bogus" {
			t.Fatalf("a record of the network's that does not validate gave the pages %+v", notifications)
		}
		hosts.Pager().Acknowledge(hosts.Pager().OpenKeys()[0])
		for _, fault := range faults {
			fault.Remove()
		}
		flush(own)
		alarmCount := len(hosts.Alarms())
		check(hosts.RunCheck(ctx, now.Add(50*time.Hour)))
		if alarms := hosts.Alarms()[alarmCount:]; slices.ContainsFunc(alarms, func(alarm WorldDnsAlarm) bool { return alarm.Page }) {
			t.Fatalf("after the repair the check raised %+v", alarms)
		}
		if prompt, state := label(); prompt == "ours" || state != "ok" {
			t.Fatalf("after the repair the person reads %s as %s, with the prompt %s", own, state, prompt)
		}
		_, err = hosts.RunMonitor(ctx, now.Add(50*time.Hour))
		check(err)
		if open := hosts.Pager().OpenKeys(); len(open) != 0 || len(hosts.Pager().Notifications()) != 2 {
			t.Fatalf("after the repair: open %v, %d pages", open, len(hosts.Pager().Notifications()))
		}
	})
}

// What the checks of a world with no DNS fault must not have found: a page of the mail records job, any alarm of it where
// the world's routers have both families, or an answer that a validating resolver refused.
func worldDnsFindings(hosts *WorldDnsHosts) []string {
	findings := []string{}
	for _, alarm := range hosts.Alarms() {
		if alarm.Page || hosts.world.settings.LbIpv6Router {
			findings = append(findings, alarm.Reason)
		}
	}
	for _, name := range []string{worldDnsSiteResolver, worldDnsOutsideResolver, worldDnsPublicResolver} {
		for _, reason := range hosts.Internet().Resolver(name).BogusReasons() {
			findings = append(findings, name+": "+reason)
		}
	}
	return findings
}

// The retrying MTA's own check: mail to an address whose network runs no receiver stays in the MTA's queue, and once a
// receiver serves, the MTA's next attempt on its schedule delivers it under DANE, once. Production's mail records check
// reads the same receiver's TLSA right while it serves, and as coverage once it stops.
func TestE2eWorldRetryingMta(t *testing.T) {
	mailSettings := defaultWorldSmokeMailSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 1
		worldSettings.ClientsPerNetwork = 2
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		worldSettings.LbIpv6Router = true
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		hosts, err := world.StartDnsHosts(nil)
		check(err)
		networks, err := world.AddNetworks(ctx, nil)
		check(err)
		network := networks[0]
		owner, receiver := network.Owner(), network.Clients[1]
		_, err = world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(mailSettings.AclGrants...))
		check(err)
		_, err = world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate)
		check(err)
		_, err = world.InstallApprovalGate(ctx, receiver)
		check(err)
		ownerMail, err := world.StartMail(ctx, owner, false, nil)
		check(err)
		_, err = world.EnableMail(ctx, owner, ownerMail, nil)
		check(err)
		alias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "retry"})
		check(err)
		_, domain, _ := strings.Cut(alias.Address, "@")
		for _, answered := range []struct {
			name   string
			rrtype uint16
		}{{name: domain, rrtype: dns.TypeMX}, {name: "mx." + domain, rrtype: dns.TypeA}} {
			_, err = world.AwaitDnsAnswer(ctx, answered.name, answered.rrtype, func(answer *dns.Msg) bool { return dnsAnswerSigned(answer, answered.rrtype) }, nil)
			check(err)
		}

		clock := sidecartest.NewFakeClock(time.Now())
		mta := hosts.NewMta(netip.MustParseAddrPort("198.51.100.25:40025"), func(settings *sidecartest.RetryingMtaSettings) {
			settings.Clock = clock
			settings.Dane = true
		})
		const from = "news@sender.example"
		const subject = "Sent while the receiver slept"
		id := mta.Submit(from, []string{alias.Address}, worldMailMessageBytes(from, alias.Address, subject, "retry-1@sender.example", "hello"))[0]
		mta.RunDue(ctx)
		if mail := mta.Mail(id); mail.State != sidecartest.RetryingMtaQueued || len(mail.Attempts) != 1 || mail.Attempts[0].MxHost != "mx."+domain {
			t.Fatalf("with no receiver the message is %s after %+v", mail.State, mail.Attempts)
		}
		if count := mta.RunDue(ctx); count != 0 {
			t.Fatalf("the MTA tried %d messages before their time", count)
		}

		receiverMail, err := world.StartMail(ctx, receiver, true, nil)
		check(err)
		check(awaitMailAliases(ctx, receiver, receiverMail, []string{alias.Address}, DefaultWorldMailSettings()))
		_, err = world.AwaitMailReceiver(ctx, receiver, receiverMail, nil)
		check(err)
		key, err := receiver.Sidecar().TlsDeviceKey()
		check(err)
		spkiSha256 := key.SpkiSha256()
		_, err = world.AwaitMailDns(ctx, domain, [][]byte{spkiSha256[:]}, nil)
		check(err)
		hosts.Internet().Resolver(worldDnsPublicResolver).Flush("_25._tcp.mx." + domain)
		// a day of the MTA's schedule at most: the block may still be learning the new receiver at its first retry
		for start := clock.Now(); clock.Now().Sub(start) < 24*time.Hour; {
			next, queued := mta.NextTime()
			if !queued {
				break
			}
			clock.Advance(next.Sub(clock.Now()))
			mta.RunDue(ctx)
		}
		mail := mta.Mail(id)
		last := mail.Attempts[len(mail.Attempts)-1]
		if mail.State != sidecartest.RetryingMtaDelivered || !last.Tls || !last.TlsVerified {
			t.Fatalf("the awake receiver left the message %s after %+v", mail.State, mail.Attempts)
		}
		_, err = world.AwaitMailMessage(ctx, owner, ownerMail, subject, nil, DefaultWorldMailSettings())
		check(err)
		inbox, err := ownerMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 10})
		listed := 0
		if err == nil && inbox != nil {
			listed = len(inbox.Entries)
		}
		if listed != 1 {
			t.Fatalf("the inbox lists %d messages of one: %v", listed, err)
		}

		// production's check makes a sender's handshake with the same receiver, whose TLSA names the key it serves:
		// all DANE asks of a certificate the receiver made itself
		reader := model.MailDnsReaderFor(world.dnssec.root, hosts.DnsSettings())
		tlsa := model.MailDnsQuestion{Domain: domain, Kind: "label", Owner: "_25._tcp.mx." + domain + ".", Type: "TLSA", Want: fmt.Sprintf("3 1 1 %X", spkiSha256[:])}
		handshake := func() model.MailDnsObservation {
			t.Helper()
			evidence := reader.ReadMailRecord(ctx, tlsa)
			if len(evidence.Authorities) == 0 {
				t.Fatalf("no name server answered %s", tlsa.Owner)
			}
			return evidence.Authorities[0]
		}
		if found := handshake(); found.State != "ok" || found.Reason != "" {
			t.Fatalf("the check read the awake receiver's TLSA as %+v", found)
		}
		// the receiver stops, the router closes the handshake, and Check now reads coverage rather than a fault
		receiverMail.Close()
		for found := handshake(); found.State != "ok" || found.Reason != "no_receiver"; found = handshake() {
			select {
			case <-ctx.Done():
				t.Fatalf("the check still read the stopped receiver's TLSA as %+v", found)
			case <-time.After(DefaultWorldMailSettings().RetryInterval):
			}
		}
		userTeamDomainCall[model.MailRecords](t, ctx, world, http.MethodPost, "/mail/records/check", owner.Bearer(), nil)
		check(hosts.RunCheck(ctx, time.Now()))
		if findings := worldDnsFindings(hosts); len(findings) != 0 {
			t.Fatalf("a world with no DNS fault gave %q", findings)
		}
		records := userTeamDomainCall[model.MailRecords](t, ctx, world, http.MethodGet, "/mail/records", owner.Bearer(), nil)
		read := ""
		for _, listed := range records.Domains {
			for _, record := range listed.Records {
				if record.Type == tlsa.Type && record.Owner == tlsa.Owner {
					read = record.State + " " + record.Reason
				}
			}
		}
		if read != "by_design no_receiver" {
			t.Fatalf("with the receiver stopped Check now read the TLSA as %q", read)
		}
	})
}

// The job's alarms reach the rota as production's do, from the taskworker's log line: the breaker and a record that
// does not validate each page once however often they are logged, and a warning pages no one.
func TestWorldDnsAlarmsPage(t *testing.T) {
	world := &World{t: t}
	hosts := &WorldDnsHosts{world: world, settings: DefaultWorldDnsHostsSettings(), clock: sidecar.RealClock{}}
	hosts.startPager()
	defer func() {
		for _, undo := range slices.Backward(world.closes) {
			undo()
		}
	}()
	// the shared names need a world's dns API, and TestE2eWorldDnsHosts reads them
	hosts.signals = []monitor.Signal{monitor.NewLogErrorsSignal()}
	now := time.Now()
	run := func(alarms ...WorldDnsAlarm) int {
		t.Helper()
		hosts.alarms = append(hosts.alarms, alarms...)
		if _, err := hosts.RunMonitor(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		return len(hosts.Pager().Notifications())
	}
	if count := run(WorldDnsAlarm{At: now, Reason: "network_repair_failed"}); count != 0 {
		t.Fatalf("a warning paged %d times", count)
	}
	breaker := WorldDnsAlarm{At: now, Reason: "repair_breaker _smtp._tls.TXT 60", Page: true}
	if count := run(breaker, breaker); count != 1 {
		t.Fatalf("the breaker paged %d times", count)
	}
	if count := run(breaker); count != 1 || len(hosts.Pager().OpenKeys()) != 1 {
		t.Fatalf("the breaker's page repeated or closed: %d pages, open %v", count, hosts.Pager().OpenKeys())
	}
	if count := run(); count != 1 || len(hosts.Pager().OpenKeys()) != 0 {
		t.Fatalf("a quiet log left %v open after %d pages", hosts.Pager().OpenKeys(), count)
	}
	bogus := WorldDnsAlarm{At: now, Reason: "hosted_dnssec", Page: true}
	if count := run(bogus, bogus); count != 2 || len(hosts.Pager().OpenKeys()) != 1 {
		t.Fatalf("records that do not validate paged %d times, open %v", count-1, hosts.Pager().OpenKeys())
	}
	if count := run(); count != 2 || len(hosts.Pager().OpenKeys()) != 0 {
		t.Fatalf("a quiet log left %v open after %d pages", hosts.Pager().OpenKeys(), count)
	}

	// a shared clock a month back pages at the hour it passes, and the second person when the first is silent
	clock := sidecartest.NewCaseClock(nil, nil).Skewed("dns", -30*24*time.Hour)
	if err := clock.Every("monitor", time.Hour, func(ctx context.Context, at time.Time) error {
		_, err := hosts.RunMonitor(ctx, at)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hosts.alarms = append(hosts.alarms, WorldDnsAlarm{At: clock.Now(), Reason: "repair_breaker _smtp._tls.TXT 60", Page: true})
	if err := clock.Advance(t.Context(), 29*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	notifications := hosts.Pager().Notifications()
	if len(notifications) != 4 || time.Since(notifications[2].Time) < 29*24*time.Hour || notifications[3].Person != pager.FakeSecondPerson ||
		notifications[3].Time.Sub(notifications[2].Time) != hosts.settings.PagerEscalateAfter || len(hosts.Pager().OpenKeys()) != 0 {
		t.Fatalf("the month's pages are %+v", notifications)
	}
}
