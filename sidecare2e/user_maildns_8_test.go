//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-8: what Burner settings show of a network's mail records on each device, and who can fix what.

package sidecare2e

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	maildns8Laptop = "sam-laptop"
	maildns8Domain = "acme.example"
	// How long an app waits for its records when it opens them.
	maildns8Open = 10 * time.Second
	// How old the last check is when Sam opens his records at the end.
	maildns8Age = 2 * time.Hour
)

// MAILDNS-8 (INTEGRATION.md section 7.14). What Burner settings show for the network's mail records: nothing to do
// while all is set, the device that alone can put a key back, checking while that takes effect, one fix on the device
// that can make it, who can fix it for a member who may not, and URnetwork's own fault. The prompt is one for the
// network: a fix on the laptop clears it on the phone too.
func TestE2eUserMaildns8(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-8", "hosted", "store")
	closing := newCaseClose(t, "MAILDNS-8", nil)
	requireUserSdkFixture(t)
	closing.leaveOut("the case sends one message, which the shop takes once", sidecartest.CaseCheckOnce)
	closing.leaveOut("reading and fixing records moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("a record's fix is in the network's admin log, not a device's record", sidecartest.CaseCheckRecord)
	// step 6: the name of each of the two networks that includes it, in each of two checks
	if err := closing.Surprises().Expect("the page for a shared name that does not validate", sidecartest.CaseSurpriseError, `\[maildns\] hosted_dnssec$`, 4, 4); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockSmtpedge, WorldBlockMxedge)
		world := fix.world
		defer world.Close()
		defer fix.space.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		fix.expectZoneAlarm(t)
		sam := fix.open(ctx, t, "sam", false, nil)
		sam.nameLaptop(ctx, t, maildns8Laptop)
		phone := sam.openPhone(ctx, t, nil)
		defer phone.close(t)
		// the laptop makes its key for the domain when it first signs under it
		sam.send(ctx, t, "The first of the autumn letters")
		selector := sam.selector(ctx, t, sam.domain)
		fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		acme := openMaildns8Acme(ctx, t, fix)
		samId, acmeId := sam.network.NetworkId, acme.team.NetworkId
		fix.begin(ctx, t, samId, acmeId)
		// a record that a first look misses may still be on its way
		if prompts := maildnsFixDeskPrompts(acme.read(ctx, t, "ana")); len(prompts) != 0 {
			t.Errorf("after her domain's first checks Ana is prompted with %v", prompts)
		}

		// what Sam's phone shows, held to one action at most and to what its prompt may say
		onPhone := func(want string) *sdk.SidecarMailDomain {
			t.Helper()
			records := fix.screen(ctx, t, "phone", phone.app)
			section := maildnsFixDomain(t, records, sam.domain)
			if section.Prompt != want || records.ShowPrompt != (want != "hidden") {
				t.Errorf("Sam's phone prompts %q with a line on Burner's home %t, not %q", section.Prompt, records.ShowPrompt, want)
			}
			if records.Fixes.Len() != 0 || records.CanApply || maildnsFixActions(section) != 0 {
				t.Errorf("Sam's phone, which holds no key, offers %d fixes at %q", records.Fixes.Len(), section.Prompt)
			}
			return section
		}
		onLaptop := func(want string) *sidecar.MailDomain {
			t.Helper()
			records := fix.desk(ctx, t, "laptop", sam.client, "read", "")
			section := maildnsFixDeskDomain(t, records, sam.domain)
			if section.Prompt != want || len(maildnsFixDeskPrompts(records)) > 1 {
				t.Errorf("Sam's laptop prompts %v, not %q", maildnsFixDeskPrompts(records), want)
			}
			return section
		}

		// 1. Every record is set: the time of the check, and nothing on Burner's home.
		section := onPhone("hidden")
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Fatalf("Sam's records before any fault: %v", err)
		}
		if !time.UnixMilli(section.Checked).Equal(fix.lastCheck.Truncate(time.Millisecond)) {
			t.Errorf("Sam's records were checked at %v, and the phone says %v", fix.lastCheck, time.UnixMilli(section.Checked))
		}
		onLaptop("hidden")

		// 2. The laptop sleeps, and its key is gone from the zone: the phone names the laptop, and offers nothing.
		sam.sleep(ctx, t, false, func() {
			sam.fault(ctx, t, selector.Owner, dns.TypeTXT)
			fix.awaitServed(ctx, t, selector.Owner, "")
			fix.checkAfter(ctx, t, maildnsFixRetry, samId)
			onPhone("hidden")
			fix.checkAfter(ctx, t, maildnsFixRetry, samId)
			if section := onPhone("another_device"); section.Device != maildns8Laptop {
				t.Errorf("the phone names %q for the key only %s holds", section.Device, maildns8Laptop)
			} else if row := maildnsFixRecord(section, selector.Owner, "TXT"); row == nil || row.State != "missing" || row.Want != selector.Value || row.Have != "" {
				t.Errorf("the missing key reads %+v", row)
			}
			if values, _ := maildnsFixRow(ctx, t, samId, selector.Owner, dns.TypeTXT); values != nil {
				t.Error("while the laptop slept something else posted its key")
			}
		})

		// 3. The laptop wakes and posts its key by itself: checking, and after the next check nothing.
		fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		if row := maildnsFixRecord(onPhone("checking"), selector.Owner, "TXT"); row == nil || row.FixedBy != "device" {
			t.Errorf("the key the laptop posted again reads %+v", row)
		}
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		onPhone("hidden")
		onLaptop("hidden")

		if run.Chaos {
			// the dns edge restarts, and serves the same record once it has read the zone again
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		}

		// 4. Another key stands at the laptop's selector: one record needs a fix, on the laptop alone. Its fix clears the
		// prompt on both.
		other := maildnsFixOtherKey(t)
		sam.fault(ctx, t, selector.Owner, dns.TypeTXT, maildnsFixTxt(other))
		fix.awaitServed(ctx, t, selector.Owner, other)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		planted := onLaptop("fix")
		wrong := maildnsFixDeskRecord(planted, selector.Owner, "TXT")
		if wrong == nil || wrong.State != "wrong" || wrong.Have != other || wrong.Want != selector.Value || wrong.Replacement == "" {
			t.Fatalf("the planted key reads %+v", wrong)
		}
		for _, row := range planted.Records {
			if row != wrong && row.State != "ok" && row.State != "by_design" && row.State != "note" {
				t.Errorf("with one key planted %s %s reads %s", row.Owner, row.Type, row.State)
			}
		}
		if section := onPhone("another_device"); section.Device != maildns8Laptop {
			t.Errorf("the phone names %q for the key planted at %s's selector", section.Device, maildns8Laptop)
		}
		fix.desk(ctx, t, "laptop", sam.client, "replace", wrong.Replacement)
		fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		onPhone("checking")
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		onPhone("hidden")
		onLaptop("hidden")

		// 5. A record is missing at acme's own DNS host: Ana and Ben can fix it, and Cleo sees that they can.
		fix.checkAfter(ctx, t, maildnsFixRetry, acmeId)
		ana := acme.read(ctx, t, "ana")
		section5 := maildnsFixDeskDomain(t, ana, maildns8Domain)
		missing := maildnsFixDeskRecord(section5, "_smtp._tls."+maildns8Domain, "CNAME")
		if section5.Prompt != "fix" || len(ana.Fixes) != 1 || missing == nil || missing.State != "missing" || missing.Want == "" ||
			!strings.HasPrefix(ana.Fixes[0], missing.Owner+" ") {
			t.Fatalf("Ana's records prompt %v with the fixes %q, and the missing one reads %+v", maildnsFixDeskPrompts(ana), ana.Fixes, missing)
		}
		ben := userTeamDomainCall[sidecar.MailRecords](t, ctx, world, http.MethodGet, "/mail/records", acme.ben.Devices()[0].Bearer(), nil)
		if section := maildnsFixDeskDomain(t, ben, maildns8Domain); section.Prompt != "fix" || len(ben.Fixes) != 1 {
			t.Errorf("Ben, an admin, is prompted %q with the fixes %q", section.Prompt, ben.Fixes)
		}
		cleo := acme.read(ctx, t, "cleo")
		if section := maildnsFixDeskDomain(t, cleo, maildns8Domain); section.Prompt != "ask_admin" || len(cleo.Fixes) != 0 || cleo.Preview != "" || section.Device != "" {
			t.Errorf("Cleo, a member, is prompted %q with the fixes %q", section.Prompt, cleo.Fixes)
		}
		closing.Screens().Says("ana", "Burner settings' mail records", missing.Owner, "fix")
		closing.Screens().Says("cleo", "Burner settings' mail records", missing.Owner, "ask_admin")
		if _, err := acme.mail["cleo"].MailRecords(ctx, &sidecar.MailRecordsRequest{Action: "apply", Preview: ana.Preview}); err == nil {
			t.Error("Cleo applied the fix Ana was shown")
		}
		roles, err := worldNetworkMemberRoles(ctx, acmeId)
		if err != nil {
			t.Fatal(err)
		}
		fixers := map[server.Id]string{}
		for memberId, role := range roles {
			if role == string(model.NetworkMemberRoleOwner) || role == string(model.NetworkMemberRoleAdmin) {
				fixers[memberId] = role
			}
		}
		if !maps.Equal(fixers, map[server.Id]string{
			server.Id(acme.team.Owner.MemberId): string(model.NetworkMemberRoleOwner), server.Id(acme.ben.MemberId): string(model.NetworkMemberRoleAdmin),
		}) {
			t.Errorf("Cleo's screen names the members %v as who can fix it", fixers)
		}
		addUserTierPlanRecord(t, fix.hosts, maildns8Domain, missing.Owner, missing.Type, missing.Want)
		fix.flush(missing.Owner)
		fix.checkAfter(ctx, t, maildnsFixRetry, acmeId)
		for _, person := range []string{"ana", "cleo"} {
			if prompts := maildnsFixDeskPrompts(acme.read(ctx, t, person)); len(prompts) != 0 {
				t.Errorf("with the record added at the host %s is prompted with %v", person, prompts)
			}
		}

		// 6. The shared SPF name every network's bounce domain includes stops validating: URnetwork's problem, for
		// everyone, with nothing to do.
		shared := "_spf." + dns.Fqdn(world.dnssec.root)
		faults := []*sidecartest.FakeDnsFaultHandle{}
		for _, name := range []string{"ns1", "ns2"} {
			faults = append(faults, fix.hosts.Internet().Relay(name).AddFault(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultBadSignature, Name: shared}))
		}
		fix.flush(shared)
		for range 2 {
			fix.checkAfter(ctx, t, maildnsFixRetry, samId, acmeId)
		}
		if faults[0].ActedCount()+faults[1].ActedCount() == 0 {
			t.Error("no check asked for the shared name")
		}
		onPhone("ours")
		onLaptop("ours")
		for _, person := range []string{"ana", "cleo"} {
			records := acme.read(ctx, t, person)
			if prompt := maildnsFixDeskDomain(t, records, acme.domain).Prompt; prompt != "ours" || len(records.Fixes) != 0 || records.Preview != "" {
				t.Errorf("a shared name's fault prompts %s with %q and the fixes %q", person, prompt, records.Fixes)
			}
			for domain, prompt := range maildnsFixDeskPrompts(records) {
				if prompt != "ours" {
					t.Errorf("a shared name's fault prompts %s with %q at %s", person, prompt, domain)
				}
			}
		}
		if _, err := fix.hosts.RunMonitor(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if pages := fix.hosts.Pager().Notifications(); len(pages) == 0 {
			t.Error("the shared name's fault paged nobody")
		}
		for _, fault := range faults {
			fault.Remove()
		}
		fix.flush(shared)

		// The last check was two hours ago. Opening the records answers at once with it and asks for a new one, which a
		// second look within its ten minutes does not.
		fix.check(ctx, t, time.Now().Add(-maildns8Age), samId, acmeId)
		onLaptop("hidden")
		if section := onPhone("hidden"); time.UnixMilli(section.Checked).After(time.Now().Add(-maildns8Age)) {
			t.Errorf("the phone says the records were checked at %v", time.UnixMilli(section.Checked))
		}
		opened := time.Now()
		records := maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { phone.app.GetMail().GetMailRecords(true, callback) })
		if took := time.Since(opened); took > maildns8Open {
			t.Errorf("the phone's records took %v to open", took)
		}
		if section := maildnsFixDomain(t, records, sam.domain); !records.Ok || section.Checked != fix.lastCheck.UnixMilli() {
			t.Errorf("while the check ran the phone showed one of %v, and the last was at %v", time.UnixMilli(section.Checked), fix.lastCheck)
		}
		due := func() time.Time {
			return maildnsFixRead[time.Time](ctx, t, `SELECT mail_records_due FROM network_dns_zone WHERE network_id = $1`, samId)
		}
		if at := due(); at.Before(opened.Add(-time.Second)) || at.After(time.Now()) {
			t.Fatalf("opening the records asked for a check at %v, and it is %v", at, opened)
		}
		if err := fix.hosts.RunCheck(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		if section := onPhone("hidden"); time.UnixMilli(section.Checked).Before(opened.Truncate(time.Millisecond)) {
			t.Errorf("after the check the phone still says %v", time.UnixMilli(section.Checked))
		}
		next := due()
		maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { phone.app.GetMail().GetMailRecords(true, callback) })
		if at := due(); !at.Equal(next) || at.Before(time.Now()) {
			t.Errorf("opening records checked a moment ago moved their next check from %v to %v", next, at)
		}
		closing.Screens().Says("phone", "Burner settings' mail records", "another_device", maildns8Laptop, "checking", "ours")
		closing.Screens().Says("laptop", "Burner settings' mail records", selector.Owner, "fix")
		run.Complete()
		closing.finish(ctx, t)
	})
}

