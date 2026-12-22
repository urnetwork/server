//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-1 to MAILDNS-6 (INTEGRATION.md section 11, DESIGN sections 12.5, 12.7 and 15.9.1): the records of a network's
// own mail, from its label's draw to mail on and off again, and what the check, the app and ur say of them.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The longest strict policy DESIGN gives, with production's report host: 121 bytes.
const maildnsSetPolicyByteCount = 121

// MAILDNS-1. A label's draw writes its zone's whole mail-off set with it, in one write; zones from before the set was
// whole gain what they lack once, in one write each; and the check finds each complete where senders look. A record of
// a person's own that would crowd the apex is refused with its size.
func TestE2eUserMaildns1(t *testing.T) {
	settings := defaultMaildnsSetSettings()
	runMaildnsSet(t, "MAILDNS-1", settings, []string{userVariantHosted, userVariantStore}, nil, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		// 1. Dana's laptop comes to the network, and its first read draws the label.
		drawn := set.serial(ctx, t)
		dana := set.addNetwork(ctx, t, "dana", &maildnsSetNetworkArgs{
			Pro: true, Grants: []string{`{"src": ["autogroup:member"], "dst": ["dns:*"], "allow": ["admin"]}`},
		})
		off := maildnsSetOff(dana.apex, dana.reports)
		policy := maildnsSetPolicy(dana.reports, false)
		if want := maildnsSetPolicyByteCount - len("rpt.bringyour.com") + len(maildnsManagedReportHost); len(policy) != want {
			t.Errorf("the policy %q is %d bytes, not %d", policy, len(policy), want)
		}
		wantDraw := func(what string, network *maildnsSetNetwork, after uint64) {
			t.Helper()
			rows := set.journal(ctx, t, after, network.apex)
			if len(rows) != 1 || len(rows[0].Deletes) != 0 {
				t.Errorf("%s: the draw of %s's label took %d writes, not one: %+v", what, network.name, len(rows), rows)
				return
			}
			wrote := maildnsSetRecords{}
			for _, record := range rows[0].Upserts {
				wrote[record.Owner+" "+dns.TypeToString[record.Type]] = record.Rdata
			}
			if want := maildnsSetOff(network.apex, network.reports); !wrote.equal(want) {
				t.Errorf("%s: the draw of %s's label wrote %v, not %v", what, network.name, wrote, want)
			}
		}
		wantDraw("Dana's laptop reads its label", dana, drawn)
		dana.openApps(ctx, t)

		// 2. The check after the draw, and the next day's.
		set.wantServed(ctx, t, "after the draw", off.with(maildnsSetGone(dana.apex)))
		set.wantSmall(ctx, t, off)
		dana.nextCheck(ctx, t, 2*time.Minute)
		dana.wantScreen(ctx, t, "the check after the draw", dana.domain, "hidden", maildnsSetOk(off))
		dana.nextCheck(ctx, t, settings.DailyCheck)
		dana.wantScreen(ctx, t, "the next day's check", dana.domain, "hidden", maildnsSetOk(off))
		if got := dana.domains(ctx, t); !slices.Equal(got, []string{"label " + dana.domain}) {
			t.Errorf("api lists the domains %q for Dana", got)
		}
		wantDraw("after two checks", dana, drawn)

		// 3. Sam's zone and two others are from before the wildcard's SPF and psd=n.
		old := []*maildnsSetNetwork{}
		for _, name := range []string{"sam", "kim", "lee"} {
			account, device := set.addAccount(ctx, t, name)
			if status := account.readLabel(ctx, t, device); status != http.StatusOK {
				t.Fatalf("api answers %s's label with %d", name, status)
			}
			account.age(ctx, t)
			old = append(old, account)
		}
		sam := old[0]
		if tier := model.NetworkTierOfFresh(ctx, sam.networkId); set.store() && tier != model.NetworkTierFree {
			t.Errorf("Sam's network is on %s", tier)
		}
		set.wantServed(ctx, t, "a zone from before", maildnsSetRecords{
			"*." + sam.apex + " TXT":      {},
			"_dmarc." + sam.apex + " TXT": maildnsSetTxt(strings.Replace(maildnsSetPolicy(sam.reports, false), "psd=n; ", "", 1)),
		})
		before := set.serial(ctx, t)
		set.check(ctx, t, "the one-time job")
		for index, account := range old {
			rows := set.journal(ctx, t, before, account.apex)
			if len(rows) != 1 || len(rows[0].Upserts) != 2 || len(rows[0].Deletes) != 0 {
				t.Errorf("the one-time job wrote %s's zone %d times: %+v", account.name, len(rows), rows)
			}
			set.wantServed(ctx, t, "after the one-time job", maildnsSetOff(old[index].apex, old[index].reports))
		}
		if after := set.serial(ctx, t); after != before+uint64(len(old)) {
			t.Errorf("the one-time job over %d zones moved the root's serial from %d to %d", len(old), before, after)
		}
		set.elapse(ctx, t, settings.DailyCheck)
		set.check(ctx, t, "the check after the one-time job", old...)
		for _, account := range old {
			account.wantScreen(ctx, t, "after the one-time job", account.domain, "hidden", maildnsSetOk(maildnsSetOff(account.apex, account.reports)))
		}
		if after := set.serial(ctx, t); after != before+uint64(len(old)) {
			t.Errorf("a check after the one-time job wrote again: serial %d, not %d", after, before+uint64(len(old)))
		}

		// 4. A burner's name has the wildcard's TXT for a policy, which no receiver takes for one.
		burner := "otter-4821." + dana.domain
		set.wantServed(ctx, t, "a burner's name", maildnsSetRecords{"_dmarc." + burner + ". TXT": maildnsSetTxt("v=spf1 -all")})
		set.wantPolicies(ctx, t, burner, dana.domain)

		// A draw that fails leaves nothing, and the one after it is whole and takes one serial.
		pat, device := set.addAccount(ctx, t, "pat")
		if err := model.SetDnsRestoring(ctx, set.root(), true); err != nil {
			t.Fatal(err)
		}
		before = set.serial(ctx, t)
		status := pat.readLabel(ctx, t, device)
		rowCount := pat.rowCount(ctx, t)
		if err := model.SetDnsRestoring(ctx, set.root(), false); err != nil {
			t.Fatal(err)
		}
		if status < http.StatusInternalServerError || rowCount != 0 || set.serial(ctx, t) != before {
			t.Errorf("a draw while the root is restored answered %d, left %d rows and moved the serial from %d to %d", status, rowCount, before, set.serial(ctx, t))
		}
		if status := pat.readLabel(ctx, t, device); status != http.StatusOK {
			t.Fatalf("the draw after the restore answered %d", status)
		}
		wantDraw("the draw after one that failed", pat, before)
		if after := set.serial(ctx, t); after != before+1 {
			t.Errorf("one draw moved the serial from %d to %d", before, after)
		}

		// Also: Dana's own TXT at the apex would make 1,013 bytes of the set there.
		long := strings.Repeat("x", 250)
		_, err := set.world.SetDnsRecord(ctx, dana.laptop, &sidecar.DnsRecordUpsert{Name: dana.apex, Type: "TXT", Values: []string{
			`"` + long + `" "` + long + `"`, `"` + long + `y" "` + long + `y"`,
		}}, nil)
		var refused *sidecar.DnsApiError
		if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || refused.Code != sidecar.DnsApiCodeInvalid ||
			!strings.Contains(refused.Message, "TXT would hold 1013 bytes, more than 1000") {
			t.Errorf("a TXT that takes the apex's set past 1,000 bytes answered %v", err)
		}
		if after := set.serial(ctx, t); after != before+1 {
			t.Errorf("the refused TXT moved the serial to %d", after)
		}
		set.outage(ctx, t, off)
	})
}

