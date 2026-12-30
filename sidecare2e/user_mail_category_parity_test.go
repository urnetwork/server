//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the daily delivery check carries over to mail from a category (DESIGN §15.9.1's canary; monitor's
// mail_auth_bridge.go). The check sends from a network's ordinary address alone, since `ur` writes from a category's
// only for a person. So this case sends one message of each kind through the world's smtpedge and holds what the
// receiving side sees of them to one another: the server it came from, the signatures and the sender's domains.

package sidecare2e

import (
	"bytes"
	"context"
	"log/slog"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What a receiver can tell of a message's sender.
type mailSenderSight struct {
	// the name the server gave in EHLO
	helo string
	// the domains of the envelope's sender, which SPF is asked for, and of From, which DMARC is
	envelopeDomain string
	fromDomain     string
	// of each signature, in the message's order
	signedDomains []string
	selectors     []string
	statuses      []moxdkim.Status
}

func TestE2eMailCategoryLooksLikeOrdinaryMail(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		settings := defaultWorldSmokeMailSettings()
		prover := settings.Prover
		network, err := world.AddNetwork(ctx, "category-parity", 1, func(_ string, deviceSettings *sidecar.SidecarSettings) {
			proverSettings := sidecartest.SmtpSendWorldProver(prover.DataProofByteCount)
			proverSettings.Measure = &sidecar.SmtpProverMeasure{
				DataProofBytes: prover.DataProofByteCount, DataBytesPerSecond: prover.DataBytesPerSecond,
				MeasureTime: time.Now(), UnitTime: prover.UnitTime, HeadByteCount: prover.HeadByteCount,
				HeaderRecordByteCount: prover.HeaderRecordByteCount, EnvelopeGroupCount: prover.EnvelopeGroupCount,
			}
			deviceSettings.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(proverSettings)
			deviceSettings.Connect.SmtpSender.OutboxPollInterval = time.Second
		})
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(settings.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		// the person's yes to the address and to both messages
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail); err != nil {
			t.Fatal(err)
		}
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		senderSettings := sidecar.DefaultMailSettings()
		senderSettings.CheckInterval = settings.Mail.CheckInterval
		senderSettings.UnboundCheckInterval = settings.Mail.UnboundCheckInterval
		senderSettings.Receive.Enabled = false
		senderSettings.Send.ResolverFactory = func() (*sidecar.MailSenderResolver, error) {
			return &sidecar.MailSenderResolver{Doh: world.dnssec, Anchors: anchors, DialAuthority: world.dnssec.DialAuthority}, nil
		}
		if _, err := owner.Sidecar().MailWith(senderSettings); err != nil {
			t.Fatal(err)
		}
		client, err := world.StartMail(ctx, owner, false, settings.Mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, client, settings.Mail); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, network.NetworkId, settings.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		if err := world.AwaitSockets(ctx, owner, nil); err != nil {
			t.Fatal(err)
		}
		address, err := client.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || !address.Known {
			t.Fatalf("making the ordinary address: %v", err)
		}
		category, err := client.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://parity.example"})
		if err != nil || category == nil || category.Address == "" {
			t.Fatalf("making the category's address: %v", err)
		}
		awaitBurnerSender(ctx, t, client, settings.Mail)

		const subject, text = "A delivery test", "One message of each kind."
		shop := world.dnssec.sender
		if _, err := client.Send(ctx, &sidecar.MailSendArgs{From: address.Address, To: []string{shop.Address("ordinary")}, Subject: subject, Text: text}); err != nil {
			t.Fatalf("sending from the ordinary address: %v", err)
		}
		if _, err := client.Reply(ctx, &sidecar.MailReplyArgs{From: category.Address, To: []string{shop.Address("category")}, Subject: subject, Text: text}); err != nil {
			t.Fatalf("sending from the category's address: %v", err)
		}
		ordinary := sightOfMail(ctx, t, world, shop.Address("ordinary"), address.Address, settings.Mail)
		fromCategory := sightOfMail(ctx, t, world, shop.Address("category"), category.Address, settings.Mail)

		// the server: the one name of smtpedge's sending address, for both
		if name := world.HostsSettings().SmtpHeloName; ordinary.helo != name || fromCategory.helo != name {
			t.Errorf("the ordinary message came from %q and the category's from %q, not from %q", ordinary.helo, fromCategory.helo, name)
		}
		// SPF is asked for one domain, so it gives one answer
		if ordinary.envelopeDomain != fromCategory.envelopeDomain {
			t.Errorf("the envelopes name %q and %q", ordinary.envelopeDomain, fromCategory.envelopeDomain)
		}
		// both senders' domains are the network's or under it, as DMARC's relaxed alignment asks
		networkDomain := ordinary.fromDomain
		for _, domain := range []string{ordinary.envelopeDomain, fromCategory.envelopeDomain, fromCategory.fromDomain} {
			if domain == networkDomain || !dns.IsSubDomain(dns.Fqdn(networkDomain), dns.Fqdn(domain)) {
				t.Errorf("%q isn't under the network's %q", domain, networkDomain)
			}
		}
		// the signatures: as many on both, each passes, each for the domain in From, by keys of that domain's own
		if len(ordinary.signedDomains) == 0 || len(ordinary.signedDomains) != len(fromCategory.signedDomains) {
			t.Fatalf("%d signatures on the ordinary message and %d on the category's", len(ordinary.signedDomains), len(fromCategory.signedDomains))
		}
		for name, sight := range map[string]*mailSenderSight{"ordinary": ordinary, "category": fromCategory} {
			for index, status := range sight.statuses {
				if status != moxdkim.StatusPass || sight.signedDomains[index] != sight.fromDomain || sight.selectors[index] == "" {
					t.Errorf("%s: signature %d for %q under %q reads %s, with From at %q", name, index, sight.signedDomains[index], sight.selectors[index], status, sight.fromDomain)
				}
			}
		}
		if len(slices.Compact(slices.Sorted(slices.Values(ordinary.selectors)))) != len(slices.Compact(slices.Sorted(slices.Values(fromCategory.selectors)))) {
			t.Errorf("the ordinary message's selectors are %q and the category's %q", ordinary.selectors, fromCategory.selectors)
		}
	})
}

