//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Sam's sender keeps one signed message while the NAS is offline and delivers it to the original mailbox after restart.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// The sender's waiting transaction and the exact mailbox version the first phone observed after delivery.
type userDay3MailRetry struct {
	delivery   *WorldMailDelivery
	settings   WorldMailSettings
	dialer     *sidecar.SocketEdgeDialer
	socket     *sidecar.SocketEdgeDialRequest
	listenId   sidecar.Id
	mailboxId  sidecar.Id
	subject    string
	messageId  string
	body       string
	read       *sidecar.MailReadArgs
	signedFile *sidecar.EvsFileInfo
}

// Observes the same failure and SMTP deferral as MAIL-1 while the file holder and only receiver are away.
func deferUserDay3Mail(ctx context.Context, t testing.TB, world *World, mailbox *worldSmokeMailbox, receiver *sidecart3.T3Device,
	phone, receiverMail *sidecar.MailClient, route *WorldMailDns, dialerReady <-chan *sidecar.SocketEdgeDialer,
	address, subject, body string, settings *WorldMailSettings) *userDay3MailRetry {
	t.Helper()
	identity := receiver.Sidecar().Identity()
	zone, err := worldDeviceZone(ctx, receiver)
	if err != nil {
		t.Fatal(err)
	}
	mxRoute, err := model.GetMailRoute(ctx, model.MailRouteName(world.HostsSettings().MxRouteRoot, route.MxHost))
	if err != nil || mxRoute == nil {
		t.Fatalf("the existing MX route for Sam's signed DNS answer was missing (present=%t): %v", mxRoute != nil, err)
	}
	networkMatches := mxRoute.NetworkId == mailbox.Network.NetworkId && sidecar.Id(mxRoute.NetworkId) == zone.NetworkId
	labelMatches := mxRoute.Label == zone.Label
	hostMatches := mxRoute.Host == "mx" && route.MxHost == "mx."+strings.TrimSuffix(zone.Apex(), ".")
	// The periodic projection can leave the wake list empty while the edge already routes live connections.
	wakeCount := len(mxRoute.ReceiverSidecarIds)
	wakeMatches := wakeCount == 1 && mxRoute.ReceiverSidecarIds[0] == server.Id(identity.SidecarId)
	if !networkMatches || !labelMatches || !hostMatches || (wakeCount != 0 && !wakeMatches) {
		t.Fatalf("unexpected MX route: network match=%t, zone label match=%t, MX host match=%t, wake receivers=%d (want zero or one for the NAS, NAS-only=%t)",
			networkMatches, labelMatches, hostMatches, wakeCount, wakeMatches)
	}
	sender := world.dnssec.sender
	from, messageId := sender.Address("seed-shelf"), "day-8-mailing@"+sender.Domain()
	message, err := sender.Message(ctx, worldSenderAligned, from, address, subject, messageId, body)
	if err != nil {
		t.Fatal(err)
	}
	retry := &userDay3MailRetry{
		delivery: &WorldMailDelivery{Dns: route, From: from, To: []string{address}, Message: message},
		settings: *settings, mailboxId: mailbox.MailboxId, subject: subject, messageId: messageId, body: body,
		dialer: home9MailEdgeDialer(t, ctx, dialerReady),
		socket: &sidecar.SocketEdgeDialRequest{
			NetworkId: sidecar.Id(mxRoute.NetworkId), NetworkLabel: mxRoute.Label,
			Name: (&mxedgeservice.MailRoute{Host: mxRoute.Host}).SocketName(), Protocol: mxedgeservice.MxFindProtocol,
		},
	}
	retry.settings.SenderAddress = sender.Source(worldSenderAligned)
	retry.settings.SenderHelo = sender.settings.MtaHost
	retry.listenId = retry.awaitReceiver(ctx, t, identity.ClientId)
	t.Logf("The active MX opened Sam's NAS on the signed zone's route. The wake projection held %d eligible receivers.", wakeCount)
	// Closing the real component withdraws the live listener while DNS still names the NAS.
	receiverMail.Close()
	awaitHome9MailNoReceiver(t, ctx, retry.dialer, mxRoute, settings)
	if err := world.DeliverMail(ctx, retry.delivery, &retry.settings); !offlineMailStartTlsRefused(err) {
		t.Fatalf("the first delivery had to stop at STARTTLS while Sam's NAS was away: %v", err)
	}
	requireOfflineMailTemporaryReply(t, ctx, world, retry.delivery, &retry.settings)
	retry.requireMailboxCount(ctx, t, phone, nil)
	ownerEvs, err := mailbox.Reader.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	matched := 0
	idHeader := []byte("\r\nMessage-ID: <" + messageId + ">\r\n")
	countOfflineMailDeposits(t, ctx, ownerEvs.Repo(mailbox.MailboxId), identity.SidecarId, func(_ *sidecar.EvsDeposit, clear []byte) {
		if bytes.Contains(clear, idHeader) {
			matched++
		}
	})
	if matched != 0 {
		t.Fatalf("the temporary refusal left %d standing copies of the sender's message", matched)
	}
	t.Log("The sender kept the day-eight message through STARTTLS failure and SMTP 451. Sam's mailbox held no copy.")
	return retry
}

