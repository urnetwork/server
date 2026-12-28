//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/textproto"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
)

// What the company's sender writes to Cleo.
const (
	userTeam7MailSubject = "The Team's rehearsal booking"
	userTeam7MailBody    = "The main room is reserved for Cleo on Thursday."
)

type userTeamDomainMailWitness struct {
	delivery      *WorldMailDelivery
	settings      *WorldMailSettings
	receiverAPI   *sidecar.SidecarApi
	hostedAddress string
	readerMail    *sidecar.MailClient
	repoId        sidecar.Id
	depositId     sidecar.Id
}

func checkUserTeamDomainMail(t testing.TB, ctx context.Context, world *World, team *WorldTeam,
	cleo *WorldTeamMember, invite *WorldTeamInvite, domain string,
) *userTeamDomainMailWitness {
	t.Helper()
	local, addressDomain, ok := strings.Cut(cleo.Email, "@")
	if !ok || local != cleo.Name || addressDomain != domain {
		t.Fatal("Cleo's Team sign-in did not supply the company mail address")
	}
	devices, err := team.AddMemberDevices(ctx, cleo, invite, 2)
	if err != nil {
		t.Fatal(err)
	}
	author, reader := devices[0], devices[1]
	authorId, readerId := author.Sidecar().Identity().SidecarId, reader.Sidecar().Identity().SidecarId
	readerAcl, err := reader.Follower().VerifiedState().Acl()
	if err != nil || authorId == readerId || !readerAcl.ConsentedFor(readerId, cleo.MemberId) {
		t.Fatal("Cleo's second device did not verify its own signed Team admission")
	}

	receiver := team.Owner.Devices()[0]
	settings := DefaultWorldMailSettings()
	if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
		t.Fatal(err)
	}
	receiverMail, err := world.StartMail(ctx, receiver, true, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, receiver, receiverMail, settings); err != nil {
		t.Fatal(err)
	}
	aliasGate, err := world.InstallDeviceGate(ctx, author, sidecar.SidecarActionAliasCreate)
	if err != nil {
		t.Fatal(err)
	}
	authorMail, err := world.StartMail(ctx, author, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, author, authorMail, settings); err != nil {
		t.Fatal(err)
	}
	alias, err := authorMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: local})
	repoId, hasMailbox := worldMemberMailboxId(author)
	if err != nil || alias == nil || !alias.Known || !hasMailbox || alias.MailboxRepoId != repoId ||
		alias.CreatorSidecarId != authorId || aliasGate.ApprovedCount() != 1 {
		t.Fatalf("Cleo's approved alias did not name her own mailbox (%v)", err)
	}
	_, hostedDomain, ok := strings.Cut(alias.Address, "@")
	if !ok || hostedDomain == "" {
		t.Fatal("the alias did not report the Team's hosted mail domain")
	}
	// Leave Cleo's first device enrolled and give the second device the Inbox ingest.
	authorMail.Close()
	if err := team.Sync(ctx, author.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if readerRepo, ok := worldMemberMailboxId(reader); !ok || readerRepo != repoId {
		t.Fatal("Cleo's second device did not verify her mailbox in the Team's signed state")
	}
	if _, err := worldKeysAwaitGeneration(ctx, reader, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	readerEvs, err := reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}

	if err := awaitMailAliases(ctx, receiver, receiverMail, []string{alias.Address}, settings); err != nil {
		t.Fatal(err)
	}
	mailbox := &mailMailbox{Network: &mailNetwork{WorldNetwork: team.WorldNetwork}, Name: cleo.Email, RepoId: repoId}
	if err := awaitMailDepositRight(ctx, receiver, mailbox, settings); err != nil {
		t.Fatal(err)
	}
	if _, err := world.AwaitMailReceiver(ctx, receiver, receiverMail, settings); err != nil {
		t.Fatal(err)
	}
	key, err := receiver.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	route := userTeamDomainMailRoute(t, ctx, world, domain, hostedDomain, spki[:])
	sender := world.dnssec.sender
	from := sender.Address("notices")
	const subject, body = userTeam7MailSubject, userTeam7MailBody
	messageId := "team7-booking@" + sender.Domain()
	message, err := sender.Message(ctx, worldSenderAligned, from, cleo.Email, subject, messageId, body)
	if err != nil {
		t.Fatal(err)
	}
	settings.SenderAddress = sender.Source(worldSenderAligned)
	settings.SenderHelo = sender.settings.MtaHost
	delivery := &WorldMailDelivery{
		Dns: route, From: from, To: []string{cleo.Email}, Message: message,
	}
	deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, settings)

	receiverId := receiver.Sidecar().Identity().SidecarId
	var accepted sidecar.Id
	count := countOfflineMailDeposits(t, ctx, readerEvs.Repo(repoId), receiverId, func(deposit *sidecar.EvsDeposit, clear []byte) {
		requireOfflineMailEvidence(t, deposit, clear, message, receiverId, cleo.Email)
		accepted = sidecar.Id(deposit.EntryId)
	})
	if count != 1 || accepted == (sidecar.Id{}) {
		t.Fatalf("the SMTP acceptance left %d signed deposits in Cleo's mailbox", count)
	}

	readerMail, err := world.StartMail(ctx, reader, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, reader, readerMail, settings); err != nil {
		t.Fatal(err)
	}
	got, err := world.AwaitMailMessage(ctx, reader, readerMail, subject, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	worldSmokeMailCheck(t, reader, got, from, messageId, body, sidecar.MailTrustUntrusted)
	entry := got.Read.Entry
	if got.Read.RepoId != repoId || !bytes.Equal(entry.GetId(), accepted.Bytes()) || entry.GetAddress() != cleo.Email ||
		entry.GetMessageId() != messageId || entry.GetSize() != uint64(len(message)) || got.Header("To") != cleo.Email {
		t.Fatal("the Inbox read did not match the signed deposit at Cleo's company address")
	}
	receiverAPI, err := controlPlaneDeviceApi(ctx, receiver)
	if err != nil {
		t.Fatal(err)
	}
	witness := &userTeamDomainMailWitness{
		delivery: delivery, settings: settings, receiverAPI: receiverAPI, hostedAddress: alias.Address,
		readerMail: readerMail, repoId: repoId, depositId: accepted,
	}
	witness.checkInbox(t, ctx)
	t.Log("Cleo's second enrolled device verified the receiver's single signed mail deposit and read it in Inbox at her company address.")
	return witness
}

