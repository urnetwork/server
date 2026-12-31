//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-9: a laptop posts again the key its zone lost.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The site Sam's burner is for.
	maildns9Site = "https://shop.example"
	// How often the laptop looks at a selector it holds a send for before the case takes the hold as shown.
	maildns9Looks = 3
)

// MAILDNS-9 (INTEGRATION.md section 7.14). The laptop posts its own key again where the zone lost it, asked by the
// server, which holds no key: once with nothing to send, and once with a reply from a burner waiting, which it signs
// only when both name servers serve the key. A key that is not the laptop's stands until Sam approves its replacement
// there, and his phone can post nothing.
func TestE2eUserMaildns9(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-9", "hosted", "store")
	closing := newCaseClose(t, "MAILDNS-9", nil)
	requireUserSdkFixture(t)
	closing.leaveOut("the shop's MX counts each message in the step that sends it", sidecartest.CaseCheckOnce)
	closing.leaveOut("mail to the shop moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("the key's replacement is in the network's admin log, not a device's record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockSmtpedge, WorldBlockMxedge)
		world, shop := fix.world, fix.world.dnssec.sender
		defer world.Close()
		defer fix.space.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		fix.expectZoneAlarm(t)
		sam := fix.open(ctx, t, "sam", false, nil)
		sam.nameLaptop(ctx, t, maildns8Laptop)
		face := newUserHumanAuthenticator(t)
		phone := sam.openPhone(ctx, t, face)
		defer phone.close(t)
		gate := awaitAppGate(ctx, t, "Sam's phone", phone.app.Core())
		(&userHumanWorld{phone: phone, owner: sam.laptop, person: face}).registerPresence(ctx, t)
		receiver := fix.hosts.NewReceiver(sidecartest.DmarcRfc9989, nil)

		// a burner Sam has replied from, so the laptop holds a key for it and one for his own domain
		burner, err := sam.client.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: maildns9Site})
		if err != nil || burner == nil || burner.Address == "" {
			t.Fatalf("make Sam's burner: %+v, %v", burner, err)
		}
		_, burnerDomain, _ := strings.Cut(burner.Address, "@")
		fix.judge(ctx, t, receiver, sam.send(ctx, t, "Which day is the rehearsal"), "Sam's first message")
		fix.judge(ctx, t, receiver, sam.reply(ctx, t, burner.Address, "About the blue kettle"), "Sam's first reply")
		own, burnt := sam.selector(ctx, t, sam.domain), sam.selector(ctx, t, burnerDomain)
		for _, selector := range []*maildnsFixSelector{own, burnt} {
			fix.awaitServed(ctx, t, selector.Owner, selector.Value)
		}
		samId := sam.network.NetworkId
		fix.begin(ctx, t, samId)
		onPhone := func(want string) *sdk.SidecarMailDomain {
			t.Helper()
			records := fix.screen(ctx, t, "phone", phone.app)
			section := maildnsFixDomain(t, records, sam.domain)
			if section.Prompt != want || records.ShowPrompt != (want != "hidden") || records.Fixes.Len() != 0 {
				t.Errorf("Sam's phone prompts %q with %d fixes, not %q", section.Prompt, records.Fixes.Len(), want)
			}
			return section
		}
		onPhone("hidden")

		// 1. The key of Sam's domain is gone from the zone. The check finds it missing and hints his devices. The laptop
		// asks both name servers itself and posts the key again, and nobody is prompted.
		hold := sam.holdLaptop(own.Owner)
		sam.fault(ctx, t, own.Owner, dns.TypeTXT)
		fix.awaitServed(ctx, t, own.Owner, "")
		// the zone's own notice of the write has made its look by now, and got no answer
		hold.awaitLook(ctx, t, 0)
		hold.release()
		if values, _ := maildnsFixRow(ctx, t, samId, own.Owner, dns.TypeTXT); values != nil {
			t.Fatal("the laptop posted its key without an answer from the name servers")
		}
		looked := sam.looks(own.Owner)
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId); len(alarms) != 0 {
			t.Errorf("a device's missing key raised %+v", alarms)
		}
		fix.awaitServed(ctx, t, own.Owner, own.Value)
		if asked := sam.looks(own.Owner); asked["ns1"] <= looked["ns1"] || asked["ns2"] <= looked["ns2"] {
			t.Errorf("before the hint the laptop had asked for its key %v times, and after it %v", looked, asked)
		}
		if row := maildnsFixRecord(onPhone("hidden"), own.Owner, "TXT"); row == nil || row.State != "propagating" || row.FixedBy != "device" {
			t.Errorf("the key the laptop posted again reads %+v", row)
		}
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Errorf("Sam's records after the laptop's post: %v", err)
		}

		// 2. The burner's key is gone while Sam replies from the burner on his phone. The laptop posts the key before it
		// signs, holds the reply while one name server still lacks it, and sends it once both serve it.
		hold = sam.holdLaptop(burnt.Owner)
		sam.fault(ctx, t, burnt.Owner, dns.TypeTXT)
		fix.awaitServed(ctx, t, burnt.Owner, "")
		hold.awaitLook(ctx, t, 0)
		before := len(shop.Mx().Transactions())
		const subject = "The blue kettle, once more"
		sendId := maildns9Reply(ctx, t, fix, phone, gate, burner.Address, subject)
		// a name server that has not loaded the row answers the zone's wildcard, as both do before the laptop's post
		late := fix.hosts.Internet().Relay("ns2").AddFault(sidecartest.FakeDnsFault{
			Kind: sidecartest.FakeDnsFaultForge, From: sam.laptop.Name, Name: burnt.Owner, Type: dns.TypeTXT,
			Records: []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: burnt.Owner, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 300}, Txt: []string{maildnsFixWildcardTxt}}},
		})
		hold.release()
		userRecoveryWait(ctx, t, "the burner's key in the zone again", func() (bool, error) {
			values, _ := maildnsFixRow(ctx, t, samId, burnt.Owner, dns.TypeTXT)
			return maildnsFixText(values) == burnt.Value, nil
		})
		dropped := late.ActedCount()
		userRecoveryWait(ctx, t, "the laptop's looks at the name server that lags", func() (bool, error) {
			return dropped+maildns9Looks <= late.ActedCount(), nil
		})
		if taken := len(shop.Mx().Transactions()); taken != before {
			t.Fatalf("the shop took %d messages while one name server lacked the reply's key", taken-before)
		}
		if outcome := maildns9Outcome(ctx, t, phone, sendId); outcome != sdk.SidecarSendOutcomeDeferred && outcome != sdk.SidecarSendOutcomeQueued {
			t.Errorf("while its key is on the way the reply reads %q", outcome)
		}
		late.Remove()
		fix.awaitServed(ctx, t, burnt.Owner, burnt.Value)
		reply := sam.taken(ctx, t, sendId, subject, before)
		fix.requireSigned(t, fix.judge(ctx, t, receiver, reply, "the reply from Sam's burner"), burnt)
		if outcome := maildns9Outcome(ctx, t, phone, sendId); outcome != sdk.SidecarSendOutcomeSent {
			t.Errorf("the reply the shop took reads %q on the phone", outcome)
		}

		if run.Chaos {
			// the edges restart between the cases and serve every key from their snapshot
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, own.Owner, own.Value)
		}

		// 3. Another key stands at the laptop's selector. The laptop says so unasked, and holds what it would sign. The zone's
		// own notice can reach it before the name servers serve the write, and its look then finds its own key; the server's
		// check, which finds the other one, hints it to look again.
		var recordEvents, alarmEvents atomic.Int32
		defer sam.laptop.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
			switch {
			case event.Kind == sidecar.SidecarEventMailRecords:
				recordEvents.Add(1)
			case event.Kind == sidecar.SidecarEventDnsAlarm && event.DnsAlarm == sidecar.SidecarDnsAlarmZoneMismatch:
				alarmEvents.Add(1)
			}
		})()
		other := maildnsFixOtherKey(t)
		sam.fault(ctx, t, own.Owner, dns.TypeTXT, maildnsFixTxt(other))
		fix.awaitServed(ctx, t, own.Owner, other)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		userRecoveryWait(ctx, t, "the laptop's word of the key that is not its own", func() (bool, error) {
			return 0 < recordEvents.Load() && 0 < alarmEvents.Load(), nil
		})
		before = len(shop.Mx().Transactions())
		const heldSubject = "The rehearsal moves to Friday"
		held, err := sam.client.Send(ctx, &sidecar.MailSendArgs{From: sam.address, To: []string{shop.Address("support")}, Subject: heldSubject, Text: sam.writes("Friday at six.")})
		if err != nil {
			t.Fatalf("queue a message under the planted key: %v", err)
		}
		preview := fix.desk(ctx, t, "laptop", sam.client, "preview", "")
		section := maildnsFixDeskDomain(t, preview, sam.domain)
		wrong := maildnsFixDeskRecord(section, own.Owner, "TXT")
		if section.Prompt != "fix" || wrong == nil || wrong.Have != other || wrong.Want != own.Value || wrong.Replacement == "" {
			t.Fatalf("the laptop's preview prompts %q with %+v", section.Prompt, wrong)
		}
		// 4. The same fault on the phone: only the laptop holds the key, and no tap on the phone posts one.
		for range 2 {
			fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		}
		if section := onPhone("another_device"); section.Device != maildns8Laptop {
			t.Errorf("the phone names %q for the planted key", section.Device)
		}
		mail := phone.app.GetMail()
		if records := maildnsFixRecords(ctx, t, func(callback sdk.SidecarMailRecordsCallback) { mail.FixMailRecords(true, callback) }); records.CanApply || records.Fixes.Len() != 0 {
			t.Errorf("the phone previews %d fixes", records.Fixes.Len())
		}
		for name, tap := range map[string]func(callback sdk.SidecarMailRecordsCallback){
			"Fix":              func(callback sdk.SidecarMailRecordsCallback) { mail.FixMailRecords(false, callback) },
			"the laptop's fix": func(callback sdk.SidecarMailRecordsCallback) { mail.ReplaceMailRecordKey(wrong.Replacement, callback) },
		} {
			if records := maildnsFixRecords(ctx, t, tap); records.Ok {
				t.Errorf("the phone took %s", name)
			}
		}
		if values, _ := maildnsFixRow(ctx, t, samId, own.Owner, dns.TypeTXT); maildnsFixText(values) != other {
			t.Fatal("the planted key was replaced before Sam approved it on the laptop")
		}
		if taken := len(shop.Mx().Transactions()); taken != before {
			t.Fatalf("the shop took %d messages while another key stood at their selector", taken-before)
		}

		// Sam approves the laptop's preview there. An approval of anything else changes nothing.
		if _, err := sam.client.MailRecords(ctx, &sidecar.MailRecordsRequest{Action: "replace", Preview: strings.Repeat("0", len(wrong.Replacement))}); !errors.Is(err, sidecar.ErrMailRecordsApproval) {
			t.Errorf("a replacement nobody was shown answered %v", err)
		}
		fix.desk(ctx, t, "laptop", sam.client, "replace", wrong.Replacement)
		fix.awaitServed(ctx, t, own.Owner, own.Value)
		onPhone("checking")
		fix.requireSigned(t, fix.judge(ctx, t, receiver, sam.taken(ctx, t, held.SendId, heldSubject, before), "the message the planted key held"), own)
		fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Errorf("Sam's records after the replacement: %v", err)
		}

		// Every message the shop took was signed under a key it found, and its day's counts say the same.
		fix.requireAggregates(t, receiver, 0)
		closing.Screens().Says("phone", "Burner settings' mail records", "another_device", maildns8Laptop, "checking")
		closing.Screens().Says("laptop", "Burner settings' mail records", own.Owner, "fix", "device_key_changed")
		run.Complete()
		closing.finish(ctx, t)
	})
}