// How long after its publication a receiver's key goes live: two of its TLSA's TTLs.
const maildnsSetKeyLive = 10 * time.Minute

// MAILDNS-2. Mail turned on from the app on the laptop writes the zone's whole set, and the check finds it as a sender
// does: every record at both name servers, the policy that the receivers serve, and the key that a STARTTLS meets. A
// new key is in DNS before it serves; a laptop that is off is coverage and no fault; and mail turned off leaves none of
// it. A network that never paid has no policy, by design.
func TestE2eUserMaildns2(t *testing.T) {
	settings := maildnsSetMailSettings()
	runMaildnsSet(t, "MAILDNS-2", settings, []string{userVariantHosted, userVariantStore}, nil, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		// 1. Dana, whose network has paid, turns mail on in the app on her laptop, which becomes the receiver.
		dana := set.addNetwork(ctx, t, "dana", &maildnsSetNetworkArgs{Receive: true, Verified: true, Pro: !set.store()})
		publisher := dana.certify(ctx, t)
		dana.openApps(ctx, t)
		desk := dana.openDesk(ctx, t)
		s12SdkResult(ctx, t, "turns Dana's mail on", desk.EnableNetworkMail)
		s12SdkResult(ctx, t, "makes Dana's laptop the receiver", func(callback sdk.SidecarResultCallback) { desk.SetReceiverEnabled(true, callback) })
		on := dana.awaitOn(ctx, t)
		set.wantServed(ctx, t, "with mail on", on)
		set.wantSmall(ctx, t, on)

		// 2. A letter is there before the check comes. Once the writes' window has passed, the check reads the set, the
		// policy and the key as a sender does, and touches no mail.
		alias, err := dana.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "dana"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("Dana has no address: %+v, %v", alias, err)
		}
		dana.receive(ctx, t, alias.Address, dana.route(ctx, t, dana.domain), "Your receipt")
		letters := dana.inbox(ctx, t)
		set.wantPolicy(ctx, t, dana.domain)
		keys := dana.laptop.Sidecar().MailReceiverKeys()
		first, _, err := keys.TlsKeys()
		if err != nil || first == nil {
			t.Fatalf("the laptop has no key: %v", err)
		}
		dana.wantServedKey(ctx, t, "with mail on", first)
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with mail on", dana)
		dana.wantScreen(ctx, t, "the check with mail on", dana.domain, "hidden", maildnsSetOk(on))

		// 3. The laptop takes a new key. The authority is out of reach meanwhile, so the new key's record is there, and
		// checked two of its TTLs later, while the old key still serves.
		if err := set.stack.Worker.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := publisher.Component.CertManager().RotateTlsKey(ctx, sidecar.TlsKeyRotationRequest); err != nil {
			t.Fatal(err)
		}
		_, second, err := keys.TlsKeys()
		if err != nil || second == nil {
			t.Fatalf("the laptop has no new key: %v", err)
		}
		firstPin, secondPin := first.SpkiSha256(), second.SpkiSha256()
		both := maildnsSetTlsa("mx."+dana.apex, firstPin[:], secondPin[:])
		set.wantServed(ctx, t, "with a new key to come", both)
		set.elapse(ctx, t, maildnsSetKeyLive)
		dana.nextCheck(ctx, t, 0)
		dana.wantServedKey(ctx, t, "two TTLs after the new key's record", first)
		dana.wantScreen(ctx, t, "two TTLs after the new key's record", dana.domain, "hidden", maildnsSetOk(on))
		if err := set.stack.Worker.Start(); err != nil {
			t.Fatal(err)
		}
		dana.awaitServedKey(ctx, t, second)
		on = on.with(maildnsSetTlsa("mx."+dana.apex, secondPin[:]))
		set.wantServed(ctx, t, "with the new key serving", on)
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check of the new key", dana)
		dana.wantScreen(ctx, t, "the check of the new key", dana.domain, "hidden", maildnsSetOk(on))
		if after := dana.inbox(ctx, t); !slices.Equal(after, letters) {
			t.Errorf("Dana's inbox held %q before the checks, and holds %q", letters, after)
		}

		// Also: Eve's network never paid. Its zone names no policy, by design, for which the app offers to verify.
		eve := set.addNetwork(ctx, t, "eve", &maildnsSetNetworkArgs{Receive: true})
		eve.openApps(ctx, t)
		eveOn := eve.enable(ctx, t)
		policy := "_mta-sts." + eve.apex + " TXT"
		set.wantServed(ctx, t, "a network that never paid", eveOn.with(maildnsSetRecords{policy: maildnsSetTxt("v=spf1 -all")}))
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check of a network that never paid", eve)
		states := maildnsSetOk(eveOn)
		states[policy] = "by_design network_unverified"
		eve.wantScreen(ctx, t, "the check of a network that never paid", eve.domain, "hidden", states)

		// Also: Dana's laptop is off. Her records stand, and two checks a day apart find no receiver, and no fault.
		dana.turnOff(ctx, t)
		states = maildnsSetOk(on)
		states["_25._tcp.mx."+dana.apex+" TLSA"] = "by_design no_receiver"
		states["_mta-sts."+dana.apex+" TXT"] = "by_design no_receiver"
		for _, what := range []string{"the first check with the laptop off", "the second check with the laptop off"} {
			set.elapse(ctx, t, settings.DailyCheck)
			set.check(ctx, t, what, dana)
			dana.wantScreen(ctx, t, what, dana.domain, "hidden", states)
		}

		// 4. Dana turns mail off on her phone.
		s12SdkResult(ctx, t, "turns Dana's mail off", dana.phone.phone.app.GetMail().DisableNetworkMail)
		off := maildnsSetOff(dana.apex, dana.reports)
		set.wantServed(ctx, t, "with mail off", off.with(maildnsSetGone(dana.apex)))
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with mail off", dana)
		dana.wantScreen(ctx, t, "the check with mail off", dana.domain, "hidden", maildnsSetOk(off))
		set.outage(ctx, t, off)
	})
}