func (self *userTeamDomainMailWitness) checkInbox(t testing.TB, ctx context.Context) {
	t.Helper()
	inbox, err := self.readerMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 2})
	if err != nil || inbox == nil || len(inbox.Entries) != 1 || inbox.Next != nil || inbox.Unreadable != 0 ||
		inbox.Entries[0].RepoId != self.repoId || !bytes.Equal(inbox.Entries[0].Entry.GetId(), self.depositId.Bytes()) {
		t.Fatalf("the second device did not verify exactly one matching Inbox entry (%v)", err)
	}
}

// Keep the old, DNSSEC-authenticated MX target so a DNS miss cannot explain
// the result. This time no transaction may reach DATA, including the control.
func (self *userTeamDomainMailWitness) checkLapse(t testing.TB, ctx context.Context, world *World, domain string) {
	t.Helper()
	status, err := self.receiverAPI.MailStatus(ctx)
	if err != nil || status == nil || !status.Enabled || slices.Contains(status.VerifiedDomains, domain) {
		t.Fatalf("the enrolled receiver did not read enabled mail without the dropped domain: %v", err)
	}
	probe := *self.delivery
	probe.Message = nil
	accepted := errors.New("the TLS-verified SMTP probe ended after RCPT and before DATA")
	probe.AfterRcpt = func() error { return accepted }
	// A receiver may still be using the status read just before the daily check.
	timeout := sidecar.DefaultMailSessionSettings().StatusInterval + self.settings.DeliveryTimeout
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := world.DeliverMail(waitCtx, &probe, self.settings)
		var refusal *textproto.Error
		if err != nil && strings.HasPrefix(err.Error(), "RCPT: ") &&
			errors.As(err, &refusal) && refusal.Code == 550 && strings.HasPrefix(refusal.Msg, "5.1.1 ") {
			break
		}
		if !errors.Is(err, accepted) {
			t.Fatalf("the expired company address did not get an explicit SMTP recipient verdict: %v", err)
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("the receiver kept accepting the expired company address past its status cache window")
		case <-time.After(self.settings.RetryInterval):
		}
	}

	probe.To = []string{self.hostedAddress}
	if err := world.DeliverMail(ctx, &probe, self.settings); !errors.Is(err, accepted) {
		t.Fatalf("the same TLS receiver no longer accepted Cleo's healthy hosted alias: %v", err)
	}
	self.checkInbox(t, ctx)
	t.Log("The same TLS receiver refused the expired company address at RCPT, accepted the hosted-alias control, and the original signed Inbox entry was unchanged.")
}

