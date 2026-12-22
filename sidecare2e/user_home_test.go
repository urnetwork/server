//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-9 exercises the shipped Community-tier mail path with a private MX,
// paired SDK control socket and native IMAP. This fixture uses the shared EVS
// mailbox, a signed listener grant and the existing mail indexer.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
)

const home9MailSocketName = "smtp/25/mx"

// Sam reads an external message on the laptop's IMAP service and sends it back
// from the paired SDK. The originating MTA keeps later mail while the laptop's
// receiver is stopped. Sam reopens it, then moves the live receiving role to a NAS.
func TestE2eUserHome9SharedMailbox(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mxDialer := make(chan *sidecar.SocketEdgeDialer, 1)
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockSmtpedge, WorldBlockDns, WorldBlockDnsedge}
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.MailWakeHold = 4 * time.Second
			settings.mailWakeDialReady = mxDialer
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		})
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		mailSettings := DefaultWorldMailSettings()
		smoke := defaultWorldSmokeSettings()
		receiverNetwork, err := world.AddNetwork(ctx, "sam-home-mail", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		nas, laptop := receiverNetwork.Owner(), receiverNetwork.Clients[1]
		if err := worldAgeNetwork(ctx, receiverNetwork.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, receiverNetwork, false, nil); err != nil {
			t.Fatal(err)
		}
		if tier := model.NetworkTierOfFresh(ctx, receiverNetwork.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("Sam's network should be on Community, got %s", tier)
		}
		setHome9MailListener(t, ctx, world, receiverNetwork, nas, laptop, mailSettings)
		if _, err := world.InstallDeviceGate(ctx, nas, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail); err != nil {
			t.Fatal(err)
		}
		nasMail, err := world.StartMail(ctx, nas, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, nas, nasMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		if err := worldAgeMailEnable(ctx, receiverNetwork.NetworkId, smoke.Mail.SenderMailAge); err != nil {
			t.Fatal(err)
		}
		alias, err := nasMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("Sam's regular address did not open: %v", err)
		}
		address := alias.Address
		mailboxId, ok := worldMemberMailboxId(nas)
		if !ok || mailboxId != alias.MailboxRepoId {
			t.Fatal("Sam's address does not name the member's verified mailbox")
		}

		directory, err := os.MkdirTemp("", "ur-home9-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(directory)
		const instance = "home-mail"
		daemon, stopDaemon := openHome9MailDaemon(t, ctx, directory, instance, laptop.Sidecar())
		defer stopDaemon()
		appSettings := sdk.DefaultSidecarSettings()
		appSettings.Instance, appSettings.DaemonSocketDir = instance, directory
		phone, err := sdk.NewSidecarRemote(nil, appSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer phone.Close()
		device := pairHome9MailPhone(t, ctx, world, space, phone, receiverNetwork, laptop)
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := device.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close Sam's phone connection: %v", err)
			}
		}()
		phoneMail := phone.GetMail()
		if phoneMail == nil {
			t.Fatal("the paired SDK did not expose its daemon's mail")
		}

		laptopMail, err := world.StartMail(ctx, laptop, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		home9RequireMailListenerDenied(t, ctx, world, nas)
		s12SdkResult(ctx, t, "designate Sam's paired laptop for mail", func(callback sdk.SidecarResultCallback) {
			phoneMail.SetReceiverEnabled(true, callback)
		})
		awaitHome9Mail(t, ctx, mailSettings, "the laptop's signed mail indexer designation", func(ctx context.Context) bool {
			coverage, err := laptopMail.ReceiverCoverage(ctx)
			return err == nil && coverage == sidecar.MailCoverageIndexer
		})
		pin, err := worldTlsKeySpkiSha256(laptop)
		if err != nil {
			t.Fatal(err)
		}
		_, domain, _ := strings.Cut(address, "@")
		mailDns, err := world.AwaitMailDns(ctx, domain, [][]byte{pin}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sender := world.dnssec.sender
		from := sender.Address("neighbor")
		mtaSettings := *mailSettings
		mtaSettings.SenderAddress = sender.Source(worldSenderAligned)
		mtaSettings.SenderHelo = sender.settings.MtaHost
		message := func(label, subject, body string) home9MailMessage {
			return newHome9MailMessage(t, ctx, sender, mailDns, from, address, label, subject, body)
		}
		first := message("receipt", "Rehearsal room receipt", "The rehearsal room is ready for Sam.")
		deliverOfflineMailBeforeDataRetries(t, ctx, world, first.delivery, &mtaSettings)
		firstRead := readHome9MailMessage(t, ctx, world, laptop, laptopMail, first, &mtaSettings)
		credential := installMailAppCredential(t, laptopMail)
		imapAddress, _ := startMailAppListeners(t, daemon)
		cached := readHome9MailImap(t, ctx, imapAddress, credential, first)
		if !bytes.Contains(cached, []byte(firstRead.Header("Message-ID"))) {
			t.Fatal("the phone's IMAP cache did not come from the original delivery")
		}

		burner, err := laptopMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://scores.example/signup"})
		if err != nil || burner == nil || burner.Label == "" || burner.EntryId == (sidecar.Id{}) || burner.Address == address {
			t.Fatalf("the native password-manager primitive did not create a separate address and vault entry: %v", err)
		}
		entry, err := laptopMail.VaultEntry(ctx, burner.EntryId)
		if err != nil || entry.GetAddress() != burner.Address || entry.GetTitle() != "https://scores.example/signup" {
			t.Fatalf("the burner did not keep its private site and address together: %v", err)
		}

		prover, err := world.StartMailSender(ctx, laptop, laptopMail, smoke.Mail.Prover)
		if err != nil {
			t.Fatal(err)
		}
		defer prover.Stop()
		reply := home9MailDraft(address, from, "Re: "+first.subject, "Thank you for confirming the room.")
		sent := sendHome9MailSdk(t, ctx, phoneMail, reply)
		if !sent.Ok {
			t.Fatalf("the paired SDK's reply was refused: %s", sent.Message)
		}
		sendId, err := sidecar.ParseId(sent.Value)
		if err != nil {
			t.Fatalf("the paired SDK returned no committed reply id: %v", err)
		}
		result, err := world.AwaitMailSendResult(ctx, prover, laptopMail, sendId, func(result *sidecar.SmtpSendResult) bool {
			return len(result.Domains) == 1 && result.Domains[0].Outcome == sidecar.SmtpOutcomeSent
		}, mailSettings)
		if err != nil || result.Domains[0].Domain != sender.Domain() {
			t.Fatalf("Sam's reply did not reach the private correspondent: %v", err)
		}
		transactions := sender.Mx().Transactions()
		if len(transactions) != 1 || !transactions[0].Secure || !slices.Contains(transactions[0].Recipients, "<"+from+">") ||
			!bytes.Contains(transactions[0].Message, []byte(reply.Body)) {
			t.Fatal("Sam's reply lost its content, recipient or private TLS delivery")
		}
		t.Log("the paired SDK sent Sam's reply to the private MX, and the phone's IMAP view kept the original delivery")

		// The laptop's services are stopped before either fresh message reaches DATA.
		prover.Stop()
		stopDaemon()
		laptopMail.Close()
		zone, err := worldDeviceZone(ctx, nas)
		if err != nil {
			t.Fatal(err)
		}
		route, err := model.GetMailRoute(ctx, model.MailRouteName(zone.Root, mailDns.MxHost))
		if err != nil || route == nil || route.NetworkId != receiverNetwork.NetworkId {
			t.Fatalf("Sam's MX lost its signed route while the receiver was unavailable: %v", err)
		}
		edgeDialer := home9MailEdgeDialer(t, ctx, mxDialer)
		awaitHome9MailNoReceiver(t, ctx, edgeDialer, route, mailSettings)
		waiting := []home9MailMessage{
			message("booking", "An updated rehearsal booking", "The rehearsal is now on Thursday."),
			message("access", "The new studio entry time", "The studio opens at six."),
		}
		for _, pending := range waiting {
			if err := world.DeliverMail(ctx, pending.delivery, &mtaSettings); !offlineMailStartTlsRefused(err) {
				t.Fatalf("the sleeping receiver's first attempt crossed STARTTLS: %v", err)
			}
			requireOfflineMailTemporaryReply(t, ctx, world, pending.delivery, &mtaSettings)
		}
		nasEvs, err := nas.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if count := countOfflineMailDeposits(t, ctx, nasEvs.Repo(mailboxId), laptop.Sidecar().Identity().SidecarId, nil); count != 0 {
			t.Fatalf("the sleeping receiver left %d unconsumed deposits after temporary SMTP refusals", count)
		}
		requireHome9Inbox(t, ctx, nasMail, first.subject)
		awaitHome9Mail(t, ctx, mailSettings, "the old IMAP listener to close", func(ctx context.Context) bool {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", imapAddress)
			if err == nil {
				conn.Close()
			}
			return err != nil
		})
		if !bytes.Contains(cached, []byte(first.body)) {
			t.Fatal("the test phone could not read its previous cache while offline")
		}
		draft := home9MailDraft(address, address, "Sam's offline rehearsal note", "Bring the blue score on Thursday.")
		if result := sendHome9MailSdk(t, ctx, phoneMail, draft); result.Ok || result.Code != "MAIL_UNAVAILABLE" || result.Value != "" {
			t.Fatalf("the sleeping daemon did not leave the app's draft unsent: %+v", result)
		}
		requireHome9Inbox(t, ctx, nasMail, first.subject)
		t.Log("the missing receiver left both later messages with their sender and the draft with the app")

		restartHome9MailDevice(t, ctx, world, laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail)
		if key, err := worldTlsKeySpkiSha256(laptop); err != nil || !bytes.Equal(key, pin) {
			t.Fatalf("the laptop's restart changed the receiver's pinned key: %v", err)
		}
		laptopMail, err = world.StartMail(ctx, laptop, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		_, stopRestoredDaemon := openHome9MailDaemon(t, ctx, directory, instance, laptop.Sidecar())
		defer stopRestoredDaemon()
		for _, pending := range waiting {
			deliverOfflineMailBeforeDataRetries(t, ctx, world, pending.delivery, &mtaSettings)
			readHome9MailMessage(t, ctx, world, laptop, laptopMail, pending, &mtaSettings)
		}
		submitted := sendHome9MailSdk(t, ctx, phoneMail, draft)
		if !submitted.Ok {
			t.Fatalf("the paired phone could not send its retained draft after reconnecting: %s", submitted.Message)
		}
		draftSendId, err := sidecar.ParseId(submitted.Value)
		if err != nil {
			t.Fatalf("the paired SDK returned no committed draft id: %v", err)
		}
		// Submission saves the Sent copy before the Inbox receives its deposit.
		var received *sidecar.MailViewEntry
		awaitHome9Mail(t, ctx, mailSettings, "the retained draft's deposit in Sam's Inbox", func(ctx context.Context) bool {
			page, err := laptopMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: mailSettings.ListEntryCount})
			if err != nil {
				return false
			}
			for _, entry := range page.Entries {
				if entry.Entry.GetSubject() == draft.Subject {
					received = entry
					return true
				}
			}
			return false
		})
		receivedId, err := sidecar.IdFromBytes(received.Entry.GetId())
		if err != nil || receivedId == draftSendId || received.RepoId != mailboxId {
			t.Fatalf("the Inbox deposit did not have its own id in Sam's mailbox: %v", err)
		}
		local, err := laptopMail.Read(ctx, &sidecar.MailReadArgs{Month: sidecar.MailYearMonthOf(received.Entry.GetTime()), Id: receivedId})
		if err != nil {
			t.Fatalf("open the retained draft's delivered copy: %v", err)
		}
		if local.Trust != sidecar.MailTrustMember || local.Label != "member-signed" || strings.TrimSpace(local.Text) != draft.Body {
			t.Fatalf("the Inbox copy did not preserve the member-signed draft, trust %s, label %s", local.Trust, local.Label)
		}
		requireHome9Inbox(t, ctx, laptopMail, first.subject, waiting[0].subject, waiting[1].subject, draft.Subject)
		t.Log("the restored laptop ingested the phone's draft as one member-signed Inbox message")

		// Shared-EVS compatibility handoff. Signed policy transfers the right
		// to listen, and the NAS opens the same mailbox as a designated mail indexer.
		s12SdkResult(ctx, t, "retire the laptop's receiver designation", func(callback sdk.SidecarResultCallback) {
			phoneMail.SetReceiverEnabled(false, callback)
		})
		stopRestoredDaemon()
		laptopMail.Close()
		awaitHome9MailNoReceiver(t, ctx, edgeDialer, route, mailSettings)
		setHome9MailListener(t, ctx, world, receiverNetwork, nas, nas, mailSettings)
		restartHome9MailDevice(t, ctx, world, nas)
		nasMail, err = world.StartMail(ctx, nas, true, mailSettings)
		if err != nil {
			t.Fatalf("start mail on Sam's restarted NAS: %v", err)
		}
		// StartMail returns before its first pass binds the verified EVS and ACL state.
		awaitHome9Mail(t, ctx, mailSettings, "the restored NAS to bind mail and accept its designation", func(ctx context.Context) bool {
			err := nasMail.SetReceiverEnabled(ctx, true, sidecar.SidecarActConfirmed, nil)
			if err != nil && !errors.Is(err, sidecar.ErrMailUnbound) {
				t.Fatalf("designate Sam's NAS to receive mail: %v", err)
			}
			return err == nil
		})
		if _, err := world.AwaitMailReceiver(ctx, nas, nasMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		awaitHome9Mail(t, ctx, mailSettings, "the NAS's signed mail indexer designation", func(ctx context.Context) bool {
			coverage, err := nasMail.ReceiverCoverage(ctx)
			return err == nil && coverage == sidecar.MailCoverageIndexer
		})
		home9RequireMailListenerDenied(t, ctx, world, laptop)
		nasPin, err := worldTlsKeySpkiSha256(nas)
		if err != nil || bytes.Equal(nasPin, pin) {
			t.Fatalf("the NAS did not obtain its own receiver key: %v", err)
		}
		nasRoute, err := world.AwaitMailDns(ctx, domain, [][]byte{nasPin}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The verified DNS answer can still contain the retiring key. Pin
		// this delivery to the new receiver so a stale listener cannot pass it.
		nasRoute.TlsaSpkiSha256s = [][]byte{nasPin}
		after := newHome9MailMessage(t, ctx, sender, nasRoute, from, address, "nas", "Mail after the receiver moved", "The rehearsal organizer found the new receiver.")
		deliverOfflineMailBeforeDataRetries(t, ctx, world, after.delivery, &mtaSettings)
		afterRead := readHome9MailMessage(t, ctx, world, nas, nasMail, after, &mtaSettings)
		original := readHome9MailMessage(t, ctx, world, nas, nasMail, first, &mtaSettings)
		if afterRead.Read.RepoId != firstRead.Read.RepoId || original.Read.RepoId != firstRead.Read.RepoId ||
			!bytes.Equal(original.Entry.Entry.GetId(), firstRead.Entry.Entry.GetId()) {
			t.Fatal("the newly authorized receiver did not keep the original mailbox and message identity")
		}
		requireHome9Inbox(t, ctx, nasMail, first.subject, waiting[0].subject, waiting[1].subject, draft.Subject, after.subject)
		t.Log("the NAS presented its own DANE key and opened the original mailbox history")

		other, err := world.AddNetwork(ctx, "rehearsal-organizer", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, other.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, other, false, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, other, other.Owner(), worldAclPolicy(smoke.Mail.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		smoke.Mail.SendSubject = "The organizer's different-network message"
		smoke.Mail.SendBody = "The organizer confirmed Thursday from their own network."
		worldSmokeMailOutbound(t, world, smoke, other, &worldSmokeMailbox{
			Network: receiverNetwork, Address: address, Reader: nas, Mail: nasMail, MailboxId: mailboxId,
		})
		requireHome9Inbox(t, ctx, nasMail, first.subject, waiting[0].subject, waiting[1].subject, draft.Subject, after.subject, smoke.Mail.SendSubject)
	})
}

// Saves one named inbound delivery and the exact bytes the sender will retry.
type home9MailMessage struct {
	delivery *WorldMailDelivery
	subject  string
	id       string
	body     string
}

// Makes a normal DKIM-signed message on the private sender's domain.
func newHome9MailMessage(t testing.TB, ctx context.Context, sender *worldInternetSender, route *WorldMailDns, from, to, label, subject, body string) home9MailMessage {
	t.Helper()
	id := label + "@" + sender.Domain()
	message, err := sender.Message(ctx, worldSenderAligned, from, to, subject, id, body)
	if err != nil {
		t.Fatal(err)
	}
	return home9MailMessage{
		delivery: &WorldMailDelivery{Dns: route, From: from, To: []string{to}, Message: message},
		subject:  subject, id: id, body: body,
	}
}

// Checks the reader's actual mail view and message body after a wire acceptance.
func readHome9MailMessage(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device, client *sidecar.MailClient, message home9MailMessage,
	settings *WorldMailSettings) *WorldMailMessage {
	t.Helper()
	read, err := world.AwaitMailMessage(ctx, device, client, message.subject, nil, settings)
	if err != nil {
		t.Fatalf("read %q in Sam's mailbox: %v", message.subject, err)
	}
	worldSmokeMailCheck(t, device, read, message.delivery.From, message.id, message.body, sidecar.MailTrustUntrusted)
	return read
}

// The Inbox holds exactly one row per subject through the receiver's return and handoff.
func requireHome9Inbox(t testing.TB, ctx context.Context, client *sidecar.MailClient, subjects ...string) {
	t.Helper()
	page, err := client.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox, Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	var actual []string
	for _, row := range page.Entries {
		actual = append(actual, row.Entry.GetSubject())
	}
	slices.Sort(actual)
	want := slices.Clone(subjects)
	slices.Sort(want)
	if page.Next != nil || !slices.Equal(actual, want) {
		t.Fatalf("Sam's Inbox has %q, expected exactly %q", actual, want)
	}
}

// The real IMAP client keeps only the exact preview it fetched from the laptop.
func readHome9MailImap(t testing.TB, ctx context.Context, address, secret string, message home9MailMessage) []byte {
	t.Helper()
	client := dialMailAppImap(t, ctx, address)
	defer client.Close()
	if err := client.Login(sidecar.MailLocalCredentialUser, secret).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	uid := mailAppSearchSubject(t, client, message.subject, 1)[0]
	section := &imap.FetchItemBodySection{Peek: true}
	fetched, err := client.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil || len(fetched) != 1 {
		t.Fatalf("Sam's IMAP search did not open the one received message: %v", err)
	}
	return bytes.Clone(fetched[0].FindBodySection(section))
}

// Previews and installs one signed listener grant, then checks the rule held by the owner's follower.
func setHome9MailListener(t testing.TB, ctx context.Context, world *World, network *WorldNetwork, owner, receiver *sidecart3.T3Device, settings *WorldMailSettings) {
	t.Helper()
	receiverId := receiver.Sidecar().Identity().SidecarId
	policy := worldAclPolicy(
		`{"src":["autogroup:member"],"dst":["mail:*"],"allow":["listen","send"]}`,
		fmt.Sprintf(`{"src":["sidecar:%s"],"dst":["sock:%s"],"allow":["listen"]}`, receiverId, home9MailSocketName),
	)
	awaitHome9Mail(t, ctx, settings, "the exact-head save of Sam's listener grant", func(ctx context.Context) bool {
		_, err := world.SaveAclPolicy(ctx, network, owner, policy)
		if errors.Is(err, sidecar.ErrAclSaveStale) {
			// The stale preview wrote nothing. SaveAclPolicy makes a fresh preview on the next attempt.
			t.Log("Sam previewed the listener grant again after the signed config head moved")
			return false
		}
		if err != nil {
			t.Fatalf("select the authorized mail listener: %v", err)
		}
		return true
	})
	awaitHome9Mail(t, ctx, settings, "the owner's verified listener rule", func(context.Context) bool {
		follower := owner.Follower()
		state := follower.VerifiedState()
		if state == nil {
			return false
		}
		acl, err := state.Acl()
		if err != nil {
			t.Fatalf("read Sam's verified listener policy: %v", err)
		}
		decision := acl.MayListen(sidecar.AclSidecarSubject(receiverId), sidecar.AclSocketName{PublicName: home9MailSocketName}, time.Now())
		local := follower.AclLocal()
		if !decision.Allowed || decision.Rule == nil || local == nil || local.Rule(decision.Rule.GetRuleId()) == nil {
			return false
		}
		grants := 0
		for _, rule := range local.Rules {
			if slices.Contains(rule.Sockets, home9MailSocketName) {
				grants++
			}
		}
		if grants != 1 {
			t.Fatalf("Sam's verified policy holds %d SMTP listener grants, want one", grants)
		}
		return true
	})
}

// A different consented device still needs the signed listener permission.
func home9RequireMailListenerDenied(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device) {
	t.Helper()
	listener, err := world.Listen(ctx, device, home9MailSocketName, nil, nil)
	if listener != nil {
		listener.Close()
	}
	if !errors.Is(err, sidecar.ErrSocketDenied) {
		t.Fatalf("the other device's SMTP listen did not receive the signed policy refusal: %v", err)
	}
}

// Gets the actual edge-side authorized dialer, not an observer's route guess.
func home9MailEdgeDialer(t testing.TB, ctx context.Context, ready <-chan *sidecar.SocketEdgeDialer) *sidecar.SocketEdgeDialer {
	t.Helper()
	select {
	case dialer := <-ready:
		return dialer
	case <-ctx.Done():
		t.Fatalf("wait for the MX dialer: %v", ctx.Err())
		return nil
	}
}

// Waits for a real mail operation's observable asynchronous state change.
func awaitHome9Mail(t testing.TB, ctx context.Context, settings *WorldMailSettings, phase string, ready func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for !ready(ctx) {
		select {
		case <-time.After(settings.RetryInterval):
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", phase, ctx.Err())
		}
	}
}

// Waits for the real socket service to stop returning the receiver, after its close or unlisten.
func awaitHome9MailNoReceiver(t testing.TB, ctx context.Context, dialer *sidecar.SocketEdgeDialer, route *model.MailRoute, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	request := &sidecar.SocketEdgeDialRequest{
		NetworkId: sidecar.Id(route.NetworkId), NetworkLabel: route.Label,
		Name: (&mxedgeservice.MailRoute{Host: route.Host}).SocketName(), Protocol: mxedgeservice.MxFindProtocol,
	}
	for {
		stream, err := dialer.Dial(ctx, request)
		if stream != nil {
			stream.Close()
		}
		if errors.Is(err, sidecar.ErrSocketNoListener) {
			return
		}
		if err != nil && !errors.Is(err, sidecar.ErrSocketUnavailable) {
			t.Fatalf("the MX could not observe the receiver's unlisten: %v", err)
		}
		select {
		case <-time.After(settings.RetryInterval):
		case <-ctx.Done():
			t.Fatalf("the MX kept finding the retired listener: %v", ctx.Err())
		}
	}
}

// Restarts the enrolled device and discards the world's registration marker for its old run.
func restartHome9MailDevice(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device, acts ...sidecar.SidecarActionKind) {
	t.Helper()
	if err := device.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	world.socketsLock.Lock()
	delete(world.socketsStarted, device)
	world.socketsLock.Unlock()
	if len(acts) > 0 {
		if _, err := world.InstallDeviceGate(ctx, device, acts...); err != nil {
			t.Fatal(err)
		}
	} else if _, err := world.InstallApprovalGate(ctx, device); err != nil {
		t.Fatal(err)
	}
}

// The native app group pairs only the hosted laptop selected by the child's network.
type home9MailPairTarget struct {
	core          *sidecar.Sidecar
	retryInterval time.Duration
}

// Reuses native Pair and returns the real credential generation the core bound.
func (self *home9MailPairTarget) PairChild(ctx context.Context, childJwt string) (*sidecar.DaemonPairReply, error) {
	networkId, ok := sidecar.DaemonPairNetwork(childJwt)
	if !ok || networkId != self.core.Identity().NetworkId {
		return nil, sidecar.ErrSidecarPairToken
	}
	if err := self.core.Pair(ctx, childJwt); err != nil {
		return nil, err
	}
	generation := self.core.BoundGeneration()
	for {
		status := self.core.Status()
		if status.State == sidecar.SidecarStateOnline && status.Generation == generation {
			return &sidecar.DaemonPairReply{NetworkId: networkId, Generation: generation}, nil
		}
		select {
		case <-time.After(self.retryInterval):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Uses the native control socket, pair method, send methods and local mail listeners.
// The CLI's status and indexer delivery are wired to the underlying enrolled core.
func openHome9MailDaemon(t testing.TB, ctx context.Context, directory, instance string, core *sidecar.Sidecar) (*sidecar.Daemon, func()) {
	t.Helper()
	local := sidecar.DefaultSidecarSettings().LocalSettings
	local.FirstPort = 0
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance)), Local: local, Listen: []string{"127.0.0.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	stop := sync.OnceFunc(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Sam's local mail service: %v", err)
		}
	})
	t.Cleanup(stop)
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	pairTarget := &home9MailPairTarget{core: core, retryInterval: DefaultWorldMailSettings().RetryInterval}
	methods := append(sidecar.DaemonMailSendMethods(nil), sidecar.DaemonPairMethod(pairTarget), sidecar.DaemonEventsMethod(daemon.Events()),
		&sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			state, identity := core.Status(), core.Identity()
			if identity == nil {
				return map[string]any{"state": state.State, "reason": state.Reason, "generation": state.Generation}, nil
			}
			row := map[string]any{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId, "state": state.State, "reason": state.Reason, "generation": state.Generation,
			}
			return map[string]any{"state": state.State, "reason": state.Reason, "generation": state.Generation, "networks": []any{row}}, nil
		}},
		&sidecar.DaemonMethod{Name: "indexer.designate", Network: true, Confirm: true, Handler: home9MailDesignation(true)},
		&sidecar.DaemonMethod{Name: "indexer.retire_scope", Network: true, Confirm: true, Handler: home9MailDesignation(false)},
	)
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return daemon, stop
}