// Sam replies from the burner on his phone, which asks for his face, and answers the reply's id once it is queued.
func maildns9Reply(ctx context.Context, t testing.TB, fix *maildnsFix, phone *userSdkPhone, gate *sidecar.ApprovalGate, from string, subject string) sidecar.Id {
	t.Helper()
	client, err := phone.app.Core().Mail()
	if err != nil {
		t.Fatalf("the phone's mail: %v", err)
	}
	support := fix.world.dnssec.sender.Address("support")
	reply := func() (*sidecar.MailSendResult, error) {
		return client.Reply(ctx, &sidecar.MailReplyArgs{From: from, To: []string{support}, Subject: subject, Text: "Is it still for sale?"})
	}
	var pending *sidecar.ApprovalPendingError
	if _, err := reply(); !errors.As(err, &pending) {
		t.Fatalf("the phone's reply did not wait for Sam's yes: %v", err)
	}
	newCasePerson(fix.closing, "sam", nil).approve(ctx, t, "phone", phone.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{support},
	})
	var sent *sidecar.MailSendResult
	userRecoveryWait(ctx, t, "the reply in the phone's outbox", func() (bool, error) {
		if err := gate.Inbox().Poll(ctx); err != nil {
			return false, err
		}
		result, err := reply()
		if err != nil {
			return false, err
		}
		sent = result
		return true, nil
	})
	if sent.SendId == (sidecar.Id{}) {
		t.Fatalf("the phone's reply has no id: %+v", sent)
	}
	return sent.SendId
}

// How the phone shows the one message of sendId.
func maildns9Outcome(ctx context.Context, t testing.TB, phone *userSdkPhone, sendId sidecar.Id) string {
	t.Helper()
	id, err := sdk.ParseId(sendId.String())
	if err != nil {
		t.Fatal(err)
	}
	outcome := ""
	userRecoveryWait(ctx, t, "the phone's word of its reply", func() (bool, error) {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		callback, replies := connect.NewBlockingApiCallback[*sdk.SidecarSendResult](callCtx)
		phone.app.GetMail().GetSendResult(id, callback)
		select {
		case reply := <-replies:
			if reply.Error != nil || reply.Result == nil || !reply.Result.Ok || reply.Result.Domains.Len() != 1 {
				return false, fmt.Errorf("the app answers %+v, %v", reply.Result, reply.Error)
			}
			outcome = reply.Result.Domains.Get(0).Outcome
			return true, nil
		case <-callCtx.Done():
			return false, callCtx.Err()
		}
	})
	return outcome
}
