//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAIL-1's sender-owned retry when neither enrolled device is wakeable. A
// receiver with an advertised key starts later, and another device reads the
// accepted message from the original mailbox after both receiver and EVS stop.
func TestE2eUserMail1(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == "store" {
		runUserMail1Store(t)
		return
	}
	qualification := userMail1QualificationFor(t)
	closing := newCaseClose(t, "MAIL-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
		settings.SidecarYamlLines = []string{
			fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
			"  wake: {enabled: true}",
		}
		settings.MailWakeHold = 4 * time.Second
		settings.mailWakeDialReady = make(chan *sidecar.SocketEdgeDialer, 1)
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		joinUserMailWorld(closing, settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-receive-mail", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		fixture := defaultWorldSmokeMailSettings()
		if err := worldAgeNetwork(ctx, network.NetworkId, fixture.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if qualification != nil {
			if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
				t.Fatalf("provision Sam's verified Pro entitlement for hosted mail: %v", err)
			}
			t.Log("Sam's mail uses the verified Pro network and hosted EVS")
		}
		if _, err := world.SaveAclPolicy(ctx, network, laptop, worldAclPolicy(fixture.AclGrants...)); err != nil {
			t.Fatal(err)
		}
		aliasGate, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, phone); err != nil {
			t.Fatal(err)
		}

		laptopIdentity, phoneIdentity := laptop.Sidecar().Identity(), phone.Sidecar().Identity()
		if laptopIdentity == nil || phoneIdentity == nil || laptopIdentity.SidecarId == phoneIdentity.SidecarId {
			t.Fatal("the laptop and phone must be distinct enrolled devices")
		}
		for _, identity := range []*sidecar.SidecarIdentity{laptopIdentity, phoneIdentity} {
			row, err := model.GetPushToken(ctx, server.Id(identity.ClientId))
			if err != nil || row != nil {
				t.Fatalf("device %s should have no registered push token: %v", identity.SidecarId, err)
			}
			_, cached, err := world.T3().Host().Redis.Get(ctx, pushservice.HintTokenKey(connect.Id(identity.ClientId)))
			if err != nil || cached {
				t.Fatalf("device %s should have no cached wake token: %v", identity.SidecarId, err)
			}
		}

		mailSettings := DefaultWorldMailSettings()
		sender := world.dnssec.sender
		doh := &offlineMailDoh{
			base:     world.dnssec,
			changed:  sidecartest.NewFakeMailZone(sidecar.RealClock{}),
			domain:   sender.Domain(),
			selector: sidecartest.MailDkimKeyName(sender.settings.DkimSelector, sender.Domain()),
		}
		doh.changed.AddTxt(doh.domain, "v=spf1 -all")
		doh.changed.Fail(doh.selector, dnsmessage.TypeTXT, sidecartest.FakeMailZoneNxDomain)
		mailSettings.ReceiverDoh = doh
		// Leave the accepted deposit standing while inspecting it through EVS.
		holdIngest := *mailSettings
		holdIngest.IngestDepositMaxByteCount = 1
		laptopMail, err := world.StartMail(ctx, laptop, false, &holdIngest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		mailbox, ok := worldMemberMailboxId(laptop)
		if !ok {
			t.Fatal("the laptop has no mailbox in its verified state")
		}
		ownerEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := worldDeviceZone(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		domain := strings.TrimSuffix(zone.Apex(), ".")
		if qualification != nil && (!strings.HasSuffix(domain, ".example") ||
			!strings.HasSuffix(sender.Domain(), ".example")) {
			t.Fatal("MAIL-1 scheduled sender and recipient domains must be reserved examples")
		}
		recipient := "sam@" + domain
		alias, err := laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || alias == nil || !alias.Known || alias.Address != recipient || alias.MailboxRepoId != mailbox || aliasGate.ApprovedCount() != 1 {
			t.Fatalf("creating Sam's inbox address in the enrolled mailbox: %+v, %v", alias, err)
		}

		publishOfflineMailKey(t, ctx, world, phone, zone)
		if _, err := model.ProjectMailRoutes(ctx, network.NetworkId, zone.Root); err != nil {
			t.Fatal(err)
		}
		key, err := phone.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		mailDns, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
		if err != nil || mailDns.MxHost != "mx."+domain {
			t.Fatalf("Sam's signed MX and TLSA route: %+v, %v", mailDns, err)
		}
		phoneId := phoneIdentity.SidecarId
		route, err := model.GetMailRoute(ctx, model.MailRouteName(world.HostsSettings().DnsRoot, mailDns.MxHost))
		if err != nil || route == nil || route.NetworkId != network.NetworkId || len(route.ReceiverSidecarIds) != 1 || route.ReceiverSidecarIds[0] != server.Id(phoneId) {
			t.Fatalf("the projected route to the sleeping phone: %+v, %v", route, err)
		}
		requireOfflineMailMissingListener(t, ctx, settings.mailWakeDialReady, route)
		requireOfflineMailCount(t, ctx, laptopMail, 0)
		laptopMail.Close()

		const subject = "A message waiting at the sender"
		body := "This message was sent again when Sam’s phone could receive it. " +
			world.T3().Net().Capture().CanaryText("a message that waited at its sender")
		from := sender.Address("correspondent")
		messageId := "sam-retry@" + sender.Domain()
		message, err := sender.Message(ctx, worldSenderAligned, from, recipient, subject, messageId, body)
		if err != nil {
			t.Fatal(err)
		}
		delivery := &WorldMailDelivery{Dns: mailDns, From: from, To: []string{recipient}, Message: message}
		deliverySettings := *mailSettings
		deliverySettings.SenderAddress = sender.Source(worldSenderAligned)
		deliverySettings.SenderHelo = sender.settings.MtaHost
		// The first plaintext probe has no failed STARTTLS in the edge's memory.
		requireUserMailPlaintextRefusal(t, ctx, world, from, &deliverySettings)
		if err := world.DeliverMail(ctx, delivery, &deliverySettings); !offlineMailStartTlsRefused(err) {
			t.Fatalf("the first sender attempt should stop at STARTTLS while the phone sleeps: %v", err)
		}
		requireOfflineMailTemporaryReply(t, ctx, world, delivery, &deliverySettings)
		requireNoUserMailDeposit(t, ctx, ownerEvs.Repo(mailbox), phoneId)
		t.Log("the MX returned SMTP 530 before STARTTLS failed and 451 afterward, leaving no deposit")
		qualification.interruptMxAt(t, ctx, world, userMail1AfterDeferral, delivery.Dns.MxHost, &deliverySettings)

		phoneMail, err := world.StartMail(ctx, phone, true, &holdIngest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, phone, phoneMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		qualification.interruptMxAt(t, ctx, world, userMail1AfterReceiverReady, delivery.Dns.MxHost, &deliverySettings)
		if err := awaitMailDepositRight(ctx, phone, &mailMailbox{Name: "Sam's inbox", Network: &mailNetwork{WorldNetwork: network}, RepoId: mailbox}, mailSettings); err != nil {
			t.Fatal(err)
		}
		requireNoUserMailDeposit(t, ctx, ownerEvs.Repo(mailbox), phoneId)
		qualification.interruptMxAt(t, ctx, world, userMail1BeforeSenderRetry, delivery.Dns.MxHost, &deliverySettings)
		if err := world.DeliverMail(ctx, delivery, &deliverySettings); err != nil {
			t.Fatalf("the sender's retry did not receive SMTP 250 after DATA: %v", err)
		}
		if doh.queries.Load() == 0 {
			t.Fatal("receiving the message did not consult the sender's DNS")
		}
		var accepted sidecar.Id
		if count := countOfflineMailDeposits(t, ctx, ownerEvs.Repo(mailbox), phoneId, func(deposit *sidecar.EvsDeposit, clear []byte) {
			accepted = sidecar.Id(deposit.EntryId)
			requireOfflineMailEvidence(t, deposit, clear, message, phoneId, recipient)
		}); count != 1 || accepted == (sidecar.Id{}) {
			t.Fatalf("the sender's single SMTP 250 left %d deposits in Sam's mailbox", count)
		}
		t.Log("the sender's retry used the phone's TLSA key and received one SMTP 250 for a signed deposit")
		closing.Effects().Did(userMail1ListEffect, messageId)

		phoneMail.Close()
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if count := countOfflineMailDeposits(t, ctx, ownerEvs.Repo(mailbox), phoneId, func(deposit *sidecar.EvsDeposit, clear []byte) {
			if sidecar.Id(deposit.EntryId) != accepted {
				t.Fatalf("EVS reopened deposit %s, want %s", sidecar.Id(deposit.EntryId), accepted)
			}
			requireOfflineMailEvidence(t, deposit, clear, message, phoneId, recipient)
		}); count != 1 {
			t.Fatalf("restarted EVS has %d copies of the accepted deposit", count)
		}
		doh.replaced.Store(true)
		checkOfflineMailChangedDNS(t, ctx, doh, delivery, &deliverySettings)
		queriesBeforeRead := doh.queries.Load()

		previous := laptop.Sidecar()
		if err := laptop.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		reopened := laptop.Sidecar()
		reopenedIdentity := reopened.Identity()
		if reopened == previous || reopenedIdentity == nil || reopenedIdentity.NetworkId != laptopIdentity.NetworkId ||
			reopenedIdentity.SidecarId != laptopIdentity.SidecarId || reopenedIdentity.ClientId != laptopIdentity.ClientId {
			t.Fatal("the new laptop run did not reopen its enrolled identity")
		}
		// World tracks sockets by enrolled device. This is a new device run.
		world.socketsLock.Lock()
		delete(world.socketsStarted, laptop)
		world.socketsLock.Unlock()
		laptopMail, err = world.StartMail(ctx, laptop, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		got, err := world.AwaitMailMessage(ctx, laptop, laptopMail, subject, nil, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		worldSmokeMailCheck(t, laptop, got, from, messageId, body, sidecar.MailTrustUntrusted)
		results := got.Entry.Entry.GetAuthResults()
		if got.Read.RepoId != mailbox || !bytes.Equal(got.Entry.Entry.GetId(), accepted.Bytes()) || results == nil ||
			results.GetSpf() != protocol.SpfVerdict_SPF_PASS || results.GetDkim() != protocol.DkimVerdict_DKIM_PASS ||
			results.GetDmarc() != protocol.DmarcVerdict_DMARC_PASS || results.GetChecksIncomplete() || results.GetEvidenceUnavailable() {
			t.Fatalf("the laptop's signed mailbox entry and original reception results: repo %s, results %+v", got.Read.RepoId, results)
		}
		if got.Read.Label != "opportunistic" || got.Read.LabelStatement == "" {
			t.Fatalf("the unlisted sender's reception label and basis: %q, %q", got.Read.Label, got.Read.LabelStatement)
		}
		if queries := doh.queries.Load() - queriesBeforeRead; queries != 0 {
			t.Fatalf("reopening and reading the inbox made %d fresh sender DNS queries", queries)
		}
		requireOfflineMailCount(t, ctx, laptopMail, 1)
		t.Log("the laptop read the single original acceptance after EVS restarted and sender DNS changed")
		closing.Effects().Read(userMail1ListEffect, userMailListed(laptopMail, sidecar.MailFolderAll, ""))
		closing.Screens().Showed("Sam's laptop", "the message", got.Read.Text+"\n"+got.Read.LabelStatement)
		closing.Screens().Says("Sam's laptop", "the message", "when Sam’s phone could receive it", got.Read.LabelStatement)
		leaveOutUserMailReads(closing)
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.completed = true
		}
	})
}

const (
	userMail1AfterDeferral      = "after the sender's temporary deferral"
	userMail1AfterReceiverReady = "after the phone's receiver is ready"
	userMail1BeforeSenderRetry  = "before the sender's retry"
)

type userMail1Qualification struct {
	mxCutAt   string
	mxCuts    int
	completed bool
}

func userMail1QualificationFor(t *testing.T) *userMail1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MAIL-1 scheduling requires a hosted stack run, an explicit chaos mode, and a canonical decimal seed")
	}
	qualification := &userMail1Qualification{}
	chaos := chaosMode == "1"
	wantCuts := 0
	if chaos {
		checkpoints := [...]string{userMail1AfterDeferral, userMail1AfterReceiverReady, userMail1BeforeSenderRetry}
		qualification.mxCutAt = checkpoints[seed%uint64(len(checkpoints))]
		wantCuts = 1
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if !qualification.completed || qualification.mxCuts != wantCuts {
			t.Fatalf("MAIL-1 completed=%t and witnessed %d MX interruptions, want %d",
				qualification.completed, qualification.mxCuts, wantCuts)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-1","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, chaos, qualification.mxCuts)
	})
	return qualification
}