// The SDK's two confirmed indexer methods reach the real mail designation on the hosted Sidecar.
func home9MailDesignation(enabled bool) func(context.Context, *sidecar.DaemonCall) (any, error) {
	return func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		var args struct {
			Scope    protocol.IndexerScope     `json:"scope"`
			Services []protocol.IndexerService `json:"services"`
		}
		if err := json.Unmarshal(call.Params, &args); err != nil {
			return nil, err
		}
		if args.Scope != protocol.IndexerScope_INDEXER_SCOPE_MEMBER ||
			(enabled && !slices.Equal(args.Services, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MAIL})) ||
			(!enabled && len(args.Services) != 0) {
			return nil, errors.New("expected the SDK's member mail designation")
		}
		client, err := call.Sidecar.Mail()
		if err != nil {
			return nil, err
		}
		return map[string]any{}, client.SetReceiverEnabled(ctx, enabled, sidecar.SidecarActConfirmed, nil)
	}
}

// Mints the actual SDK parent device and pairs its child to Sam's existing laptop identity.
func pairHome9MailPhone(t testing.TB, ctx context.Context, world *World, space *sdk.NetworkSpace, app *sdk.Sidecar, network *WorldNetwork,
	laptop *sidecart3.T3Device) *sdk.DeviceLocal {
	t.Helper()
	root, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	if err != nil || signIn == nil || root == "" {
		t.Fatalf("open Sam's synthetic account session: %v", err)
	}
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(root)
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Sam's phone", DeviceSpec: "private mail fixture"})
	api.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ClientId == nil || parent.ByClientJwt == "" {
		t.Fatalf("open Sam's SDK phone parent: %v", err)
	}
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider, settings.ProvideExtenderEnabled, settings.EnableRpc = false, false, false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Sam's phone", "private mail fixture", "home-mail", sdk.NewId(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(device.Close)
	before := laptop.Sidecar().Identity()
	s12SdkResult(ctx, t, "pair Sam's SDK app through the native daemon", func(callback sdk.SidecarResultCallback) {
		app.EnrollWithDevice(device, callback)
	})
	if paired := app.GetSidecarId(); paired == nil || paired.String() != before.SidecarId.String() {
		t.Fatal("the phone did not pair to Sam's existing laptop")
	}
	bindings, err := model.GetSidecarCurrentClients(ctx, []server.Id{server.Id(before.SidecarId)})
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings[server.Id(before.SidecarId)]
	if binding == nil || binding.Generation != before.Generation+1 || binding.ClientId == server.Id(before.ClientId) {
		t.Fatal("the laptop did not bind the phone's new child client generation")
	}
	parentId, err := server.ParseId(parent.ClientId.String())
	if err != nil {
		t.Fatal(err)
	}
	claims, err := session.ParseByJwt(ctx, world.T3().Api().ClientToken(sidecar.Id(binding.ClientId)))
	if err != nil || claims.RootClientId == nil || *claims.RootClientId != parentId || claims.NetworkId != network.NetworkId ||
		claims.ClientId == nil || *claims.ClientId != binding.ClientId ||
		!claims.AdminRefused || !claims.StrictExp {
		t.Fatal("the paired laptop's new client did not keep the phone parent's scope")
	}
	return device
}

// An unsent draft remains with the app when the receiver cannot be reached.
func home9MailDraft(from, to, subject, body string) *sdk.SidecarDraft {
	recipients := sdk.NewStringList()
	recipients.Add(to)
	return &sdk.SidecarDraft{From: from, To: recipients, Subject: subject, Body: body}
}

// Takes the SDK's terminal send result without converting a temporary offline result into a successful send.
func sendHome9MailSdk(t testing.TB, ctx context.Context, mail *sdk.SidecarMail, draft *sdk.SidecarDraft) *sdk.SidecarResult {
	t.Helper()
	type answer struct {
		result *sdk.SidecarResult
		err    error
	}
	answers := make(chan answer, 1)
	mail.Send(draft, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		answers <- answer{result: result, err: err}
	}))
	select {
	case got := <-answers:
		if got.err != nil || got.result == nil {
			t.Fatalf("the SDK did not return a send result: %v", got.err)
		}
		return got.result
	case <-ctx.Done():
		t.Fatalf("wait for the SDK send result: %v", ctx.Err())
		return nil
	}
}
