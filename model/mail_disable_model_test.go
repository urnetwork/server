//go:build sidecar_pending

package model

// POST /mail/disable's and POST /mail/enable-again's writes (mail_route_model.go's DisableMail and EnableMailAgain;
// owner decisions 1166, 1257) on a private database and Redis: off takes the network's mail_network row, its MX, its
// routes and its direct MX in one transaction and is remembered, so no device turns mail on; on again brings the same
// receiver, its TLSA and the sender's selector back with no device doing anything; only a person who is the owner or a
// Team admin may do either; a repeat of a one-command token never undoes what was done since; a suspended zone refuses
// it whole; and however an enable, a disable, an enable again and a direct MX's naming interleave, the row, the zone
// and the routes agree.

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The owner of record's own sign-in to its personal network.
func testMailOwnerSession(t testing.TB, ctx context.Context, networkId server.Id) *session.ClientSession {
	t.Helper()
	var userId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&userId))
	})
	ownerSession := session.NewLocalClientSession(ctx, "192.0.2.40:1", session.NewByJwt(networkId, userId, "owner", false, false))
	t.Cleanup(ownerSession.Cancel)
	return ownerSession
}

// The values of recordType the zone holds at owner.
func testMailZoneValues(ctx context.Context, root string, networkId server.Id, owner string, recordType uint16) []string {
	values := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, row := range getDnsZoneRowsInTx(ctx, conn, root, networkId) {
			if row.set.Owner == owner && row.set.Type == recordType {
				values = append(values, row.set.Rdata...)
			}
		}
	})
	return values
}

// Whether mail is on in the network's row, its zone and its route: all or none.
func testMailIsOn(t testing.TB, ctx context.Context, root string, networkId server.Id, apex string) (on bool) {
	t.Helper()
	row := GetMailNetwork(ctx, networkId) != nil
	mx := testMailZoneValues(ctx, root, networkId, apex, dns.TypeMX)
	route := testMailRoute(t, ctx, strings.TrimSuffix(apex, "."+root)) != nil
	switch {
	case row && route && slices.Equal(mx, []string{"10 mx." + apex}):
		return true
	case !row && !route && slices.Equal(mx, []string{"0 ."}):
		return false
	}
	t.Fatalf("mail is half on: row %t, mx %v, route %t", row, mx, route)
	return false
}

// Mail is off by an Owner's or Admin's act: a device's POST /mail/enable is refused with its code and changes nothing,
// and the status says since when.
func requireMailStaysOff(t testing.TB, ctx context.Context, root string, networkId server.Id, apex string) {
	t.Helper()
	serial := testDnsRootSerial(t, ctx, root)
	mailNetwork, err := EnableMail(ctx, networkId, root)
	if mailNetwork != nil || !errors.Is(err, ErrMailTurnedOff) {
		t.Fatalf("a device turned on mail that an Owner or Admin turned off: %+v, %v", mailNetwork, err)
	}
	if testMailIsOn(t, ctx, root, networkId, apex) || testDnsRootSerial(t, ctx, root) != serial {
		t.Fatal("a refused enable changed something")
	}
	if status, err := GetMailStatus(ctx, networkId); err != nil || status.Enabled || status.TurnedOffTime == 0 {
		t.Fatalf("status with mail turned off: %+v, %v", status, err)
	}
}

// The network's remembered off, its person nil where nobody stands in it; false for none.
func testMailOffRow(ctx context.Context, networkId server.Id) (userId *server.Id, found bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT user_id FROM mail_network_off WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&userId))
				found = true
			}
		})
	})
	return
}

