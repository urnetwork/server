//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAIL-1's senders: how each names, signs and builds its message, and what Sam reads of it.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userMail1Pixel        = "pixel.sender.example"
	userMail1BannerSource = "203.0.113.66:40066"
)

// The names a receiver's checks and a reader ask the sender's DNS for.
type userMail1Names struct {
	base      sidecar.MailReceiverDoh
	stateLock sync.Mutex
	names     map[string]int
}

// Counts one look for name.
func (self *userMail1Names) note(name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.names[strings.TrimSuffix(strings.ToLower(name), ".")]++
}

// How often name was looked for.
func (self *userMail1Names) count(name string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.names[name]
}

// Counts the look, and answers as the base does.
func (self *userMail1Names) Forward(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
	self.note(name)
	return self.base.Forward(ctx, qType, name)
}

// Counts the look, and answers as the base does.
func (self *userMail1Names) ForwardDnssec(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
	self.note(name)
	return self.base.ForwardDnssec(ctx, qType, name)
}

// One sender's message and what Sam must read of it.
type userMail1Mail struct {
	name       string
	kind       worldSenderKind
	from       string
	headers    []string
	body       string
	requireTls bool

	text        string
	label       string
	basis       string
	spam        bool
	list        bool
	attachments []string
	spf         protocol.SpfVerdict
	dkim        protocol.DkimVerdict
	dmarc       protocol.DmarcVerdict
	incomplete  bool

	subject   string
	messageId string
	message   []byte
}

// A text with its HTML twin, which loads an image from the sender, and one file.
func userMail1AttachedBody(text, fileName string, file []byte) (headers []string, body string) {
	encoded := base64.StdEncoding.EncodeToString(file)
	return []string{`Content-Type: multipart/mixed; boundary="outer"`}, strings.Join([]string{
		"--outer",
		`Content-Type: multipart/alternative; boundary="inner"`,
		"",
		"--inner",
		"Content-Type: text/plain; charset=utf-8",
		"",
		text,
		"--inner",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<p>" + text + `</p><img src="https://` + userMail1Pixel + `/opened.gif">`,
		"--inner--",
		"--outer",
		`Content-Type: application/pdf; name="` + fileName + `"`,
		`Content-Disposition: attachment; filename="` + fileName + `"`,
		"Content-Transfer-Encoding: base64",
		"",
		encoded,
		"--outer--",
	}, "\r\n")
}

// The message as sender puts it on the wire, its headers in the order it writes them.
func (self *userMail1Mail) compose(ctx context.Context, t testing.TB, sender *worldInternetSender, to string) {
	t.Helper()
	contentType := []string{"Content-Type: text/plain; charset=utf-8"}
	if slices.ContainsFunc(self.headers, func(line string) bool { return strings.HasPrefix(line, "Content-Type:") }) {
		contentType = nil
	}
	lines := slices.Concat([]string{
		"From: " + self.from, "To: " + to, "Subject: " + self.subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z), "Message-ID: <" + self.messageId + ">", "MIME-Version: 1.0",
	}, contentType, self.headers, []string{"", self.body, ""})
	message, err := sender.sign(ctx, self.kind, self.from, []byte(strings.Join(lines, "\r\n")))
	if err != nil {
		t.Fatalf("compose the %s: %v", self.name, err)
	}
	self.message = message
}