func (qualification *userMail1Qualification) interruptMxAt(t testing.TB, ctx context.Context, world *World, checkpoint, mxHost string, settings *WorldMailSettings) {
	t.Helper()
	if qualification == nil || qualification.mxCutAt != checkpoint {
		return
	}
	block := world.Block(WorldBlockMxedge)
	target := netip.AddrPortFrom(world.settings.LbAddress, worldMailPort)
	listener, err := netip.ParseAddrPort(block.DirectAddress(worldMailPort))
	if err != nil || !listener.Addr().IsLoopback() {
		t.Fatalf("the private MX listener must be on loopback: %s, %v", listener, err)
	}
	runsBefore := block.RunCount()
	requireUserMail1MxGreeting(t, ctx, world, target, mxHost, settings)

	if err := world.Stop(WorldBlockMxedge); err != nil {
		t.Fatalf("stop the private MX edge %s: %v", checkpoint, err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", listener.String())
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("the MX listener must refuse a fresh TCP connection while stopped: %v", err)
	}
	t.Logf("the stopped private MX listener refused a fresh TCP connection %s", checkpoint)

	if err := world.Start(WorldBlockMxedge); err != nil {
		t.Fatalf("restart the private MX edge: %v", err)
	}
	if got := block.RunCount(); got != runsBefore+1 {
		t.Fatalf("the MX edge started %d times, want %d", got, runsBefore+1)
	}
	requireUserMail1MxGreeting(t, ctx, world, target, mxHost, settings)
	qualification.mxCuts++
	t.Logf("a fresh private SMTP connection reached the restarted MX and saw STARTTLS %s", checkpoint)
}

func requireUserMail1MxGreeting(t testing.TB, ctx context.Context, world *World, target netip.AddrPort, mxHost string, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.DeliveryTimeout)
	defer cancel()
	conn, err := world.DialLb(ctx, world.settings.LbProbeSource, target)
	if err != nil {
		t.Fatalf("dial the private MX: %v", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}
	client, err := smtp.NewClient(conn, mxHost)
	if err != nil {
		t.Fatalf("the private MX did not send SMTP 220: %v", err)
	}
	if err := client.Hello(settings.SenderHelo); err != nil {
		t.Fatalf("EHLO on the private MX: %v", err)
	}
	if ok, _ := client.Extension("STARTTLS"); !ok {
		t.Fatal("the private MX did not advertise STARTTLS")
	}
	if err := client.Quit(); err != nil {
		t.Fatalf("QUIT on the private MX: %v", err)
	}
}

func requireNoUserMailDeposit(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, receiverId sidecar.Id) {
	t.Helper()
	if count := countOfflineMailDeposits(t, ctx, repo, receiverId, nil); count != 0 {
		t.Fatalf("the mailbox held %d messages before the sender retried", count)
	}
}

func requireUserMailPlaintextRefusal(t testing.TB, ctx context.Context, world *World, sender string, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.DeliveryTimeout)
	defer cancel()
	conn, err := world.DialLb(ctx, settings.SenderAddress, netip.AddrPortFrom(world.settings.LbAddress, worldMailPort))
	if err != nil {
		t.Fatal(err)
	}
	mta := sidecartest.NewScriptedMta(conn)
	defer mta.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}
	if reply, err := mta.Banner(); err != nil || !reply.Is(220) {
		t.Fatalf("the MX banner: %v, %v", reply, err)
	}
	if reply, err := mta.Ehlo(settings.SenderHelo); err != nil || !reply.Is(250) {
		t.Fatalf("the MX EHLO: %v, %v", reply, err)
	}
	if reply, err := mta.PlaintextTransaction(sender); err != nil || !reply.Is(530) {
		t.Fatalf("the MX should refuse plaintext MAIL FROM with SMTP 530: %v, %v", reply, err)
	}
}