func TestMailDisableAndOnAgainReceivesAsBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		label := strings.TrimSuffix(apex, "."+root)
		owner := testMailOwnerSession(t, ctx, networkId)

		// never on: nothing to turn off, and nothing recorded
		if disabled, err := DisableMail(owner, root); err != nil || disabled {
			t.Fatalf("mail that was never on: %t, %v", disabled, err)
		}
		if _, found := testMailOffRow(ctx, networkId); found {
			t.Fatal("mail that was never on is remembered as turned off")
		}
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		first := GetMailNetwork(ctx, networkId)
		receiver := newTestDnsReceiver(t, ctx, networkId)
		if _, err := receiver.post(t, ctx, networkId, root, label, receiver.spki); err != nil {
			t.Fatal(err)
		}
		if _, err := testDkimWrite(ctx, DnsPutDkimSelectorInTx, &DnsDkimSelector{
			Root: root, NetworkId: networkId, Selector: "s20261224a", Value: testDkimValue(392), SidecarId: &receiver.sidecarId,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ProjectMailRoutes(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		receives := func() bool {
			route := testMailRoute(t, ctx, label)
			return testMailIsOn(t, ctx, root, networkId, apex) && slices.Equal(route.ReceiverSidecarIds, []server.Id{receiver.sidecarId})
		}
		deviceRecordsStand := func() bool {
			return testDnsTlsaHolds(testDnsTlsaValues(t, ctx, root, networkId, apex), receiver.spki) &&
				len(testMailZoneValues(ctx, root, networkId, "s20261224a._domainkey."+apex, dns.TypeTXT)) == 1
		}
		if !receives() || !deviceRecordsStand() {
			t.Fatal("the network doesn't receive before mail is turned off")
		}

		if disabled, err := DisableMail(owner, root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		if testMailIsOn(t, ctx, root, networkId, apex) {
			t.Fatal("mail is still on")
		}
		if spf := testMailZoneValues(ctx, root, networkId, apex, dns.TypeTXT); !slices.Contains(spf, `"v=spf1 -all"`) || len(testMailZoneValues(ctx, root, networkId, "_dmarc."+apex, dns.TypeTXT)) != 1 {
			t.Errorf("the addresses can be faked with mail off: %v", spf)
		}
		for _, recordType := range []uint16{dns.TypeA, dns.TypeAAAA} {
			if values := testMailZoneValues(ctx, root, networkId, "mx."+apex, recordType); len(values) != 0 {
				t.Errorf("mx still answers %v", values)
			}
		}
		if !deviceRecordsStand() {
			t.Error("a device's own key left dns with mail off")
		}
		requireMailStaysOff(t, ctx, root, networkId, apex)
		if userId, found := testMailOffRow(ctx, networkId); !found || userId == nil || *userId != owner.ByJwt.UserId {
			t.Fatalf("who turned mail off: %v, %t", userId, found)
		}
		if facts, err := GetSmtpGateFacts(ctx, networkId, root); err != nil || !facts.MailEnableTime.IsZero() {
			t.Fatalf("the send gate still counts mail as on: %+v, %v", facts, err)
		}
		if count := testAdminEventCount(ctx, networkId, AdminEventActionMailDisable); count != 1 {
			t.Errorf("%d admin events", count)
		}

		// off again changes nothing and records nothing
		serial := testDnsRootSerial(t, ctx, root)
		if disabled, err := DisableMail(owner, root); err != nil || disabled {
			t.Fatalf("disable again: %t, %v", disabled, err)
		}
		if after := testDnsRootSerial(t, ctx, root); after != serial || testAdminEventCount(ctx, networkId, AdminEventActionMailDisable) != 1 {
			t.Error("turning mail off twice wrote twice")
		}

		// on again: the same receiver, with no call of its own
		enabled, err := EnableMailAgain(owner, root)
		if err != nil {
			t.Fatal(err)
		}
		if !receives() || !deviceRecordsStand() {
			t.Fatal("the same receiver doesn't receive once mail is on again")
		}
		if again := GetMailNetwork(ctx, networkId); !first.CreateTime.Before(again.CreateTime) {
			t.Error("the 24 hours before sending don't start again")
		} else if !enabled.CreateTime.Equal(again.CreateTime) {
			t.Errorf("on again since %v, answered %v", again.CreateTime, enabled.CreateTime)
		}
		if _, found := testMailOffRow(ctx, networkId); found {
			t.Error("the off outlives the act that took it back")
		}
		if status, err := GetMailStatus(ctx, networkId); err != nil || !status.Enabled || status.TurnedOffTime != 0 {
			t.Errorf("status with mail on again: %+v, %v", status, err)
		}
		// a device's own enable finds mail on, as before the off, and neither it nor a second act restarts the 24 hours
		for _, enable := range []func() (*MailNetwork, error){
			func() (*MailNetwork, error) { return EnableMail(ctx, networkId, root) },
			func() (*MailNetwork, error) { return EnableMailAgain(owner, root) },
		} {
			if mailNetwork, err := enable(); err != nil || !mailNetwork.CreateTime.Equal(enabled.CreateTime) {
				t.Errorf("enable once mail is on: %+v, %v", mailNetwork, err)
			}
		}
		if count := testAdminEventCount(ctx, networkId, AdminEventActionMailEnable); count != 1 {
			t.Errorf("%d admin events for mail on again", count)
		}
	})
}

// Mail that is off is refused at once wherever the zone gives a name an address, since a sender that finds no MX tries
// the address itself and keeps the mail for days (RFC 5321 §5.1): each such name answers the null MX, and SPF and DMARC
// let nobody send as it. A network that never turned mail on answers the same, off again leaves exactly those rows,
// and on again exactly the rows mail had.
func TestMailDisablePublishesTheRowsOfANetworkWithoutMail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestDnsRecordsWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		if _, err := DnsSyncEdgeRecords(ctx, world.networkId, world.root, true, true); err != nil {
			t.Fatal(err)
		}
		// a host with a row of its own, and a burner that replies, whose label holds its key: neither reaches *
		if _, err := DnsWrite(ctx, &DnsWriteArgs{Root: world.root, NetworkId: world.networkId, Upserts: []dnsservice.DnsRecordSet{testDnsTxt("web."+world.apex, "site")}}); err != nil {
			t.Fatal(err)
		}
		if _, err := testDkimWrite(ctx, DnsPutBurnerSelectorInTx, &DnsDkimSelector{
			Root: world.root, NetworkId: world.networkId, Selector: "s1", BurnerLabel: "maple-1234", Value: testDkimValue(64),
		}); err != nil {
			t.Fatal(err)
		}
		names := []string{world.apex, "web." + world.apex, "maple-1234." + world.apex, "cedar-0042." + world.apex, "mx." + world.apex, "b." + world.apex, "mta-sts." + world.apex}
		requireRefused := func(when string) {
			t.Helper()
			view, healthy := world.view(t, ctx)
			for _, name := range names {
				if _, addresses := testDnsViewAnswer(t, view, healthy, name, dns.TypeA); len(addresses) == 0 {
					t.Errorf("%s: %s has no address, so it proves nothing here", when, name)
				}
				requireDnsViewAnswer(t, view, healthy, name, dns.TypeMX, dns.RcodeSuccess, "0 .")
				if name != "web."+world.apex {
					requireDnsViewAnswer(t, view, healthy, name, dns.TypeTXT, dns.RcodeSuccess, `"v=spf1 -all"`)
				}
			}
			_, dmarc := testDnsViewAnswer(t, view, healthy, "_dmarc."+world.apex, dns.TypeTXT)
			if len(dmarc) != 1 || !strings.HasPrefix(dmarc[0], `"`+dnsDmarcPolicy) {
				t.Errorf("%s: _dmarc answers %v", when, dmarc)
			}
		}
		requireRefused("never on")
		never := testDnsSnapshotRows(t, ctx, world.root)

		if _, err := EnableMail(ctx, world.networkId, world.root); err != nil {
			t.Fatal(err)
		}
		view, healthy := world.view(t, ctx)
		for _, name := range []string{world.apex, "web." + world.apex, "maple-1234." + world.apex, "cedar-0042." + world.apex, "b." + world.apex} {
			requireDnsViewAnswer(t, view, healthy, name, dns.TypeMX, dns.RcodeSuccess, "10 mx."+world.apex)
		}
		on := testDnsSnapshotRows(t, ctx, world.root)

		owner := testMailOwnerSession(t, ctx, world.networkId)
		if disabled, err := DisableMail(owner, world.root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		requireRefused("off")
		if off := testDnsSnapshotRows(t, ctx, world.root); !reflect.DeepEqual(off, never) {
			t.Errorf("off holds other rows than a network that never turned mail on:\n%v\nwant\n%v", testMailRowLines(off), testMailRowLines(never))
		}
		if _, err := EnableMailAgain(owner, world.root); err != nil {
			t.Fatal(err)
		}
		if again := testDnsSnapshotRows(t, ctx, world.root); !reflect.DeepEqual(again, on) {
			t.Errorf("on again holds other rows than before:\n%v\nwant\n%v", testMailRowLines(again), testMailRowLines(on))
		}
	})
}