// The botnet feed's file, which names userMail1BannerSource, in a directory the MX's router loads.
func writeUserMail1Listings(t testing.TB) string {
	t.Helper()
	listings := t.TempDir()
	banned := netip.MustParseAddrPort(userMail1BannerSource)
	if err := os.WriteFile(filepath.Join(listings, "botnet.rbldnsd"), []byte("# the feed's botnet list\n"+banned.Addr().String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return listings
}

// Sam's two devices as MAIL-1's senders find them: the one that receives, and the one he reads on.
type userMail1Readers struct {
	laptop    *sidecart3.T3Device
	phone     *sidecart3.T3Device
	phoneMail *sidecar.MailClient
	address   string
	mailbox   sidecar.Id
	route     *WorldMailDns
	settings  *WorldMailSettings
	// What the receiver's checks and the reader asked of the sender's DNS.
	names *userMail1Names
}

// MAIL-1 with Sam's laptop on, on the hosted store.
func TestE2eUserMail1Senders(t *testing.T) {
	qualification := newUserVariantRun(t, "MAIL-1", string(userVariantHosted))
	closing := newCaseClose(t, "MAIL-1", nil)
	listings := writeUserMail1Listings(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		settings.MailListingDirectory = listings
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		joinUserMailWorld(closing, settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-senders", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		fixture := defaultWorldSmokeMailSettings()
		if err := worldAgeNetwork(ctx, network.NetworkId, fixture.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, laptop, worldAclPolicy(fixture.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		names := &userMail1Names{base: world.dnssec, names: map[string]int{}}
		mailSettings := DefaultWorldMailSettings()
		mailSettings.ReceiverDoh = names
		laptopMail, err := world.StartMail(ctx, laptop, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		alias, err := laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("Sam's address: %+v, %v", alias, err)
		}
		if _, err := world.AwaitMailReceiver(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		pin, err := worldTlsKeySpkiSha256(laptop)
		if err != nil {
			t.Fatal(err)
		}
		_, domain, _ := strings.Cut(alias.Address, "@")
		route, err := world.AwaitMailDns(ctx, domain, [][]byte{pin}, nil)
		if err != nil {
			t.Fatal(err)
		}
		phoneMail, err := world.StartMail(ctx, phone, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}

		cut := &userMailCut{run: qualification, world: world, points: 6, blocks: []string{WorldBlockMxedge, WorldBlockEvs, WorldBlockSockets}}
		runUserMail1Senders(ctx, t, closing, cut, world, &userMail1Readers{
			laptop: laptop, phone: phone, phoneMail: phoneMail, address: alias.Address, mailbox: alias.MailboxRepoId, route: route, settings: mailSettings, names: names,
		})
		closing.finish(ctx, t)
		qualification.Complete()
	})
}

// What each kind of sender's message lands as, and what the MX refuses first. A message with a file and an HTML twin,
// one a forwarder sent on, one a list changed, a forger's, one that asked for TLS on its last hop, one past the bounds
// of the receiver's checks, and a deposit whose evidence is another message's.
func runUserMail1Senders(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, world *World, sam *userMail1Readers) {
	t.Helper()
	sender := world.dnssec.sender
	laptop, phone, phoneMail := sam.laptop, sam.phone, sam.phoneMail
	route, mailSettings, names := sam.route, sam.settings, sam.names
	banned := netip.MustParseAddrPort(userMail1BannerSource)
	capture := world.T3().Net().Capture()
	words := func(kind string) string { return capture.CanaryText(kind) }
	const mailedFile = "a mailed file"
	file := []byte("%PDF-1.4 " + words(mailedFile))
	attachedText := "The signed lease is attached. " + words("a mailed text")
	attachedHeaders, attachedBody := userMail1AttachedBody(attachedText, "lease.pdf", file)
	forwardedText := "I am passing this on. " + words("a forwarded text")
	listText := "The reading group meets on Friday. " + words("a list's text")
	forgedText := "Please send the deposit today. " + words("a forged text")
	strictText := "Your results are ready. " + words("a text over required TLS")
	crowdedText := "The newsletter with every signature. " + words("a crowded text")
	crowded := []string{}
	// one more than the header fields the check reads, each naming a key no zone holds
	for index := range sidecar.DefaultMailAuthSettings().DkimFieldMaxCount + 1 {
		crowded = append(crowded, fmt.Sprintf("DKIM-Signature: v=1; a=rsa-sha256; c=relaxed/relaxed; d=%s; s=old%d; h=From; bh=AAAA; b=AAAA", sender.Domain(), index))
	}
	opportunistic := "Opportunistic"
	mails := []*userMail1Mail{
		{
			name: "message with a file", kind: worldSenderAligned, from: sender.Address("agent"), headers: attachedHeaders, body: attachedBody,
			text: attachedText, label: "opportunistic", basis: opportunistic, attachments: []string{"lease.pdf"},
			spf: protocol.SpfVerdict_SPF_PASS, dkim: protocol.DkimVerdict_DKIM_PASS, dmarc: protocol.DmarcVerdict_DMARC_PASS,
		},
		{
			name: "forwarded message", kind: worldSenderSpfFail, from: sender.Address("cousin"), headers: []string{"X-Forwarded-To: sam"}, body: forwardedText,
			text: forwardedText, label: "opportunistic", basis: opportunistic,
			spf: protocol.SpfVerdict_SPF_FAIL, dkim: protocol.DkimVerdict_DKIM_PASS, dmarc: protocol.DmarcVerdict_DMARC_PASS,
		},
		{
			name: "list message", kind: worldSenderDkimFail, from: sender.Address("reader"),
			headers: []string{"List-Id: <reading." + sender.Domain() + ">", "List-Unsubscribe: <mailto:leave@" + sender.Domain() + ">", "Precedence: list"}, body: listText,
			text: sender.Text(worldSenderDkimFail, listText), label: "opportunistic", basis: opportunistic, list: true,
			spf: protocol.SpfVerdict_SPF_PASS, dkim: protocol.DkimVerdict_DKIM_FAIL, dmarc: protocol.DmarcVerdict_DMARC_PASS,
		},
		{
			name: "forged message", kind: worldSenderDmarcFail, from: sender.Address("landlord"), body: forgedText,
			text: sender.Text(worldSenderDmarcFail, forgedText), label: "opportunistic", basis: opportunistic, spam: true,
			spf: protocol.SpfVerdict_SPF_FAIL, dkim: protocol.DkimVerdict_DKIM_FAIL, dmarc: protocol.DmarcVerdict_DMARC_FAIL,
		},
		{
			name: "message over required TLS", kind: worldSenderAligned, from: sender.Address("clinic"), body: strictText, requireTls: true,
			text: strictText, label: "validated", basis: "REQUIRETLS",
			spf: protocol.SpfVerdict_SPF_PASS, dkim: protocol.DkimVerdict_DKIM_PASS, dmarc: protocol.DmarcVerdict_DMARC_PASS,
		},
		{
			name: "message past the check's bounds", kind: worldSenderAligned, from: sender.Address("press"), headers: crowded, body: crowdedText,
			text: crowdedText, label: "opportunistic", basis: "incomplete", incomplete: true,
			spf: protocol.SpfVerdict_SPF_PASS, dkim: protocol.DkimVerdict_DKIM_PASS, dmarc: protocol.DmarcVerdict_DMARC_PASS,
		},
	}

	// A listed address is refused before it says anything.
	refusal := awaitUserMail1Banner(ctx, t, world, banned, mailSettings)
	if !strings.HasPrefix(refusal.String(), "554 5.7.1 ") || !strings.Contains(refusal.String(), "Service refused") {
		t.Errorf("the banner for a botnet's address reads %q", refusal)
	}

	ownerEvs, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	effects := closing.Effects()
	for index, mail := range mails {
		cut.point(t)
		mail.subject = fmt.Sprintf("Sam's mail %d", index+1)
		mail.messageId = fmt.Sprintf("sender-%d@%s", index+1, sender.Domain())
		mail.compose(ctx, t, sender, sam.address)
		delivery := &WorldMailDelivery{Dns: route, From: mail.from, To: []string{sam.address}, Message: mail.message, RequireTls: mail.requireTls}
		sending := *mailSettings
		sending.SenderAddress, sending.SenderHelo = sender.Source(mail.kind), sender.settings.MtaHost
		deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, &sending)
		effects.Did(userMail1ListEffect, mail.messageId)
	}

	// A deposit whose evidence is another message's, from a receiver that was taken over: its claims count for nothing,
	// and each device that opens it warns of that receiver: the laptop, the phone, or both where neither had consumed it.
	if err := closing.Surprises().Expect("the receiver that was taken over deposits what it never received", sidecartest.CaseSurpriseAlarm,
		"^"+string(sidecar.SidecarEventMailReceiverAlarm)+" "+string(sidecar.SidecarMailReceiverAlarmDeposit)+caseAlarmEnd, 1, 2); err != nil {
		t.Fatal(err)
	}
	tampered := &userMail1Mail{
		name: "message with another's evidence", kind: worldSenderDmarcFail, from: sender.Address("bank"),
		body: "Confirm your account. " + words("a tampered text"), subject: "Sam's mail 7", messageId: "sender-7@" + sender.Domain(),
	}
	tampered.compose(ctx, t, sender, sam.address)
	depositUserMail1Tampered(ctx, t, ownerEvs.Repo(sam.mailbox), laptop.Sidecar().Identity().SidecarId, tampered, mails[0].message, sam.address)
	effects.Did(userMail1ListEffect, tampered.messageId)

	for _, mail := range mails {
		got, err := world.AwaitMailMessage(ctx, phone, phoneMail, mail.subject, nil, mailSettings)
		if err != nil {
			t.Fatalf("%s: %v", mail.name, err)
		}
		id, err := sidecar.IdFromBytes(got.Entry.Entry.GetId())
		if err != nil {
			t.Fatal(err)
		}
		read, err := phoneMail.ReadMessage(ctx, sidecar.MailMessageRef{Month: sidecar.MailYearMonthOf(got.Entry.Entry.GetTime()), Id: id})
		if err != nil {
			t.Fatalf("read the %s: %v", mail.name, err)
		}
		results := got.Entry.Entry.GetAuthResults()
		attachments := []string{}
		for _, attachment := range read.Attachments {
			attachments = append(attachments, attachment.Name)
		}
		if read.RepoId != sam.mailbox || read.Address != sam.address || strings.ReplaceAll(strings.TrimSpace(read.Text), "\r\n", "\n") != mail.text ||
			read.TlsLabel != mail.label || !strings.Contains(read.TlsStatement, mail.basis) || read.Spam != mail.spam || read.ListMail != mail.list ||
			!slices.Equal(attachments, mail.attachments) || read.Trust != string(sidecar.MailTrustUntrusted) {
			t.Errorf("the %s reads as %+v with files %q", mail.name, read, attachments)
		}
		if results.GetSpf() != mail.spf || results.GetDkim() != mail.dkim || results.GetDmarc() != mail.dmarc ||
			results.GetChecksIncomplete() != mail.incomplete || results.GetEvidenceUnavailable() {
			t.Errorf("the %s was judged %v", mail.name, results)
		}
		shown, err := json.Marshal(read)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(shown, []byte(userMail1Pixel)) || bytes.Contains(shown, []byte("<img")) {
			t.Errorf("the %s shows its sender's HTML: %s", mail.name, shown)
		}
		closing.Screens().Showed("Sam's phone", mail.name, string(shown))
		if len(attachments) != 0 {
			// he saves it, and his phone's own reader opens it
			closing.Screens().Showed("Sam's phone", mailedFile, string(mailTriageSaveAttachment(t, ctx, phoneMail, got, "lease.pdf", file)))
		}
	}
	if asked := names.count(userMail1Pixel); asked != 0 {
		t.Errorf("reading the mail asked for the sender's image host %d times", asked)
	}
	closing.Screens().Says("Sam's phone", "message over required TLS", `"tls_label":"validated"`, "REQUIRETLS")
	closing.Screens().Says("Sam's phone", "message past the check's bounds", "incomplete")

	got, err := world.AwaitMailMessage(ctx, phone, phoneMail, tampered.subject, nil, mailSettings)
	if err != nil {
		t.Fatal(err)
	}
	if results := got.Entry.Entry.GetAuthResults(); !results.GetEvidenceUnavailable() || results.GetSpf() == protocol.SpfVerdict_SPF_PASS ||
		got.Read.Label != "opportunistic" || !strings.Contains(strings.ToLower(got.Read.LabelStatement), "evidence unavailable") {
		t.Errorf("another message's evidence was taken: %v, %q, %q", results, got.Read.Label, got.Read.LabelStatement)
	}
	closing.Screens().Showed("Sam's phone", tampered.name, got.Read.Text+"\n"+got.Read.LabelStatement)

	// Every message is in Sam's mailbox once, and the refused sender left nothing.
	effects.Read(userMail1ListEffect, userMailListed(phoneMail, sidecar.MailFolderAll, ""))
	closing.leaveOut("the case checks each message's signed deposit, and its log holds the set-up alone", sidecartest.CaseCheckRecord)
	closing.leaveOut("the messages are a few kilobytes; TIER-3 and MAIL-4 hold mail's draw to its ledger", sidecartest.CaseCheckMoney)
}

// What the MX says to source. The router loads its listings as it starts, so a 220 is asked again until they are in.
func awaitUserMail1Banner(ctx context.Context, t testing.TB, world *World, source netip.AddrPort, settings *WorldMailSettings) *sidecartest.MailReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.DeliveryTimeout)
	defer cancel()
	for {
		conn, err := world.DialLb(ctx, source, netip.AddrPortFrom(world.settings.LbAddress, worldMailPort))
		if err != nil {
			t.Fatal(err)
		}
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
		}
		mta := sidecartest.NewScriptedMta(conn)
		banner, err := mta.Banner()
		mta.Close()
		if err != nil {
			t.Fatalf("the banner for %s: %v", source, err)
		}
		if banner.Is(554) {
			return banner
		}
		select {
		case <-ctx.Done():
			t.Fatalf("a listed botnet address was still greeted with %q", banner)
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Deposits mail as its receiver does, but with evidence that names another message and claims every check passed.
func depositUserMail1Tampered(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, receiver sidecar.Id, mail *userMail1Mail, other []byte, to string) {
	t.Helper()
	digest := sha256.Sum256(other)
	trailer, err := proto.Marshal(&protocol.MailDeposit{
		Version: 1, MailFrom: []byte(mail.from), RequireTls: true, Recipients: []string{to}, ReceiverSidecarId: receiver.Bytes(),
		Evidence: &protocol.MailAuthEvidence{
			Version: 1, MessageSha256: digest[:], ReceiveTimeMillis: uint64(time.Now().UnixMilli()), ReceiverSidecarId: receiver.Bytes(),
			Spf: &protocol.SpfResult{Result: protocol.SpfVerdict_SPF_PASS}, Dmarc: &protocol.DmarcResult{Result: protocol.DmarcVerdict_DMARC_PASS},
			SniTlsaLive: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := append(append(bytes.Clone(mail.message), trailer...), binary.BigEndian.AppendUint32(nil, uint32(len(trailer)))...)
	result, err := repo.Deposit(ctx, &sidecar.EvsDepositArgs{Body: bytes.NewReader(body), Size: int64(len(body)), RequireHolder: true})
	if err != nil || result == nil || result.Queued != nil {
		t.Fatalf("the taken-over receiver's deposit: %v", errors.Join(err, errors.New("not durable")))
	}
}