// Restores the same enrolled NAS and waits for both its receiver and the active MX's socket lookup.
func (self *userDay3MailRetry) restartReceiver(ctx context.Context, t testing.TB, world *World, mailbox *worldSmokeMailbox,
	receiver *sidecart3.T3Device, burner *sidecar.MailBurnerInfo) {
	t.Helper()
	previous := receiver.Sidecar()
	identity := previous.Identity()
	restartHome9MailDevice(t, ctx, world, receiver)
	current := receiver.Sidecar().Identity()
	if receiver.Sidecar() == previous || current == nil || current.NetworkId != identity.NetworkId ||
		current.SidecarId != identity.SidecarId || current.ClientId != identity.ClientId {
		t.Fatal("the restarted NAS did not recover its original enrollment")
	}
	mail, err := world.StartMail(ctx, receiver, true, &self.settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.AwaitMailReceiver(ctx, receiver, mail, &self.settings); err != nil {
		t.Fatal(err)
	}
	if err := awaitMailDepositRight(ctx, receiver, &mailMailbox{
		Name: "Sam's burner inbox", Network: &mailNetwork{WorldNetwork: mailbox.Network}, RepoId: self.mailboxId,
	}, &self.settings); err != nil {
		t.Fatal(err)
	}
	awaitBurnerRecipient(ctx, t, mail, burner, &self.settings)
	pin, err := worldTlsKeySpkiSha256(receiver)
	if err != nil {
		t.Fatal(err)
	}
	route, err := world.AwaitMailDns(ctx, self.delivery.Dns.Domain, [][]byte{pin}, nil)
	if err != nil || route == nil || route.MxHost != self.delivery.Dns.MxHost {
		t.Fatalf("the restarted NAS did not recover the sender's authenticated MX route: %v", err)
	}
	route.TlsaSpkiSha256s = [][]byte{pin}
	self.delivery.Dns = route
	if listenId := self.awaitReceiver(ctx, t, current.ClientId); listenId == self.listenId {
		t.Fatal("the MX still opened the old NAS registration after its restart")
	}
}

// Opens an authorized edge stream and verifies its ticket names the expected enrolled listener.
func (self *userDay3MailRetry) awaitReceiver(ctx context.Context, t testing.TB, clientId sidecar.Id) sidecar.Id {
	t.Helper()
	var listenId sidecar.Id
	awaitHome9Mail(t, ctx, &self.settings, "the current MX to open Sam's NAS", func(ctx context.Context) bool {
		stream, err := self.dialer.Dial(ctx, self.socket)
		if stream != nil {
			stream.Close()
			ticket := stream.Ticket()
			id, idErr := sidecar.IdFromBytes(ticket.GetListenId())
			if err != nil || idErr != nil || id == (sidecar.Id{}) || !bytes.Equal(ticket.GetListenerClientId(), clientId.Bytes()) ||
				!bytes.Equal(ticket.GetNetworkId(), self.socket.NetworkId.Bytes()) || ticket.GetName() != self.socket.Name {
				t.Fatal("the current MX did not open the expected NAS listener on Sam's network")
			}
			listenId = id
			return true
		}
		if !errors.Is(err, sidecar.ErrSocketNoListener) && !errors.Is(err, sidecar.ErrSocketUnavailable) {
			t.Fatalf("the MX could not open Sam's NAS socket: %v", err)
		}
		return false
	})
	return listenId
}

// Sends the original bytes once to SMTP 250 and returns their exact signed mailbox entry for the local model.
func (self *userDay3MailRetry) deliver(ctx context.Context, t testing.TB, world *World, phone *sidecart3.T3Device,
	mail *sidecar.MailClient) *sidecar.MailReadArgs {
	t.Helper()
	self.requireMailboxCount(ctx, t, mail, nil)
	if err := world.DeliverMail(ctx, self.delivery, &self.settings); err != nil {
		t.Fatalf("the sender's retry after NAS restart did not receive SMTP 250: %v", err)
	}
	receipt, err := world.AwaitMailMessage(ctx, phone, mail, self.subject, nil, &self.settings)
	if err != nil || receipt == nil || receipt.Read == nil || receipt.Read.RepoId != self.mailboxId ||
		receipt.Read.Entry.GetAddress() != self.delivery.To[0] || receipt.Read.Entry.GetMessageId() != self.messageId ||
		receipt.Header("Message-ID") != "<"+self.messageId+">" || strings.TrimSpace(receipt.Read.Text) != self.body ||
		receipt.Read.Spam || receipt.Read.Trust != sidecar.MailTrustUntrusted {
		t.Fatalf("the old phone did not read the original sender message from Sam's burner: %v", err)
	}
	results := receipt.Read.Entry.GetAuthResults()
	if results == nil || results.GetSpf() != protocol.SpfVerdict_SPF_PASS || results.GetDkim() != protocol.DkimVerdict_DKIM_PASS ||
		results.GetDmarc() != protocol.DmarcVerdict_DMARC_PASS || results.GetChecksIncomplete() || results.GetEvidenceUnavailable() {
		t.Fatal("the retained message did not carry its verified reception-time sender evidence")
	}
	self.read = userDayPrivacyMailRead(t, receipt)
	self.requireMailboxCount(ctx, t, mail, self.read)
	self.signedFile = self.readSignedFile(ctx, t, phone.Sidecar().EvsClient())
	t.Log("One SMTP 250 yielded one verified copy, and Sam's phone supplied that exact receipt to the local review.")
	return self.read
}

// A first-page read must enumerate the entire small mailbox, and the message can match by either unique marker.
func (self *userDay3MailRetry) requireMailboxCount(ctx context.Context, t testing.TB, mail *sidecar.MailClient, expected *sidecar.MailReadArgs) {
	t.Helper()
	page, err := mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: self.settings.ListEntryCount})
	if err != nil || page == nil || page.Next != nil || page.Unreadable != 0 {
		t.Fatalf("read the complete private mailbox during the retry: %v", err)
	}
	count := 0
	for _, entry := range page.Entries {
		if entry.Entry.GetMessageId() != self.messageId && entry.Entry.GetSubject() != self.subject {
			continue
		}
		if expected == nil || entry.RepoId != self.mailboxId || !bytes.Equal(entry.Entry.GetId(), expected.Id.Bytes()) ||
			sidecar.MailYearMonthOf(entry.Entry.GetTime()) != expected.Month || entry.Entry.GetMessageId() != self.messageId {
			t.Fatal("the mailbox listed a premature or different copy of the sender's waiting message")
		}
		count++
	}
	if expected != nil && count != 1 {
		t.Fatalf("the successful sender retry left %d mailbox copies instead of one", count)
	}
}