func testMailRowLines(rows map[dnsservice.DnsRecordKey]dnsservice.DnsRecordSet) string {
	return strings.Join(dnsSystemRecordLines(slices.Collect(maps.Values(rows))), "\n")
}

// Only a person, for off and for on again: the owner of a personal network, or a Team's Owner or Admin. Every refused
// caller changes nothing.
func TestMailDisableIsAnAdminsOwnAct(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		personalId, personalApex := testDnsNetwork(t, ctx, root)
		teamId, ownerOfRecordId := newTestSignInTeam(t, ctx, false)
		teamLabel, err := EnsureNetworkLabel(ctx, teamId, root)
		if err != nil {
			t.Fatal(err)
		}
		teamApex := teamLabel + "." + root
		for _, networkId := range []server.Id{personalId, teamId} {
			if _, err := EnableMail(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
		}
		changed := func(clientSession *session.ClientSession, change func(clientSession *session.ClientSession)) *session.ClientSession {
			change(clientSession)
			return clientSession
		}
		sessionOf := func(networkId server.Id, userId server.Id) *session.ClientSession {
			clientSession := session.NewLocalClientSession(ctx, "192.0.2.41:1", session.NewByJwt(networkId, userId, "other", false, false))
			t.Cleanup(clientSession.Cancel)
			return clientSession
		}
		owner := func() *session.ClientSession {
			return testMailOwnerSession(t, ctx, personalId)
		}
		admin := func() *session.ClientSession {
			return newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleAdmin, false)
		}
		someId := server.NewId()
		refused := map[string]*session.ClientSession{
			"no credential":                          changed(owner(), func(s *session.ClientSession) { s.ByJwt = nil }),
			"another person":                         sessionOf(personalId, server.NewId()),
			"the owner's device or agent":            changed(owner(), func(s *session.ClientSession) { s.ByJwt.ClientId = &someId }),
			"the owner's api key":                    changed(owner(), func(s *session.ClientSession) { s.ApiKeyAuthenticated, s.ApiKeyId = true, &someId }),
			"a token an api key made":                changed(owner(), func(s *session.ClientSession) { s.ByJwt.ApiKeyId = &someId }),
			"a connected app":                        changed(owner(), func(s *session.ClientSession) { s.UnsignedIdentity = true }),
			"an oauth client":                        changed(owner(), func(s *session.ClientSession) { s.UnsignedIdentity, s.OauthClient = true, &session.OauthClientUse{} }),
			"a guest":                                changed(owner(), func(s *session.ClientSession) { s.ByJwt.GuestMode = true }),
			"a team member":                          newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleMember, false),
			"a pending team admin":                   newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleAdmin, true),
			"the team's owner of record":             sessionOf(teamId, ownerOfRecordId),
			"a team admin's device":                  changed(admin(), func(s *session.ClientSession) { s.ByJwt.ClientId = &someId }),
			"a team admin's api key":                 changed(admin(), func(s *session.ClientSession) { s.ApiKeyAuthenticated, s.ApiKeyId = true, &someId }),
			"an admin command without the all scope": testAdminCommandSession(t, ctx, admin(), []string{ApiKeyScopeAuthKeys}, server.NewId().String()),
		}
		for name, clientSession := range refused {
			if disabled, err := DisableMail(clientSession, root); disabled || !errors.Is(err, ErrMailAdminRefused) {
				t.Errorf("%s: %t, %v", name, disabled, err)
			}
		}
		if !testMailIsOn(t, ctx, root, personalId, personalApex) || !testMailIsOn(t, ctx, root, teamId, teamApex) {
			t.Fatal("a refused caller turned mail off")
		}
		if disabled, err := DisableMail(owner(), root); err != nil || !disabled || testMailIsOn(t, ctx, root, personalId, personalApex) {
			t.Errorf("the owner: %t, %v", disabled, err)
		}
		if disabled, err := DisableMail(admin(), root); err != nil || !disabled || testMailIsOn(t, ctx, root, teamId, teamApex) {
			t.Errorf("a team admin: %t, %v", disabled, err)
		}
		for name, clientSession := range refused {
			if mailNetwork, err := EnableMailAgain(clientSession, root); mailNetwork != nil || !errors.Is(err, ErrMailAdminRefused) {
				t.Errorf("on again by %s: %+v, %v", name, mailNetwork, err)
			}
		}
		requireMailStaysOff(t, ctx, root, personalId, personalApex)
		requireMailStaysOff(t, ctx, root, teamId, teamApex)
		if _, err := EnableMailAgain(owner(), root); err != nil || !testMailIsOn(t, ctx, root, personalId, personalApex) {
			t.Errorf("on again by the owner: %v", err)
		}
		if _, err := EnableMailAgain(admin(), root); err != nil || !testMailIsOn(t, ctx, root, teamId, teamApex) {
			t.Errorf("on again by a team admin: %v", err)
		}
	})
}

