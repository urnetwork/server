//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-1 to MAILDNS-6 (INTEGRATION.md section 11, DESIGN sections 12.5, 12.7 and 15.9.1): the records of a network's
// own mail, from its label's draw to mail on and off again, and what the check, the app and ur say of them.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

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
			if want := maildnsSetOff(network.apex, network.reports); !maildnsSetRowWrites(rows[0], want) {
				t.Errorf("%s: the draw of %s's label wrote %+v, not %v", what, network.name, rows[0].Upserts, want)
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
		dana.openAddress(ctx, t)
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
		eve := set.addNetwork(ctx, t, "eve", &maildnsSetNetworkArgs{Receive: true, Unverified: true})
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
		dana.turnOffMail(ctx, t)
		off := maildnsSetOff(dana.apex, dana.reports)
		set.wantServed(ctx, t, "with mail off", off.with(maildnsSetGone(dana.apex)).with(maildnsSetKept(on)))
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with mail off", dana)
		dana.wantScreen(ctx, t, "the check with mail off", dana.domain, "hidden", maildnsSetOk(off))
		set.outage(ctx, t, off)
	})
}

// where the forger's mail comes from
var maildnsSetForger = netip.MustParseAddr("203.0.113.66")

// MAILDNS-3. A burner that only receives has no record of its own, nor any trace on the server; one that replies has
// its selector and a copy of the wildcard's records, written and removed with it; and mail from either, sent or forged,
// meets one strict policy at a receiver of each DMARC standard, whose reports reach Sam's network. The live leg, to the
// accounts of three providers, is not run here.
func TestE2eUserMaildns3(t *testing.T) {
	settings := maildnsSetMailSettings()
	settings.Blocks = append(settings.Blocks, WorldBlockSmtpedge)
	sender := defaultMaildnsPrivateSettings()
	sender.Mail = settings.Mail
	runMaildnsSet(t, "MAILDNS-3", settings, []string{userVariantHosted, userVariantStore}, nil, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		mail, shop := settings.Mail.Mail, set.world.dnssec.sender
		sam := set.addNetwork(ctx, t, "sam", &maildnsSetNetworkArgs{Receive: true, Verified: true, Device: sender.configureLaptop})
		sam.certify(ctx, t)
		sam.openApps(ctx, t)
		on := sam.enable(ctx, t)
		alias, err := sam.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("Sam has no address: %+v, %v", alias, err)
		}
		awaitBurnerSender(ctx, t, sam.mail, mail)
		set.wantPolicy(ctx, t, sam.domain)
		receivers := map[sidecartest.DmarcStandard]*sidecartest.DmarcReceiver{
			sidecartest.DmarcRfc7489: set.receiver(sidecartest.DmarcRfc7489), sidecartest.DmarcRfc9989: set.receiver(sidecartest.DmarcRfc9989),
		}
		// The policy each takes for any of Sam's burners: the root's, and his network's, found on the walk up.
		policies := map[sidecartest.DmarcStandard]string{sidecartest.DmarcRfc7489: set.rootDomain(), sidecartest.DmarcRfc9989: sam.domain}
		judge := func(what string, message *sidecartest.DmarcMail, want func(verdict *sidecartest.DmarcVerdict) bool) {
			t.Helper()
			for standard, receiver := range receivers {
				verdict, err := receiver.Judge(ctx, message)
				if err != nil {
					t.Fatalf("a receiver of %v reads %s: %v", standard, what, err)
				}
				if verdict.Discovery.PolicyDomain != policies[standard] || !verdict.Discovery.StrictDkim || !verdict.Discovery.StrictSpf || !want(verdict) {
					t.Errorf("a receiver of %v judges %s as %+v under %+v", standard, what, verdict, verdict.Discovery)
				}
			}
		}
		rejected := func(verdict *sidecartest.DmarcVerdict) bool {
			return !verdict.Pass && !verdict.Accepted() && verdict.Disposition == "reject" && verdict.SpfResult == "fail" && !verdict.DkimAligned
		}
		forge := func(address string, envelope string) *sidecartest.DmarcMail {
			return &sidecartest.DmarcMail{
				Source: maildnsSetForger, Helo: "mail.forger.example", MailFrom: envelope,
				Message: worldMailMessageBytes(address, "victim@receiver.example", "Your invoice", "invoice@forger.example", "Please pay today."),
			}
		}

		// 1. One burner takes a letter. No record names it, the check never learns of it, and a forger's mail in its name
		// fails at both receivers.
		drawn := set.serial(ctx, t)
		receiving, receivingDomain := sam.burner(ctx, t, "https://newsletter.example/")
		sam.receive(ctx, t, receiving.Address, sam.route(ctx, t, receivingDomain))
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with a burner that only receives", sam)
		sam.wantScreen(ctx, t, "the check with a burner that only receives", sam.domain, "hidden", maildnsSetOk(on))
		if rows := set.journal(ctx, t, drawn, sam.apex); len(rows) != 0 {
			t.Errorf("a burner that only receives changed the zone: %+v", rows)
		}
		if tables := set.rowsNaming(ctx, t, receiving.Label); len(tables) != 0 {
			t.Errorf("the server's rows name a burner that only receives: %v", tables)
		}
		set.wantServed(ctx, t, "a burner that only receives", maildnsSetRecords{
			receivingDomain + ". TXT": maildnsSetTxt("v=spf1 -all"), receivingDomain + ". MX": {"10 mx." + sam.apex},
		})
		judge("a forger's mail from a burner that only receives", forge("x@"+receivingDomain, "x@"+receivingDomain), rejected)

		// 2. Sam replies from the other. Its selector and its copy of the wildcard's records come in one write.
		replying, replyingDomain := sam.burner(ctx, t, "https://notebook-shop.example/account")
		replyingApex := replyingDomain + "."
		route := sam.route(ctx, t, replyingDomain)
		order := sam.receive(ctx, t, replying.Address, route)
		if rows := set.journal(ctx, t, drawn, sam.apex); len(rows) != 0 {
			t.Errorf("a burner changed the zone before its first reply: %+v", rows)
		}
		support, subject, answer := shop.Address("support"), "Re: "+order.Subject, set.closing.currentCapture().CanaryText("reply body")
		sent, err := sam.mail.Reply(ctx, &sidecar.MailReplyArgs{
			From: replying.Address, To: []string{support}, Subject: subject, Text: answer, InReplyTo: order.MessageId,
		})
		if err != nil || sent == nil || len(sent.Recipients) != 1 {
			t.Fatalf("Sam's reply: %+v, %v", sent, err)
		}
		awaitBurnerSendResult(ctx, t, set.world, sam.laptop, sam.mail, sent.SendId, shop.Domain(), mail)
		set.closing.Screens().Showed("sam's laptop", "the reply", answer)
		transactions := shop.Mx().Transactions()
		if len(transactions) != 1 {
			t.Fatalf("the shop took %d messages of Sam's one reply", len(transactions))
		}
		_, selector := checkBurnerWireReply(ctx, t, set.world, transactions[0], replying.Address, support, alias.Address, route, subject, answer, order.MessageId)
		selectorKey := selector + "._domainkey." + replyingApex + " TXT"
		copied := maildnsSetRecords{}
		for _, rrtype := range []uint16{dns.TypeMX, dns.TypeTXT, dns.TypeA, dns.TypeAAAA} {
			if values := set.served(ctx, t, "*."+sam.apex, rrtype); len(values) != 0 {
				copied[replyingApex+" "+dns.TypeToString[rrtype]] = values
			}
		}
		published := set.served(ctx, t, selector+"._domainkey."+replyingApex, dns.TypeTXT)
		if len(published) != 1 || !strings.HasPrefix(published[0], `"v=DKIM1; k=rsa; p=`) {
			t.Errorf("the reply's selector answers %q", published)
		}
		own := copied.with(maildnsSetRecords{selectorKey: published})
		// The zone holds the copy as a mark at the burner's names, which the edges answer with the wildcard's records.
		wrote := set.journal(ctx, t, drawn, sam.apex)
		if len(wrote) != 1 {
			t.Fatalf("the first reply took %d writes, not one: %+v", len(wrote), wrote)
		}
		marks := []string{}
		for _, record := range wrote[0].Upserts {
			if record.Kind == dnsservice.DnsRecordKindCopy {
				marks = append(marks, record.Owner)
			}
		}
		if len(wrote[0].Deletes) != 0 || !maildnsSetRowWrites(wrote[0], maildnsSetRecords{selectorKey: published}) || len(wrote[0].Upserts) != 1+len(marks) ||
			!slices.Contains(marks, replyingApex) || slices.ContainsFunc(marks, func(owner string) bool { return !dns.IsSubDomain(replyingApex, owner) }) {
			t.Errorf("the first reply wrote %+v, not the selector and the copy at %s", wrote[0], replyingApex)
		}
		set.wantServed(ctx, t, "a burner that replies", own)
		set.wantSmall(ctx, t, own)
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with a burner that replies", sam)
		sam.wantScreen(ctx, t, "the check with a burner that replies", sam.domain, "hidden", maildnsSetOk(on, own))

		// 3. The reply passes at both receivers under its burner's selector. A forger's mail in its name does not, nor does
		// mail that another network signs with a selector of its own.
		judge("Sam's reply", sidecartest.DmarcMailOf(transactions[0]), func(verdict *sidecartest.DmarcVerdict) bool {
			return verdict.Pass && verdict.Accepted() && verdict.DkimAligned && verdict.SpfResult == "pass" && !verdict.SpfAligned &&
				slices.ContainsFunc(verdict.DkimResults, func(signature sidecartest.DmarcSignature) bool {
					return signature.Aligned && signature.Domain == replyingDomain && signature.Selector == selector
				})
		})
		judge("a forger's mail from a burner that replies", forge(replying.Address, replying.Address), rejected)
		kim := set.addNetwork(ctx, t, "kim", &maildnsSetNetworkArgs{})
		foreign := forge(replying.Address, "kim@"+kim.domain)
		foreign.Message = kim.sign(ctx, t, foreign.Message)
		judge("mail that another network signed", foreign, func(verdict *sidecartest.DmarcVerdict) bool {
			return rejected(verdict) && len(verdict.DkimResults) == 1 && verdict.DkimResults[0].Result == "pass" && verdict.DkimResults[0].Domain == kim.domain
		})

		// 4. Each receiver's report of the day counts the reply for Sam's network, the one at the root's address with no
		// copy, since it may name other networks' mail, and the one at the network's own with a copy only it can open.
		sam.wantReports(ctx, t, replyingDomain, []*maildnsSetReport{
			{ReportId: "by-the-suffix-list", Recipient: "root@" + maildnsManagedReportHost, Receiver: receivers[sidecartest.DmarcRfc7489]},
			{ReportId: "by-the-tree-walk", Recipient: sam.reports, Receiver: receivers[sidecartest.DmarcRfc9989], Sealed: true},
		})

		// 5. Sam burns the one that replied. DNS refuses its mail from then on, for good (section 15.9; owner decision 1301).
		// The null MX is a record of the label's own, so no wildcard answers below the label any more and the copies there go
		// with its write (QD-1190); the selector's end takes its key alone. The label keeps its own copy beside the null MX,
		// so that all but its MX is still the wildcard's (section 12.7), and the check expects none of it.
		replied := set.serial(ctx, t)
		if err := sam.mail.Burn(ctx, replying.Address); err != nil {
			t.Fatal(err)
		}
		awaitBurnedNullMx(ctx, t, set.world, replyingDomain)
		sam.expireSelector(ctx, t, selector, replyingDomain)
		ended := set.journal(ctx, t, replied, sam.apex)
		key := dnsservice.DnsRecordKey{Owner: selector + "._domainkey." + replyingApex, Type: dns.TypeTXT}
		below, gone := map[dnsservice.DnsRecordKey]bool{}, map[dnsservice.DnsRecordKey]bool{}
		for _, record := range wrote[0].Upserts {
			if record.Owner != replyingApex {
				below[record.Key()] = true
			}
		}
		for _, row := range ended {
			for _, key := range row.Deletes {
				gone[key] = true
			}
		}
		if len(ended) != 2 || len(ended[0].Upserts) != 1 || ended[0].Upserts[0].Owner != replyingApex || ended[0].Upserts[0].Type != dns.TypeMX ||
			len(ended[1].Upserts) != 0 || !slices.Equal(ended[1].Deletes, []dnsservice.DnsRecordKey{key}) || !maps.Equal(gone, below) {
			t.Errorf("the burn and the selector's end wrote %s, not the null MX and then no row, without what the first reply wrote below the label, %+v",
				maildnsSetRows(ended), wrote[0].Upserts)
		}
		checkBurnedDnsRecords(ctx, t, set.root(), sam.network, replyingDomain)
		set.elapse(ctx, t, settings.DailyCheck)
		set.check(ctx, t, "the check after the burn", sam)
		sam.wantScreen(ctx, t, "the check after the burn", sam.domain, "hidden", maildnsSetOk(on))
		if tables := set.rowsNaming(ctx, t, replying.Label); tables["mail_dns_check"] != 0 || tables["network_dns_record"] != 2 {
			t.Errorf("the check still holds a burned burner, or the zone other than its null MX and its copy: %v", tables)
		}
		set.wantServed(ctx, t, "a burned burner", copied.with(maildnsSetRecords{replyingApex + " MX": {"0 ."}}))

		// The first burner is still in no row, and no resolver was asked for it. For the second only URnetwork's check
		// asked, at the two resolvers where it reads every record.
		if tables := set.rowsNaming(ctx, t, receiving.Label); len(tables) != 0 {
			t.Errorf("the server's rows name a burner that only receives, at the end: %v", tables)
		}
		if asked := set.askedFor(receiving.Label); len(asked) != 0 {
			t.Errorf("a resolver learned of a burner that only receives: %q", asked)
		}
		if asked := slices.DeleteFunc(set.askedFor(replying.Label), func(ask string) bool {
			return strings.HasPrefix(ask, "urnetwork asks the "+worldDnsSiteResolver+" ") || strings.HasPrefix(ask, "urnetwork asks the "+worldDnsOutsideResolver+" ")
		}); len(asked) != 0 {
			t.Errorf("another than the check asked a resolver for a burner that replies: %q", asked)
		}
		set.outage(ctx, t, on)
	})
}