// Holds a sender's STARTTLS at the domain's mail host to key.
func (self *maildnsSetNetwork) wantServedKey(ctx context.Context, t testing.TB, what string, key *sidecar.TlsDeviceKey) {
	t.Helper()
	want := key.SpkiSha256()
	if served, err := self.set.servedKey(ctx, self.domain); err != nil || !bytes.Equal(served, want[:]) {
		t.Errorf("%s: a sender meets the key %x at %s, not %x: %v", what, served, self.domain, want, err)
	}
}

// Has the certs worker pass until the domain's mail host serves key, on the certificate ordered for it.
func (self *maildnsSetNetwork) awaitServedKey(ctx context.Context, t testing.TB, key *sidecar.TlsDeviceKey) {
	t.Helper()
	settings := self.set.settings.Mail.Mail
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	want := key.SpkiSha256()
	for {
		if _, err := dnsCertsKick(ctx, "tls_cert_orders"); err != nil {
			t.Fatal(err)
		}
		served, err := self.set.servedKey(ctx, self.domain)
		if err == nil && bytes.Equal(served, want[:]) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the laptop never served its new key %x, last %x: %v (%s)", want, served, err, self.set.stack.DescribeCerts())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Whether both hold the same names with the same values.
func (self maildnsSetRecords) equal(other maildnsSetRecords) bool {
	if len(self) != len(other) {
		return false
	}
	for key, values := range self {
		if others, ok := other[key]; !ok || !slices.Equal(slices.Sorted(slices.Values(values)), slices.Sorted(slices.Values(others))) {
			return false
		}
	}
	return true
}

// The network's label and zone rows, whatever they hold.
func (self *maildnsSetNetwork) rowCount(ctx context.Context, t testing.TB) (count int) {
	t.Helper()
	maildnsManagedTx(ctx, t, "count the zone's rows", func(tx server.PgTx) {
		server.Raise(tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM dns_label WHERE network_id = $1) + (SELECT count(*) FROM network_dns_zone WHERE network_id = $1)
				+ (SELECT count(*) FROM network_dns_record WHERE network_id = $1)
		`, self.networkId).Scan(&count))
	})
	return count
}

// Takes the zone back to what a draw wrote before the wildcard's SPF and psd=n, its one-time job still to come.
func (self *maildnsSetNetwork) age(ctx context.Context, t testing.TB) {
	t.Helper()
	wildcard := dnsservice.DnsRecordKey{Owner: "*." + self.apex, Type: dns.TypeTXT}
	self.spoil(ctx, t, wildcard.Owner, wildcard.Type, 0)
	self.spoil(ctx, t, "_dmarc."+self.apex, dns.TypeTXT, 3600,
		maildnsSetTxt(strings.Replace(maildnsSetPolicy(self.reports, false), "psd=n; ", "", 1))...)
	maildnsManagedTx(ctx, t, "forget the one-time job", func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_dns_zone SET mail_records_backfilled = NULL, mail_records_due = NULL WHERE network_id = $1 AND root = $2
		`, self.networkId, self.set.root()))
	})
}