// A Team's off outlives the account of the Admin who turned mail off, by nobody then: no device turns mail on, and
// another Admin does.
func TestMailTurnedOffOutlivesThePersonWhoDidIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		teamId, _ := newTestSignInTeam(t, ctx, false)
		label, err := EnsureNetworkLabel(ctx, teamId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		if _, err := EnableMail(ctx, teamId, root); err != nil {
			t.Fatal(err)
		}
		leaving := newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleAdmin, false)
		staying := newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleAdmin, false)
		if disabled, err := DisableMail(leaving, root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			removeAccountUserInTx(ctx, tx, server.Id{}, leaving.ByJwt.UserId, nil)
		})
		if userId, found := testMailOffRow(ctx, teamId); !found || userId != nil {
			t.Fatalf("after the account went: %v, %t", userId, found)
		}
		requireMailStaysOff(t, ctx, root, teamId, apex)
		if _, err := EnableMailAgain(leaving, root); !errors.Is(err, ErrMailAdminRefused) {
			t.Fatalf("the person who left: %v", err)
		}
		if _, err := EnableMailAgain(staying, root); err != nil || !testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatalf("another admin: %v", err)
		}
	})
}

// A one-command token's repeat, whose first answer was lost, answers that first use and leaves mail that was turned on
// or off since as it is; the next command changes it.
func TestMailDisableRepeatedCommandLeavesMailTurnedOnSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		teamId, _ := newTestSignInTeam(t, ctx, false)
		label, err := EnsureNetworkLabel(ctx, teamId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		if _, err := EnableMail(ctx, teamId, root); err != nil {
			t.Fatal(err)
		}
		admin := newTestTeamMemberSession(t, ctx, teamId, NetworkMemberRoleAdmin, false)
		jti := server.NewId().String()
		disable := func(jti string) (bool, error) {
			return DisableMail(testAdminCommandSession(t, ctx, admin, []string{ApiKeyScopeAll}, jti), root)
		}
		if disabled, err := disable(jti); err != nil || !disabled || testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatalf("the command: %t, %v", disabled, err)
		}
		enableJti := server.NewId().String()
		enable := func(jti string) (*MailNetwork, error) {
			return EnableMailAgain(testAdminCommandSession(t, ctx, admin, []string{ApiKeyScopeAll}, jti), root)
		}
		enabled, err := enable(enableJti)
		if err != nil || !testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatalf("on again: %v", err)
		}
		if disabled, err := disable(jti); err != nil || !disabled {
			t.Fatalf("the repeat: %t, %v", disabled, err)
		}
		if !testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatal("a repeated command turned mail off again")
		}
		if disabled, err := disable(server.NewId().String()); err != nil || !disabled || testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatalf("the next command: %t, %v", disabled, err)
		}
		if again, err := enable(enableJti); err != nil || !again.CreateTime.Equal(enabled.CreateTime) {
			t.Fatalf("the repeat of on again: %+v, %v", again, err)
		}
		requireMailStaysOff(t, ctx, root, teamId, apex)
		if _, err := enable(server.NewId().String()); err != nil || !testMailIsOn(t, ctx, root, teamId, apex) {
			t.Fatalf("the next command to turn it on: %v", err)
		}
	})
}