// MAILDNS-4. An alias of a Community network and a Team's member scope each have the whole set under a name of their own,
// and the check reads each as a domain: the alias its label's records with its own mail host and policy, the scope with
// its own mail host, no policy, and a DMARC record that leaves the Team's the organizational one. Mail off takes a
// Community network's label and its alias alike. Sam's alias is his network's own name, the one name he may claim.
func TestE2eUserMaildns4(t *testing.T) {
	settings := maildnsSetMailSettings()
	runMaildnsSet(t, "MAILDNS-4", settings, []string{userVariantHosted, userVariantStore}, nil, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		// 1. Sam, on Community, claims an alias while his mail is on. It answers his label's records under its own names,
		// and his laptop serves mail and a policy there.
		sam := set.addNetwork(ctx, t, "sam", &maildnsSetNetworkArgs{Receive: true, Verified: true})
		publisher := sam.certify(ctx, t)
		sam.openApps(ctx, t)
		on := sam.enable(ctx, t)
		sam.openAddress(ctx, t)
		alias := sam.claimAlias(ctx, t, publisher)
		aliasApex := alias + "."
		policy := on["_mta-sts."+sam.apex+" TXT"]
		aliasOn := set.on(aliasApex, sam.reports, false).with(sam.tlsa(t, aliasApex)).with(maildnsSetRecords{"_mta-sts." + aliasApex + " TXT": policy})
		set.wantServed(ctx, t, "an alias with mail on", aliasOn)
		set.wantServed(ctx, t, "the label with an alias", on)
		set.wantSmall(ctx, t, aliasOn)
		set.wantPolicy(ctx, t, alias)
		set.wantPolicy(ctx, t, sam.domain)
		laptopKey, err := worldTlsKeySpkiSha256(sam.laptop)
		if err != nil {
			t.Fatal(err)
		}
		wantKey := func(domain string, want []byte) {
			t.Helper()
			if served, err := set.servedKey(ctx, domain); err != nil || !bytes.Equal(served, want) {
				t.Errorf("a sender meets the key %x at mx.%s, not %x: %v", served, domain, want, err)
			}
		}
		wantKey(alias, laptopKey)

		// 2. Ana gives Cleo a scope of the Team's, and Cleo's device takes the scope's mail.
		acme := set.addTeam(ctx, t, "acme")
		acme.certify(ctx, t)
		acme.openApps(ctx, t)
		acmeOn := acme.enable(ctx, t)
		cleo, cleoDevice := enrollUserTeam4Member(ctx, t, set.world, acme.team, acme.laptop, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		const scope = "cleo"
		acme.declareScope(ctx, t, scope, cleo)
		scopeDomain := scope + "." + acme.domain
		scopeOn := set.on(scopeDomain+".", acme.reports, true).with(acme.receiveScope(ctx, t, scope, cleoDevice))
		set.wantServed(ctx, t, "a scope with mail on", scopeOn.with(maildnsSetRecords{
			// the wildcard's SPF, where a policy's id would be
			"_mta-sts." + scopeDomain + ". TXT": maildnsSetTxt("v=spf1 -all"),
		}))
		set.wantServed(ctx, t, "the Team with a scope", acmeOn)
		set.wantSmall(ctx, t, scopeOn)
		scopeKey, err := worldTlsKeySpkiSha256(cleoDevice)
		if err != nil {
			t.Fatal(err)
		}
		wantKey(scopeDomain, scopeKey)

		// 3. The check reads each of the four as a domain of its own, and finds no fault in any.
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check of an alias and a scope", sam, acme)
		wantDomains := func(network *maildnsSetNetwork, want ...string) {
			t.Helper()
			if domains := slices.Sorted(slices.Values(network.domains(ctx, t))); !slices.Equal(domains, slices.Sorted(slices.Values(want))) {
				t.Errorf("api lists %q for %s, not %q", domains, network.name, want)
			}
		}
		wantDomains(sam, "label "+sam.domain, "alias "+alias)
		wantDomains(acme, "label "+acme.domain, "scope "+scopeDomain)
		sam.wantScreen(ctx, t, "the check of an alias and a scope", sam.domain, "hidden", maildnsSetOk(on))
		sam.wantScreen(ctx, t, "the check of an alias and a scope", alias, "hidden", maildnsSetOk(aliasOn))
		acme.wantScreen(ctx, t, "the check of an alias and a scope", acme.domain, "hidden", maildnsSetOk(acmeOn))
		acme.wantScreen(ctx, t, "the check of an alias and a scope", scopeDomain, "hidden", maildnsSetOk(scopeOn))
		if sam.reports == acme.reports {
			t.Errorf("two networks report to one address %s", sam.reports)
		}
		// With no psd tag the walk goes on past the scope's own record, and the Team's psd=n ends it.
		walk, err := set.receiver(sidecartest.DmarcRfc9989).Discover(ctx, scopeDomain)
		if err != nil {
			t.Fatal(err)
		}
		if walked := walk.WalkedNames; walk.PolicyDomain != scopeDomain || walk.OrganizationalDomain != acme.domain || walk.Policy != "reject" ||
			len(walked) != 2 || strings.TrimSuffix(walked[1], ".") != "_dmarc."+acme.domain {
			t.Errorf("a walk from %s ends as %+v, not at %s", scopeDomain, walk, acme.domain)
		}

		// 4. Sam's document grants nothing any more, and his records' routes take any device of his network all the same.
		// He turns mail off on his phone, and both of his zones answer for no address.
		if _, err := set.world.SaveAclPolicy(ctx, sam.network, sam.laptop, worldAclPolicy()); err != nil {
			t.Fatal(err)
		}
		for _, route := range [][2]string{
			{http.MethodGet, "/mail/records"}, {http.MethodPost, "/mail/records/check"}, {http.MethodPost, "/mail/records/repair"},
		} {
			if answer := userTeamDomainCall[model.MailRecords](t, ctx, set.world, route[0], route[1], sam.laptop.Bearer(), nil); len(answer.Domains) != 2 {
				t.Errorf("%s %s answers Sam's laptop %+v", route[0], route[1], answer.Domains)
			}
		}
		sam.turnOffMail(ctx, t)
		off, aliasOff := maildnsSetOff(sam.apex, sam.reports), maildnsSetOff(aliasApex, sam.reports)
		set.wantServed(ctx, t, "with mail off", off.with(maildnsSetGone(sam.apex)).with(maildnsSetKept(on)))
		set.wantServed(ctx, t, "an alias with mail off", aliasOff.with(maildnsSetGone(aliasApex)).with(maildnsSetKept(aliasOn)))
		set.elapse(ctx, t, settings.Window)
		set.check(ctx, t, "the check with mail off", sam)
		sam.wantScreen(ctx, t, "the check with mail off", sam.domain, "hidden", maildnsSetOk(off))
		sam.wantScreen(ctx, t, "the check with mail off", alias, "hidden", maildnsSetOk(aliasOff))
		set.outage(ctx, t, aliasOff.with(scopeOn))
	})
}