// Opens the signed persisted version and checks the entire original SMTP payload after the receiver's added headers.
func (self *userDay3MailRetry) readSignedFile(ctx context.Context, t testing.TB, client *sidecar.EvsClient) *sidecar.EvsFileInfo {
	t.Helper()
	var wire bytes.Buffer
	file, err := client.Repo(self.mailboxId).ReadHead(ctx, &sidecar.EvsReadArgs{
		Path: sidecar.MailMessagePath(self.read.Month, self.read.Id), Fresh: true, MaxByteCount: 128 * 1024,
	}, &wire)
	if err != nil || file == nil || file.PushId == (sidecar.Id{}) || file.SignerSidecarId == (sidecar.Id{}) ||
		file.CommitVersion == 0 || !bytes.HasSuffix(wire.Bytes(), self.delivery.Message) {
		t.Fatalf("the signed mailbox file did not retain the complete original SMTP payload: %v", err)
	}
	return file
}

// Requires the recovered phone to reopen the same signed file and count one copy after the model's flag sync.
func (self *userDay3MailRetry) verifyRecovered(ctx context.Context, t testing.TB, phone *sidecar.Sidecar, mail *sidecar.MailClient) {
	t.Helper()
	self.requireMailboxCount(ctx, t, mail, self.read)
	file := self.readSignedFile(ctx, t, phone.EvsClient())
	if file.PushId != self.signedFile.PushId || file.SignerSidecarId != self.signedFile.SignerSidecarId ||
		file.Version != self.signedFile.Version || file.CommitVersion != self.signedFile.CommitVersion {
		t.Fatal("the recovered phone did not verify the original retry's signed mailbox version")
	}
}