// A suspended zone takes no write, so the disable is refused whole; once it is restored, it goes through. A route that
// Redis kept past the disable goes with the pass.
func TestMailDisableIsWholeOrNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		owner := testMailOwnerSession(t, ctx, networkId)
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		if err := SuspendZone(ctx, networkId, "review", nil); err != nil {
			t.Fatal(err)
		}
		if disabled, err := DisableMail(owner, root); disabled || !errors.Is(err, ErrDnsZoneSuspended) {
			t.Fatalf("a suspended zone: %t, %v", disabled, err)
		}
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		if !testMailIsOn(t, ctx, root, networkId, apex) || testAdminEventCount(ctx, networkId, AdminEventActionMailDisable) != 0 {
			t.Fatal("a refused disable changed something")
		}
		pass := testMailRoutePass(t, ctx, root, nil)
		err := dnsCatchRefusal(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				if disabled, err := disableMailInTx(ctx, tx, networkId, owner.ByJwt.UserId, root); err != nil || !disabled {
					panic(dnsWriteRefusal{err: errors.Join(errors.New("not turned off"), err)})
				}
			}, server.TxReadCommitted)
		})
		if err != nil {
			t.Fatal(err)
		}
		if testMailRoute(t, ctx, strings.TrimSuffix(apex, "."+root)) == nil {
			t.Fatal("the route went before the pass")
		}
		testMailRoutePass(t, ctx, root, pass.Cursor)
		if testMailIsOn(t, ctx, root, networkId, apex) {
			t.Fatal("the pass left the network on")
		}
		// on again is as whole
		if err := SuspendZone(ctx, networkId, "review", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := EnableMailAgain(owner, root); !errors.Is(err, ErrDnsZoneSuspended) {
			t.Fatalf("on again in a suspended zone: %v", err)
		}
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		requireMailStaysOff(t, ctx, root, networkId, apex)
	})
}