// MAILDNS-4's Also: Cleo's scope is removed, its records leave and the check stops checking it.
func TestE2eUserMaildns4ScopeRemoved(t *testing.T) {
	t.Skip("nothing removes a Team scope: its retirement has no format, and no head may drop a scope its base holds (DESIGN-DEFER.md, Retiring a Team scope; owner decision 678)")
}

// The rows of the zone's journal in words.
func maildnsSetRows(rows []*dnsservice.DnsJournalRow) string {
	words := []string{}
	for _, row := range rows {
		words = append(words, fmt.Sprintf("%+v", *row))
	}
	return fmt.Sprintf("%q", words)
}

// Whether want's records are all that row writes with a value. A row's records without one name what an edge answers
// itself, its own addresses above all.
func maildnsSetRowWrites(row *dnsservice.DnsJournalRow, want maildnsSetRecords) bool {
	wrote := maildnsSetRecords{}
	for _, record := range row.Upserts {
		if len(record.Rdata) != 0 {
			wrote[record.Owner+" "+dns.TypeToString[record.Type]] = record.Rdata
		}
	}
	return wrote.equal(want)
}

// A signing key at selector of the network's own domain, published as its laptop publishes one, and the key's record,
// which the dns edge answers when it returns.
func (self *maildnsSetNetwork) publishSelector(ctx context.Context, t testing.TB, selector string) (key *rsa.PrivateKey, record string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, sidecar.SmtpDkimRsaKeyBitCount)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	userTeamDomainCall[sidecar.SmtpDkimKeysResult](t, ctx, self.set.world, http.MethodPost, "/smtp/dkim-keys", self.laptop.Bearer(), &sidecar.SmtpDkimKeysArgs{
		Publish: []*sidecar.SmtpDkimKeyPublish{{Selector: selector, Domain: self.domain, PublicKey: public}},
	})
	record = "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(public)
	if answer, err := self.set.world.AwaitDnsAnswer(ctx, selector+"._domainkey."+self.apex, dns.TypeTXT, func(answer *dns.Msg) bool {
		return maildnsManagedTxt(answer) == record
	}, nil); err != nil {
		t.Fatalf("the selector %s never answered %q, last %v: %v", selector, record, answer, err)
	}
	return key, record
}