// Acme: Ana's Team with Ben as an admin and Cleo as a member, its mail on, and its own domain at a DNS host that takes
// no request from URnetwork, one record still missing there.
type maildns8Acme struct {
	fix  *maildnsFix
	team *WorldTeam
	ben  *WorldTeamMember
	// Ana's and Cleo's laptops' mail
	mail map[string]*sidecar.MailClient
	// the network's own mail domain
	domain string
}

// Makes Acme with its people, their mail and its domain, whose report record is still missing.
func openMaildns8Acme(ctx context.Context, t testing.TB, fix *maildnsFix) *maildns8Acme {
	t.Helper()
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	world := fix.world
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme-team", 1, []string{"mail"}
	settings.Grants = fix.smoke.AclGrants
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	check("open Ana's team", err)
	laptop := team.Owner.Devices()[0]
	self := &maildns8Acme{fix: fix, team: team, mail: map[string]*sidecar.MailClient{}}
	enable := func(person string, device *sidecart3.T3Device) {
		t.Helper()
		client, err := world.StartMail(ctx, device, false, fix.smoke.Mail)
		check("start "+person+"'s mail", err)
		_, err = world.EnableMail(ctx, device, client, fix.smoke.Mail)
		check("turn "+person+"'s mail on", err)
		self.mail[person] = client
	}
	enable("ana", laptop)
	zone, err := worldDeviceZone(ctx, laptop)
	check("read acme's zone", err)
	self.domain = zone.Label + "." + strings.TrimSuffix(zone.Root, ".")

	members := map[string]*WorldTeamMember{}
	for _, join := range []struct {
		name string
		role bridge.MemberRole
	}{
		{name: "ben", role: bridge.MemberRole_MEMBER_ROLE_ADMIN},
		{name: "cleo", role: bridge.MemberRole_MEMBER_ROLE_MEMBER},
	} {
		person, err := world.NewPerson(ctx, join.name)
		check(join.name, err)
		invite, err := team.Invite(ctx, team.Owner, laptop, person.Email, join.role)
		check("invite "+join.name, err)
		member, err := team.Accept(ctx, person, invite)
		check(join.name+" accepts", err)
		_, err = team.AdmitMember(ctx, laptop, member)
		check("admit "+join.name, err)
		// an invite lets the first device of a member in, and none of an admin's: the role comes after it (DESIGN §7.5)
		_, err = team.AddMemberDevices(ctx, member, invite, 1)
		check(join.name+"'s laptop", err)
		if join.role == bridge.MemberRole_MEMBER_ROLE_ADMIN {
			_, err = team.SetAdmins(ctx, laptop, []*WorldTeamMember{member})
			check("make "+join.name+" an admin", err)
			check(join.name+"'s role", team.AwaitServerRole(ctx, member, model.NetworkMemberRoleAdmin))
		}
		members[join.name] = member
	}
	self.ben = members["ben"]
	enable("cleo", members["cleo"].Devices()[0])

	check("verify acme's domain", fix.hosts.AddVerifiedDomain(ctx, team.Owner.Root, maildns8Domain, WorldDnsHostPlain, sidecartest.FakeDnsHostZoneSettings{Signed: true}))
	copyUserTierPlanRecords(t, ctx, world, fix.hosts, team.Owner.Root, maildns8Domain, "CNAME _smtp._tls."+dns.Fqdn(maildns8Domain))
	// its mail comes to acme's receivers under a policy of Ana's own, so the record she left out is her only fix
	addUserTierPlanRecord(t, fix.hosts, maildns8Domain, "@", "MX", "10 mx."+dns.Fqdn(self.domain))
	addUserTierPlanRecord(t, fix.hosts, maildns8Domain, "_dmarc", "TXT", "v=DMARC1; p=quarantine; adkim=s")
	// verified before the case's first check, which is a day and a half ago
	if maildnsFixSql(ctx, t, `UPDATE network_domain SET verify_time = verify_time - interval '3 days' WHERE network_id = $1 AND domain = $2`, team.NetworkId, maildns8Domain) != 1 {
		t.Fatal("acme's domain is not verified")
	}
	return self
}

// Acme's records on person's laptop.
func (self *maildns8Acme) read(ctx context.Context, t testing.TB, person string) *sidecar.MailRecords {
	t.Helper()
	return self.fix.desk(ctx, t, person, self.mail[person], "read", "")
}