// A Team's direct MX goes with its mail, and mail turned on again is at the routers, not at the old address.
func TestMailDisableTakesTheDirectMx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestMailDirectMxWorld(t, ctx)
		defer Testing_SetDnsUserRoot(world.root)()
		routers := testDirectMxRows(t, ctx, world.testDnsRecordsWorld)
		if _, err := NameMailDirectMx(ctx, world.networkId, []*MailDirectMxReceiver{{ReceiverSidecarId: world.first, Address: testDirectMxFirst}}); err != nil {
			t.Fatal(err)
		}
		if recorded, err := RecordMailDirectMxProbe(ctx, &MailDirectMxProbe{NetworkId: world.networkId, ReceiverSidecarId: world.first, Address: testDirectMxFirst, Passed: true}, world.root); err != nil || !recorded {
			t.Fatalf("the probe: %t, %v", recorded, err)
		}
		if rows := testDirectMxRows(t, ctx, world.testDnsRecordsWorld); !strings.Contains(rows[dns.TypeA], testDirectMxFirst.String()) {
			t.Fatalf("mx before: %v", rows)
		}
		owner := testMailOwnerSession(t, ctx, world.networkId)
		if disabled, err := DisableMail(owner, world.root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		if rows := ListMailDirectMx(ctx, world.networkId); len(rows) != 0 {
			t.Fatalf("direct MX with mail off: %+v", rows)
		}
		if _, err := EnableMailAgain(owner, world.root); err != nil {
			t.Fatal(err)
		}
		if rows := testDirectMxRows(t, ctx, world.testDnsRecordsWorld); rows[dns.TypeA] != routers[dns.TypeA] || rows[dns.TypeAAAA] != routers[dns.TypeAAAA] {
			t.Fatalf("mx after on again %v, routers %v", rows, routers)
		}
		if !testMailIsOn(t, ctx, world.root, world.networkId, world.apex) {
			t.Fatal("mail isn't on again")
		}
	})
}