// A selector as a device draws one, 16 bytes in base32, and the same one for name each time.
func maildnsSetSelector(name string) string {
	drawn := sha256.Sum256([]byte("selector of " + name))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(drawn[:16]))
}

// message signed with a selector that the network's laptop publishes at the network's own domain.
func (self *maildnsSetNetwork) sign(ctx context.Context, t testing.TB, message []byte) []byte {
	t.Helper()
	text := maildnsSetSelector("kim")
	key, _ := self.publishSelector(ctx, t, text)
	domain, err := moxdns.ParseDomain(self.domain)
	if err != nil {
		t.Fatal(err)
	}
	headers, err := moxdkim.Sign(ctx, slog.New(slog.DiscardHandler), "kim", domain, []moxdkim.Selector{{
		Hash: "sha256", HeaderRelaxed: true, BodyRelaxed: true, Headers: []string{"From", "To", "Subject", "Date", "Message-ID"},
		PrivateKey: key, Domain: moxdns.Domain{ASCII: text},
	}}, false, bytes.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(headers), message...)
}

// One receiver's report of a day, to one address.
type maildnsSetReport struct {
	ReportId  string
	Recipient string
	Receiver  *sidecartest.DmarcReceiver
	// the network keeps a copy that only it can open
	Sealed bool
}