// The customer's signed MX points to the live hosted mail service. Its address and TLSA come from the real DNS edge.
func userTeamDomainMailRoute(t testing.TB, ctx context.Context, world *World, domain, hostedDomain string, spki []byte) *WorldMailDns {
	t.Helper()
	hosted, err := world.AwaitMailDns(ctx, hostedDomain, [][]byte{spki}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The sender's private registrar view adds the MX to the customer's zone with its existing signing key.
	registrar := *world.dnssec
	func() {
		registrar.stateLock.RLock()
		defer registrar.stateLock.RUnlock()
		registrar.zones = maps.Clone(registrar.zones)
	}()
	name := dns.Fqdn(domain)
	customer := *registrar.zones[name]
	customer.key = dns.Copy(customer.key).(*dns.DNSKEY)
	registrar.zones[name] = &customer
	if err := registrar.serve(&customer, []dns.RR{&dns.MX{
		Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: registrar.settings.Ttl},
		Mx:  dns.Fqdn(hosted.MxHost), Preference: 10,
	}}); err != nil {
		t.Fatal(err)
	}
	anchors, err := registrar.Anchors()
	if err != nil {
		t.Fatal(err)
	}
	resolver := sidecar.NewSmtpMxDnsResolver(&registrar, anchors, nil, sidecar.RealClock{})
	mx, err := resolver.LookupMx(ctx, domain)
	if err != nil || mx == nil || !mx.Secure || len(mx.Hosts) != 1 || mx.Hosts[0].Host != hosted.MxHost {
		t.Fatalf("the sender did not verify the company domain's signed MX (%v)", err)
	}
	host := mx.Hosts[0].Host
	addresses, err := resolver.LookupAddresses(ctx, host)
	if err != nil || !slices.Contains(addresses, world.settings.LbAddress) {
		t.Fatalf("the signed mail host did not resolve to the private load balancer (%v)", err)
	}
	tlsa, err := resolver.LookupTlsa(ctx, host)
	if err != nil || tlsa == nil || !tlsa.Secure || len(tlsa.Records) != 1 {
		t.Fatalf("the sender did not verify the hosted TLSA RRset (%v)", err)
	}
	record := tlsa.Records[0]
	if record == nil || record.Usage != 3 || record.Selector != 1 || record.MatchingType != 1 || !bytes.Equal(record.Data, spki) {
		t.Fatal("the hosted TLSA did not attest to the Team receiver's own key")
	}
	return &WorldMailDns{Domain: domain, MxHost: host, Addresses: addresses, TlsaSpkiSha256s: [][]byte{record.Data}}
}