// Enables, disables, enables again and a direct MX's namings at once: whatever comes last, the row, the zone and the
// direct MX agree, no direct MX outlives the mail it was named for, and mail is on or remembered as turned off.
func TestMailDisableRacesAnEnableAndADirectMx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world := newTestMailDirectMxWorld(t, ctx)
		defer Testing_SetDnsUserRoot(world.root)()
		owner := testMailOwnerSession(t, ctx, world.networkId)
		for round := range 5 {
			errs := make(chan error, 16)
			var calls sync.WaitGroup
			call := func(run func() error) {
				calls.Add(1)
				go func() {
					defer calls.Done()
					// the test's own goroutine reports what the database raised
					if r := server.HandleError(func() { errs <- run() }); r != nil {
						errs <- errors.New("a call raised")
					}
				}()
			}
			for range 2 {
				call(func() error {
					_, err := EnableMail(ctx, world.networkId, world.root)
					if errors.Is(err, ErrMailTurnedOff) {
						return nil
					}
					return err
				})
				call(func() error {
					_, err := EnableMailAgain(owner, world.root)
					return err
				})
				call(func() error {
					_, err := DisableMail(owner, world.root)
					return err
				})
				call(func() error {
					_, err := NameMailDirectMx(ctx, world.networkId, []*MailDirectMxReceiver{{ReceiverSidecarId: world.first, Address: testDirectMxFirst}})
					if errors.Is(err, ErrMailDirectMxMailOff) {
						return nil
					}
					return err
				})
			}
			calls.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
			}
			if _, err := ProjectMailRoutes(ctx, world.networkId, world.root); err != nil {
				t.Fatal(err)
			}
			on := testMailIsOn(t, ctx, world.root, world.networkId, world.apex)
			if !on && len(ListMailDirectMx(ctx, world.networkId)) != 0 {
				t.Fatalf("round %d: a direct MX stands with mail off", round)
			}
			if _, off := testMailOffRow(ctx, world.networkId); off == on {
				t.Fatalf("round %d: mail on %t, remembered as turned off %t", round, on, off)
			}
			if _, err := EnableMailAgain(owner, world.root); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// MAILDNS-2. Turning mail off in a Team puts the zone back to its mail-off set: the null MX at the apex and the wildcard,