// Sends each of reports as its receiver would, and holds what the network reads of them to one message of domain's that
// passed by its signature, with a copy of each sealed one alone.
func (self *maildnsSetNetwork) wantReports(ctx context.Context, t testing.TB, domain string, reports []*maildnsSetReport) {
	t.Helper()
	since, settings := time.Now().Add(-2*maildnsManagedDay), defaultMailReportSealSettings()
	feed := openWorldMailReports(t, self.set.world, settings)
	mailboxId, ok := worldMemberMailboxId(self.laptop)
	if !ok {
		t.Fatalf("%s's laptop holds no mailbox", self.name)
	}
	reader := &mailReportNetwork{WorldNetwork: self.network, Domain: domain, MailboxId: mailboxId, Recipient: self.reports}
	copies := map[string][]byte{}
	for index, report := range reports {
		records := report.Receiver.ReportRecords(report.Recipient)
		if len(records) == 0 {
			t.Errorf("the receiver has nothing of the day to report to %s: %+v", report.Recipient, report.Receiver.Aggregates())
			continue
		}
		built, err := feed.Dmarc(ctx, &sidecartest.DmarcReportArgs{
			Recipient: report.Recipient, ReportId: report.ReportId, Begin: maildnsManagedUtcDay().AddDate(0, 0, -1), Records: records,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := feed.Send(ctx, built); err != nil {
			t.Fatalf("the report to %s: %v", report.Recipient, err)
		}
		if report.Sealed {
			copies[report.ReportId] = built.Raw
		}
		read, err := mailReportsRead(ctx, self.set.world, settings, reader, since)
		if err != nil {
			t.Fatal(err)
		}
		counted := slices.DeleteFunc(slices.Clone(read.Aggregates), func(row *model.SmtpReportsAggregate) bool { return row.ReportId != report.ReportId })
		if len(read.Aggregates) != index+1 || len(counted) != 1 || counted[0].Domain != domain || counted[0].MessageCount != 1 ||
			counted[0].DkimPassCount != 1 || counted[0].SpfPassCount != 0 || counted[0].RejectCount != 0 {
			t.Errorf("after the report to %s %s reads %d rows of counts, for it %+v", report.Recipient, self.name, len(read.Aggregates), counted)
		}
		self.wantCopies(ctx, t, reader, read.Complaints, copies)
	}
}

// Holds the sealed copies among complaints to copies, each opened with a key of the network's mailbox.
func (self *maildnsSetNetwork) wantCopies(ctx context.Context, t testing.TB, reader *mailReportNetwork, complaints []*model.SmtpReportsComplaint, copies map[string][]byte) {
	t.Helper()
	keys, err := mailReportDropKeys(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	opened := [][]byte{}
	for _, complaint := range complaints {
		if complaint.Type != smtpedgeservice.SmtpComplaintTypeRua || len(complaint.SealedReport) == 0 {
			t.Errorf("%s's reports list %s from %s with %d bytes sealed", self.name, complaint.Type, complaint.Reporter, len(complaint.SealedReport))
			continue
		}
		for _, key := range keys {
			if plain, err := sidecartest.OpenSmtpSealedReportFixture(key, sidecar.Id(self.networkId), time.UnixMilli(complaint.ArrivalTime), complaint.SealedReport); err == nil {
				opened = append(opened, plain)
				break
			}
		}
	}
	if len(complaints) != len(copies) || len(opened) != len(copies) {
		t.Errorf("%s has %d copies of reports, %d of them open, not %d", self.name, len(complaints), len(opened), len(copies))
	}
	for reportId, raw := range copies {
		if !slices.ContainsFunc(opened, func(plain []byte) bool { return bytes.Equal(plain, raw) }) {
			t.Errorf("no copy of %s's opens to the report %s", self.name, reportId)
		}
	}
}

// Waits until the laptop has retired selector at domain, then runs the job that takes it out of DNS at its time.
func (self *maildnsSetNetwork) expireSelector(ctx context.Context, t testing.TB, selector string, domain string) {
	t.Helper()
	settings := self.set.settings.Mail.Mail
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		key, err := model.FindSmtpDkimKey(waitCtx, selector, domain)
		if err == nil && key != nil && !key.RetireTime.IsZero() {
			retention := model.DefaultSmtpRetentionSettings()
			result := model.ExpireSmtpDkimKeys(ctx, key.RetireTime.Add(retention.DkimRetiredKeepTimeout+time.Minute), retention)
			if result.FailedCount != 0 || result.RemovedFromDnsCount != 1 {
				t.Fatalf("the job that ends selectors: %+v", result)
			}
			return
		}
		select {
		case <-waitCtx.Done():
			t.Fatalf("the burned label's selector never retired: %+v, %v", key, err)
		case <-time.After(settings.RetryInterval):
		}
	}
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
		found, err := self.receiver(standard).Discover(ctx, name)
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

// MAILDNS-5. The mail names that every network shares are the operators': their monitor reads them every hour, pages the
// rota once a fault has outlived its caches in two checks an hour apart, and at once where the root's own chain does
// not hold. Dana, whose mail rests on them, reads only that URnetwork is on it, or nothing where her mail goes on.
func TestE2eUserMaildns5(t *testing.T) {
	settings := maildnsSetMailSettings()
	settings.AgeCaches = true
	runMaildnsSet(t, "MAILDNS-5", settings, []string{userVariantHosted}, nil, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		dana := set.addNetwork(ctx, t, "dana", &maildnsSetNetworkArgs{Receive: true, Pro: true})
		dana.certify(ctx, t)
		dana.openApps(ctx, t)
		on := dana.enable(ctx, t)
		dana.openAddress(ctx, t)
		set.elapse(ctx, t, settings.Window)
		if alarms := set.check(ctx, t, "Dana's check with mail on", dana); len(alarms) != 0 {
			t.Errorf("Dana's check with mail on raised %+v", alarms)
		}
		dana.wantScreen(ctx, t, "Dana's check with mail on", dana.domain, "hidden", maildnsSetOk(on))

		// 1. Every shared name answers what it should, at its name servers and at both validating resolvers, and the
		// monitor's own reader finds each ok.
		root, address := set.root(), set.world.settings.Hosts.SmtpAddress
		reverse, err := dns.ReverseAddr(address.String())
		if err != nil {
			t.Fatal(err)
		}
		reportHost := maildnsManagedReportHost + "."
		dmarc, policy := "_dmarc."+root, "v=DMARC1; p=reject; sp=reject; np=reject; adkim=s; aspf=s; rua=mailto:root@"+maildnsManagedReportHost
		rootNames := maildnsSetRecords{
			"_spf." + root + " TXT": maildnsSetTxt("v=spf1 ip4:" + address.String() + " -all"), dmarc + " TXT": maildnsSetTxt(policy),
			root + " TXT": maildnsSetTxt("v=spf1 -all"), root + " MX": {"10 " + reportHost}, reverse + " PTR": {maildnsSetHelo},
		}
		platformNames := maildnsSetRecords{
			maildnsSetHelo + " A": {address.String()}, maildnsSetHelo + " TXT": maildnsSetTxt("v=spf1 a -all"),
			root + "_report._dmarc." + reportHost + " TXT": maildnsSetTxt("v=DMARC1"),
		}
		set.wantServed(ctx, t, "the root's names", rootNames)
		set.wantShared(ctx, t, "the root's names", rootNames, "root")
		set.wantShared(ctx, t, "the platform's names", platformNames, "platform")
		pager, hour, start := set.hosts.Pager(), 0, time.Now()
		// the monitor's check an hour after its last, and Dana's domain after it: every record of hers ok, with prompt
		monitored := func(what string, pageCount int, openCount int, prompt string) {
			t.Helper()
			alerts, err := set.hosts.RunMonitor(ctx, start.Add(time.Duration(hour)*time.Hour))
			if err != nil {
				t.Fatalf("%s: the monitor: %v", what, err)
			}
			notifications, open := pager.Notifications(), pager.OpenKeys()
			if len(notifications) != pageCount || len(open) != openCount || len(alerts) != openCount {
				t.Errorf("%s: the monitor raises %+v, the rota has the pages %+v, and open are %v, not %d and %d", what, alerts, notifications, open, pageCount, openCount)
			}
			for _, notification := range notifications {
				if notification.Page.Class != "mail-dns-platform" {
					t.Errorf("%s: the rota was paged for %+v", what, notification.Page)
				}
			}
			for _, key := range open {
				// the first person takes it, so nobody calls the second
				pager.Acknowledge(key)
			}
			dana.wantScreen(ctx, t, what, dana.domain, prompt, maildnsSetOk(on))
			hour++
			set.elapse(ctx, t, time.Hour)
		}
		monitored("a check of whole names", 0, 0, "hidden")

		// 2. One HELO name loses its SPF, and the root's policy says none. The first check after it opens the window that
		// old answers have, the next is the first failure past it, and an hour on both fail again: one page for both.
		platform := set.hosts.Internet().Host(WorldDnsHostPlain)
		if err := platform.RemoveRecord("reports.example.", maildnsSetHelo, "TXT"); err != nil {
			t.Fatal(err)
		}
		serial := set.serial(ctx, t)
		loose := maildnsSetTxt("v=DMARC1; p=none")
		_, err = model.DnsWrite(ctx, &model.DnsWriteArgs{Root: root, Upserts: []dnsservice.DnsRecordSet{
			{Owner: dmarc, Type: dns.TypeTXT, Ttl: 3600, Kind: dnsservice.DnsRecordKindSystem, Rdata: loose},
		}})
		if err != nil {
			t.Fatal(err)
		}
		set.wantServed(ctx, t, "the root's loose policy", maildnsSetRecords{dmarc + " TXT": loose})
		monitored("the first check of two broken names", 0, 0, "hidden")
		monitored("the first check past their TTLs", 0, 0, "hidden")
		monitored("an hour later", 1, 1, "ours")

		// 3. Dana opens the page: the fault is URnetwork's, and nothing is hers to do. Her own Check now reads every record
		// of hers ok and writes none, and the rota is not paged again for the same outage.
		wantNothingToDo := func(what string) {
			t.Helper()
			records := dana.phone.records(ctx, t)
			if records.CanApply || records.Fixes.Len() != 0 {
				t.Errorf("%s: Dana's app offers the fixes %v", what, dana.phone.fixes(ctx, t))
			}
			for index := range records.Domains.Len() {
				if card := records.Domains.Get(index); card.Device != "" || card.Prompt != "ours" {
					t.Errorf("%s: Dana's app shows %s as %q for the device %q", what, card.Domain, card.Prompt, card.Device)
				}
			}
		}
		wantNothingToDo("two broken shared names")
		dana.askCheck(ctx, t, "Dana's Check now")
		if alarms := set.check(ctx, t, "Dana's Check now", dana); len(alarms) != 0 {
			t.Errorf("Dana's Check now raised %+v for names that are not hers", alarms)
		}
		dana.wantScreen(ctx, t, "Dana's Check now", dana.domain, "ours", maildnsSetOk(on))
		wantNothingToDo("Dana's Check now")
		monitored("a fourth check", 1, 1, "ours")

		// 4. The rota writes both again. The next check passes, the page closes, and Dana's prompt goes.
		if err := platform.AddRecord("reports.example.", maildnsSetHelo, "TXT", "v=spf1 a -all"); err != nil {
			t.Fatal(err)
		}
		if err := model.DnsReconcileRootRecords(ctx, set.hosts.DnsSettings()); err != nil {
			t.Fatal(err)
		}
		set.wantServed(ctx, t, "the root's names again", rootNames)
		monitored("the check after the repair", 1, 0, "hidden")

		// The root's policy stops validating: that check pages at once, and Dana is told nothing.
		faults := []*sidecartest.FakeDnsFaultHandle{}
		each := func(fault sidecartest.FakeDnsFault) {
			t.Helper()
			faults = faults[:0]
			for _, name := range []string{"ns1", "ns2"} {
				faults = append(faults, set.hosts.Internet().Relay(name).AddFault(fault))
			}
		}
		end := func() {
			t.Helper()
			for _, fault := range faults {
				if fault.ActedCount() == 0 {
					t.Error("a name server's fault met no question")
				}
				fault.Remove()
			}
		}
		each(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultBadSignature, Name: dmarc})
		monitored("a policy of the root that does not validate", 2, 1, "hidden")
		end()
		monitored("the check after the chain holds again", 2, 0, "hidden")

		// Also: the sending address's name no longer leads back to it. The rota is paged as for the others, and Dana, whose
		// mail still goes, is told nothing.
		each(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultForge, Name: reverse, Type: dns.TypePTR, Records: []dns.RR{
			&dns.PTR{Hdr: dns.RR_Header{Name: reverse, Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 3600}, Ptr: "elsewhere.reports.example."},
		}})
		monitored("the first check of a PTR that leads elsewhere", 2, 0, "hidden")
		monitored("the first check past the PTR's TTL", 2, 0, "hidden")
		monitored("the PTR an hour later", 3, 1, "hidden")
		end()
		monitored("the check after the PTR leads back", 3, 0, "hidden")

		// No fault of a shared name touched Dana's zone, was hers to fix, or asked her anything.
		if rows := set.journal(ctx, t, serial, dana.apex); len(rows) != 0 {
			t.Errorf("the shared names' faults wrote Dana's zone: %+v", rows)
		}
		if actions := dana.phone.wantCard(ctx, t, dana.domain).actions(); len(actions) != 0 {
			t.Errorf("Dana's history says %v of faults that were not hers", actions)
		}
		if count := dana.phone.askedCount.Load(); count != 0 {
			t.Errorf("Dana's app asked her %d times", count)
		}
		set.outage(ctx, t, on)
	})
}