// Waits for the one message to recipient at the shop's MX, from the address from, and verifies its signatures by the
// keys that the world's DNS answers.
func sightOfMail(ctx context.Context, t testing.TB, world *World, recipient string, from string, settings *WorldMailSettings) *mailSenderSight {
	t.Helper()
	mx := world.dnssec.sender.Mx()
	waitCtx, cancel := context.WithTimeout(ctx, settings.DeliveryTimeout+settings.Timeout)
	defer cancel()
	var transaction *sidecartest.MxTransaction
	for transaction == nil {
		for _, taken := range mx.Transactions() {
			if slices.Equal(taken.Recipients, []string{"<" + recipient + ">"}) {
				transaction = taken
			}
		}
		if transaction == nil {
			select {
			case <-waitCtx.Done():
				t.Fatalf("no message to %s reached the shop", recipient)
			case <-time.After(settings.RetryInterval):
			}
		}
	}
	sight := &mailSenderSight{}
	for _, event := range mx.Events() {
		// every connection gives the same name, or the last one would hide another
		if name, ok := strings.CutPrefix(event.Command, "EHLO "); ok && event.Secure {
			if sight.helo != "" && sight.helo != name {
				t.Fatalf("the shop was called by %q and %q", sight.helo, name)
			}
			sight.helo = name
		}
	}
	message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
	if err != nil {
		t.Fatal(err)
	}
	sender, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || sender.Address != from {
		t.Fatalf("the message to %s is from %v, %v", recipient, sender, err)
	}
	_, sight.fromDomain, _ = strings.Cut(sender.Address, "@")
	_, sight.envelopeDomain, _ = strings.Cut(strings.Trim(transaction.Sender, "<>"), "@")

	keys := moxdns.MockResolver{TXT: map[string][]string{}}
	for _, signature := range message.Header["Dkim-Signature"] {
		tags := map[string]string{}
		for _, tag := range strings.Split(signature, ";") {
			name, value, _ := strings.Cut(strings.TrimSpace(tag), "=")
			tags[name] = strings.TrimSpace(value)
		}
		owner := dns.Fqdn(tags["s"] + "._domainkey." + tags["d"])
		if keys.TXT[owner] != nil {
			continue
		}
		answer, err := world.AwaitDnsAnswer(ctx, owner, dns.TypeTXT, func(answer *dns.Msg) bool { return dnsAnswerSigned(answer, dns.TypeTXT) }, nil)
		if err != nil {
			t.Fatalf("the key at %s: %v", owner, err)
		}
		for _, record := range answer.Answer {
			if txt, ok := record.(*dns.TXT); ok {
				keys.TXT[owner] = append(keys.TXT[owner], strings.Join(txt.Txt, ""))
			}
		}
	}
	verified, err := moxdkim.Verify(ctx, slog.New(slog.DiscardHandler), keys, false, func(*moxdkim.Sig) error { return nil }, bytes.NewReader(transaction.Message), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range verified {
		if result.Sig == nil {
			t.Fatalf("a signature of the message to %s doesn't read: %v", recipient, result.Err)
		}
		sight.signedDomains = append(sight.signedDomains, result.Sig.Domain.ASCII)
		sight.selectors = append(sight.selectors, result.Sig.Selector.ASCII)
		sight.statuses = append(sight.statuses, result.Status)
	}
	return sight
}