// and no mail host, envelope or policy left; the route and the status go with it, a second disable writes nothing, and
// an Owner's own act is a new enable. A receiver's published key stays beside that set, for the mail turned on again. A
// member who is no admin turns nothing off.
func TestMailDisableRestoresTheMailOffZone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, owner := newTestDomainTeam(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		off := testDnsZoneLines(t, ctx, root, apex)
		enabled, err := EnableMail(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		receiverId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			if _, err := UpsertMailHostKeyInTx(ctx, tx, &MailHostKey{
				NetworkId: networkId, Host: "mx", ReceiverSidecarId: receiverId, SpkiSha256: bytes.Repeat([]byte{7}, mailHostKeySpkiHashByteCount),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := DnsPutTlsaInTx(ctx, tx, networkId, root, "mx", nil); err != nil {
				t.Fatal(err)
			}
		}, server.TxReadCommitted)
		if lines := testDnsZoneLines(t, ctx, root, apex); slices.Equal(lines, off) {
			t.Fatal("the enable wrote no record")
		}
		// what the zone serves but a receiver's key, whose names a copy row answers for, and how many keys
		besideKeys := func() (lines []string, keyCount int) {
			t.Helper()
			sets := []dnsservice.DnsRecordSet{}
			for key, set := range testDnsSnapshotRows(t, ctx, root) {
				switch {
				case !dns.IsSubDomain(apex, key.Owner):
				case !dns.IsSubDomain("mx."+apex, key.Owner):
					sets = append(sets, set)
				case key.Type == dns.TypeTLSA:
					keyCount += 1
				case key.Type != dnsservice.DnsCopyType:
					t.Errorf("mail off still serves %+v", set)
				}
			}
			return dnsSystemRecordLines(sets), keyCount
		}

		member := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false)
		if disabled, err := DisableMail(member, root); disabled || !errors.Is(err, ErrMailAdminRefused) {
			t.Fatalf("a member turned mail off: %v", err)
		}
		if GetMailNetwork(ctx, networkId) == nil || testMailRoute(t, ctx, label) == nil {
			t.Fatal("a refused disable changed the network's mail")
		}

		if disabled, err := DisableMail(owner, root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		if lines, keyCount := besideKeys(); !slices.Equal(lines, off) || keyCount != 1 {
			t.Fatalf("mail off serves %d keys beside\n%v\nwant\n%v", keyCount, lines, off)
		}
		if status, err := GetMailStatus(ctx, networkId); err != nil || status.Enabled || testMailRoute(t, ctx, label) != nil {
			t.Fatalf("mail off reads %+v, %v", status, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			published := 0
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM mail_host_key WHERE network_id = $1 AND state = $2`,
				networkId, string(MailHostKeyStatePublished)).Scan(&published))
			if published != 1 {
				t.Errorf("%d receiver keys are published with mail off", published)
			}
		})

		state, err := GetDnsRootState(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if disabled, err := DisableMail(owner, root); err != nil || disabled {
			t.Fatalf("disable again: %t, %v", disabled, err)
		}
		requireDnsSerial(t, ctx, root, state.Serial)
		again, err := EnableMailAgain(owner, root)
		if err != nil || !again.CreateTime.After(enabled.CreateTime) {
			t.Fatalf("a later enable %+v, %v", again, err)
		}
	})
}

// The person who turns mail off leaves as it commits. The network's mail is off, and its route goes with it at once
// rather than at the pass.
func TestMailDisableTakesTheRouteThoughItsPersonLeft(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, owner := newTestDomainTeam(t, ctx)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		if testMailRoute(t, ctx, label) == nil {
			t.Fatal("the enable wrote no route")
		}

		leaving := session.NewLocalClientSession(ctx, "192.0.2.4:3000", owner.ByJwt)
		defer leaving.Cancel()
		Testing_DnsWriteBarrier = func(name string, barrierRoot string) {
			if name == DnsWriteBarrierAfter && barrierRoot == root {
				leaving.Cancel()
			}
		}
		defer func() { Testing_DnsWriteBarrier = nil }()
		if disabled, err := DisableMail(leaving, root); err != nil || !disabled {
			t.Fatalf("disable: %t, %v", disabled, err)
		}
		if leaving.Ctx.Err() == nil {
			t.Fatal("the disable wrote no record, so its person never left")
		}
		if GetMailNetwork(ctx, networkId) != nil {
			t.Fatal("mail is still on")
		}
		if route := testMailRoute(t, ctx, label); route != nil {
			t.Fatalf("the network's mail is off and it still routes: %+v", route)
		}
	})
}

// A restoring root refuses the disable whole, so mail stays on in every table.
func TestMailDisableOnARestoringRootWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "mail-"+userId.String(), userId)
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
		t.Cleanup(owner.Cancel)
		if err := SetDnsRestoring(ctx, root, true); err != nil {
			t.Fatal(err)
		}
		if disabled, err := DisableMail(owner, root); err == nil || disabled {
			t.Fatal("a restoring root took the disable")
		}
		if GetMailNetwork(ctx, networkId) == nil {
			t.Fatal("a refused disable turned mail off")
		}
		if _, found := testMailOffRow(ctx, networkId); found {
			t.Fatal("a refused disable is remembered as turned off")
		}
	})
}