// MAILDNS-6. A record that changes is found at the next check and shown as settling while old answers may still stand:
// for the longer of its old TTL and the zone's negative TTL, a day at the most. A name server that lags, one that fails
// for hours and a resolver that keeps an answer too long never prompt Sam. A fault that lasts does, once it failed two
// checks an hour apart past that window, and URnetwork's repair takes the prompt away. Every result stays in the
// history.
func TestE2eUserMaildns6(t *testing.T) {
	settings := maildnsSetMailSettings()
	settings.AgeCaches = true
	// step 3's four checks, each with its two attempts at the repair
	const refusedCount = 8
	expect := func(closing *caseClose) error {
		return closing.Surprises().Expect("the repairs that the database refuses", sidecartest.CaseSurpriseError, maildns7Refusal, refusedCount, refusedCount)
	}
	runMaildnsSet(t, "MAILDNS-6", settings, []string{userVariantHosted, userVariantStore}, expect, func(ctx context.Context, t testing.TB, set *maildnsSet) {
		sam := set.addNetwork(ctx, t, "sam", &maildnsSetNetworkArgs{Receive: true, Verified: true})
		sam.certify(ctx, t)
		sam.openApps(ctx, t)
		on := sam.enable(ctx, t)
		sam.openAddress(ctx, t)
		set.elapse(ctx, t, settings.Window)
		tls := "_smtp._tls." + sam.apex
		tlsKey := tls + " TXT"
		earlier, _ := sam.observed(ctx, t, tls, "TXT")
		checkCount := 0
		// the due check after wait, or Check now where the person asks for it a minute after the last, which must find
		// every record ok but changed's, and nothing to tell anyone
		look := func(what string, wait time.Duration, asked bool, changed map[string]string) {
			t.Helper()
			set.elapse(ctx, t, wait)
			if asked {
				sam.tapCheck(ctx, t, what)
			}
			if alarms := set.check(ctx, t, what, sam); len(alarms) != 0 {
				t.Errorf("%s: the job raised %+v", what, alarms)
			}
			checkCount++
			states := maildnsSetOk(on)
			maps.Copy(states, changed)
			sam.wantScreen(ctx, t, what, sam.domain, "hidden", states)
		}
		minute := settings.CheckNowInterval + time.Second
		settling := map[string]string{tlsKey: "propagating waiting_for_dns"}
		look("the first check", 0, false, nil)

		// 1. Another hand changes the row of Sam's TLS reports. The next check finds it wrong at both name servers and
		// writes it again, and while the resolvers' old answers may stand, for the row's hour, it reads as settling.
		internet := set.hosts.Internet()
		site, outside := internet.Resolver(worldDnsSiteResolver), internet.Resolver(worldDnsOutsideResolver)
		right := strings.Trim(on[tlsKey][0], `"`)
		wrong := maildnsSetTxt("v=TLSRPTv1; rua=mailto:elsewhere@" + maildnsManagedReportHost)
		sam.spoil(ctx, t, tls, dns.TypeTXT, 3600, wrong...)
		set.wantServed(ctx, t, "a changed row", maildnsSetRecords{tlsKey: wrong})
		sam.wantEvidence(ctx, t, "a changed row", tls, right, "wrong wrong wrong wrong", "ok ok")
		outside.Flush(tls)
		sam.wantEvidence(ctx, t, "a changed row that one resolver reads", tls, right, "wrong wrong wrong wrong", "ok wrong")
		look("the check of a changed row", minute, true, settling)
		if _, result := sam.observed(ctx, t, tls, "TXT"); result != "wrong" {
			t.Errorf("the check of a changed row is kept as %q", result)
		}
		set.wantServed(ctx, t, "a row written again", maildnsSetRecords{tlsKey: on[tlsKey]})
		sam.wantEvidence(ctx, t, "a row written again", tls, right, "ok ok ok ok", "ok wrong")
		look("half an hour into the window", 30*time.Minute, true, settling)
		look("the check at the window's end", 30*time.Minute, false, nil)

		// 2. ns2 stays a serial behind while a new selector of Sam's is written, and answers as before it: the selector
		// settles for the zone's negative TTL. Then ns2 fails every question for five hours, which is no fault of a record.
		selector := maildnsSetSelector("sam")
		owner, ns2 := selector+"._domainkey."+sam.apex, internet.Relay("ns2")
		question := new(dns.Msg)
		question.SetQuestion(owner, dns.TypeTXT)
		// what ns2 answers of the name while it is held is what it answered last
		if _, err := maildnsSetExchange(ctx, internet.Network().Dialer("the case"), "udp", set.world.settings.Hosts.DnsNsGlue["ns2"][0], question); err != nil {
			t.Fatal(err)
		}
		ns2.Hold()
		_, key := sam.publishSelector(ctx, t, selector)
		on[owner+" TXT"] = maildnsSetTxt(key)
		sam.wantEvidence(ctx, t, "a selector that one name server lacks", owner, key, "missing missing ok ok", "ok ok")
		look("a selector that one name server lacks", 0, true, map[string]string{owner + " TXT": "propagating waiting_for_dns"})
		ns2.Release()
		failing := ns2.AddFault(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultServfail})
		unreachable := map[string]string{}
		for key := range maildnsSetOk(on) {
			unreachable[key] = "unreachable transport"
		}
		look("ns2 fails at the window's end", minute, false, unreachable)
		for range 5 {
			look("ns2 fails an hour longer", time.Hour, true, unreachable)
		}
		failing.Remove()
		look("ns2 answers again", minute, true, nil)

		// 3. The database refuses to write Sam's policy again after another hand loosened it. A check inside the window
		// counts for nothing, the first past it prompts no one, and the second, an hour on, says that URnetwork is on it.
		// Later ones say it no louder.
		dmarc := "_dmarc." + sam.apex
		sam.spoil(ctx, t, dmarc, dns.TypeTXT, 3600, maildnsSetTxt("v=DMARC1; p=none")...)
		restore := maildns7RefuseWrites(ctx, t, sam.networkId)
		faulty := maildnsSetOk(on)
		faulty[dmarc+" TXT"] = "wrong hosted_drift"
		for _, step := range []struct {
			what   string
			wait   time.Duration
			asked  bool
			prompt string
			// how often Sam's history has a fault that prompts
			faultCount int
		}{
			{what: "a failure inside the window", wait: minute, asked: true, prompt: "hidden"},
			{what: "the first failure past the window", wait: settings.Window, prompt: "hidden"},
			{what: "a second failure an hour later", wait: time.Hour + settings.RetryJitter, prompt: "ours", faultCount: 1},
			{what: "a third failure", wait: time.Hour, asked: true, prompt: "ours", faultCount: 1},
		} {
			set.elapse(ctx, t, step.wait)
			if step.asked {
				sam.tapCheck(ctx, t, step.what)
			}
			if alarms := sam.checkRefused(ctx, t, step.what); len(alarms) != 1 || alarms[0].Page || alarms[0].Reason != "network_repair_failed" {
				t.Errorf("%s: the job raised %+v", step.what, alarms)
			}
			checkCount++
			sam.wantScreen(ctx, t, step.what, sam.domain, step.prompt, faulty)
			if count := sam.eventCount(ctx, "fault"); count != step.faultCount {
				t.Errorf("%s: Sam's admin log has %d faults, not %d", step.what, count, step.faultCount)
			}
			if records := sam.phone.records(ctx, t); records.CanApply || records.Fixes.Len() != 0 || records.Domains.Len() != 1 || records.ShowPrompt != (step.prompt == "ours") {
				t.Errorf("%s: Sam's app shows %d domains, prompts %t and offers %v", step.what, records.Domains.Len(), records.ShowPrompt, sam.phone.fixes(ctx, t))
			}
		}
		restore()
		look("the check that writes the policy again", minute, true, map[string]string{dmarc + " TXT": "propagating waiting_for_dns"})
		look("the first check that passes", settings.Window, false, nil)
		if faults, clears, repairs := sam.eventCount(ctx, "fault"), sam.eventCount(ctx, "clear"), sam.eventCount(ctx, "repair"); faults != 1 || clears != 1 || repairs != 2 {
			t.Errorf("Sam's admin log has %d faults, %d ends of one and %d repairs", faults, clears, repairs)
		}

		// 4. The outside resolver keeps a wrong answer for hours past its TTL. The name servers and the other resolver
		// agree, so its answer is no fault of the record's.
		outside.Adjust(func(settings *sidecartest.FakeValidatingResolverSettings) { settings.KeepPastTtl = 8 * time.Hour })
		misled := func(what string, ttl uint32) {
			t.Helper()
			sam.spoil(ctx, t, tls, dns.TypeTXT, ttl, wrong...)
			set.wantServed(ctx, t, what, maildnsSetRecords{tlsKey: wrong})
			site.Flush(tls)
			outside.Flush(tls)
			sam.wantEvidence(ctx, t, what, tls, right, "wrong wrong wrong wrong", "wrong wrong")
			look(what, minute, true, settling)
			set.wantServed(ctx, t, what+" and its repair", maildnsSetRecords{tlsKey: on[tlsKey]})
		}
		misled("a changed row that both resolvers read", 3600)
		look("a resolver past its TTL", settings.Window, false, nil)
		look("a resolver three hours past its TTL", 3*time.Hour, true, nil)
		look("a resolver six hours past its TTL", 3*time.Hour, true, nil)
		sam.wantEvidence(ctx, t, "a resolver six hours past its TTL", tls, right, "ok ok ok ok", "ok wrong")

		// Also: a row whose TTL was two days. One resolver caps it at 21,599 seconds, the other keeps it whole, and the
		// window ends after a day all the same.
		site.Adjust(func(settings *sidecartest.FakeValidatingResolverSettings) { settings.MaxTtl = 21599 * time.Second })
		outside.Adjust(func(settings *sidecartest.FakeValidatingResolverSettings) {
			settings.KeepPastTtl, settings.MaxTtl = 0, 2*maildnsManagedDay
		})
		misled("a changed row with a TTL of two days", uint32(2*maildnsManagedDay/time.Second))
		look("a resolver past its cap", 21600*time.Second, true, settling)
		sam.wantEvidence(ctx, t, "a resolver past its cap", tls, right, "ok ok ok ok", "ok wrong")
		look("an hour before the day ends", 17*time.Hour, true, settling)
		look("the check at the day's end", settings.Window, false, nil)
		sam.wantEvidence(ctx, t, "the check at the day's end", tls, right, "ok ok ok ok", "ok wrong")

		// Each check's result is kept, and the page shows the record failing and passing in turn. Sam was asked nothing.
		if count, _ := sam.observed(ctx, t, tls, "TXT"); count != earlier+checkCount {
			t.Errorf("%d checks left %d results of %s", checkCount, count-earlier, tlsKey)
		}
		lines, card := map[string]int{}, sam.phone.wantCard(ctx, t, sam.domain)
		for index := range card.History.Len() {
			if change := card.History.Get(index); change.Owner == tls && change.Type == "TXT" {
				lines[change.Action]++
			}
		}
		// each change of what the checks read: wrong three times, settling after two of them, unreachable once, and ok after each
		if want := map[string]int{"check.wrong": 3, "check.propagating": 2, "check.unreachable": 1, "check.ok": 4, "repair": 3}; !maps.Equal(lines, want) {
			t.Errorf("Sam's history shows %s as %v, not %v", tlsKey, lines, want)
		}
		if count := sam.phone.askedCount.Load(); count != 0 {
			t.Errorf("Sam's app asked him %d times", count)
		}
		set.outage(ctx, t, on)
	})
}