// Holds a receiver of each standard to a strict policy for name, whose own _dmarc has only the wildcard's SPF: one that
// follows RFC 7489 takes the root's, and one that follows RFC 9989 walks up to network's.
func (self *maildnsSet) wantPolicies(ctx context.Context, t testing.TB, name string, network string) {
	t.Helper()
	for standard, policyDomain := range map[sidecartest.DmarcStandard]string{sidecartest.DmarcRfc7489: self.rootDomain(), sidecartest.DmarcRfc9989: network} {
		found, err := self.hosts.NewReceiver(standard, nil).Discover(ctx, name)
		if err != nil {
			t.Errorf("a receiver of %v found no policy for %s: %v", standard, name, err)
			continue
		}
		discarded := slices.ContainsFunc(found.Discards, func(discard sidecartest.DmarcDiscard) bool {
			return strings.TrimSuffix(discard.Name, ".") == "_dmarc."+name && strings.Contains(discard.Text, "v=spf1 -all")
		})
		if !discarded || strings.TrimSuffix(found.PolicyDomain, ".") != policyDomain || found.Policy != "reject" || !found.StrictSpf || !found.StrictDkim {
			t.Errorf("a receiver of %v takes the policy %+v for %s, not %s's", standard, found, name, policyDomain)
		}
	}
}
