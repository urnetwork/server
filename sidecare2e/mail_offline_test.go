//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

type mailReceiverStart int

const (
	mailReceiverServing mailReceiverStart = iota
	mailReceiverOfflineWithReadySockets
	mailReceiverOfflineWithoutReadinessProbe
)

// F6/S7's offline sender retry and reception evidence, with a receive-only
// burner (F10/S10) as the address. The first attempt cannot reach DATA. The
// later attempt is retried only before DATA and stops at the first 250.
func TestE2eMailOfflineWakeAndBurnerReadAfterRestart(t *testing.T) {
	runE2eMailBurnerReadAfterRestart(t, mailReceiverOfflineWithReadySockets)
}

// The same native receipt and readback with an already-serving receiver.
func TestE2eMailBurnerReceptionVerdictAfterReaderRestart(t *testing.T) {
	runE2eMailBurnerReadAfterRestart(t, mailReceiverServing)
}

func runE2eMailBurnerReadAfterRestart(t *testing.T, receiverStart mailReceiverStart) {
	startOffline := receiverStart != mailReceiverServing
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
		settings.SidecarYamlLines = []string{
			fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
		}
		if startOffline {
			settings.MailWakeHold = 4 * time.Second
			if receiverStart == mailReceiverOfflineWithReadySockets {
				settings.mailWakeDialReady = make(chan *sidecar.SocketEdgeDialer, 1)
			}
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
		}
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "offline-mail", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		reader, receiver := network.Owner(), network.Clients[1]
		if err := worldAgeNetwork(ctx, network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, reader, worldAclPolicy(defaultWorldSmokeMailSettings().AclGrants...)); err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallDeviceGate(ctx, reader, sidecar.SidecarActionAliasCreate)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
			t.Fatal(err)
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
		// All pre-restart components leave the accepted deposit standing.
		// The restarted reader uses the normal ingest bound.
		holdIngest := *mailSettings
		holdIngest.IngestDepositMaxByteCount = 1
		readerMail, err := world.StartMail(ctx, reader, false, &holdIngest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, reader, readerMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		zone, err := worldDeviceZone(ctx, reader)
		if err != nil {
			t.Fatal(err)
		}
		version := func() uint64 {
			t.Helper()
			version, err := model.GetDnsZoneVersion(ctx, zone.Root, network.NetworkId)
			if err != nil || version == 0 {
				t.Fatalf("the fixture's DNS zone version: %d, %v", version, err)
			}
			return version
		}
		beforeCreate := version()
		burner, err := readerMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: "https://offline-burner.example/signup"})
		if err != nil || burner == nil || burner.Info == nil || burner.Info.Replying ||
			burner.Address == "" || burner.EntryId == (sidecar.Id{}) || gate.ApprovedCount() != 1 {
			t.Fatalf("creating the receive-only burner through the gate: %v, %v", burner, err)
		}
		if after := version(); after != beforeCreate {
			t.Fatalf("creating a receive-only burner advanced DNS from %d to %d", beforeCreate, after)
		}
		mailbox, ok := worldMemberMailboxId(reader)
		if !ok {
			t.Fatal("the reader has no mailbox in its verified state")
		}
		ownerEvs, err := reader.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		identity := receiver.Sidecar().Identity()
		readerIdentity := reader.Sidecar().Identity()
		if identity == nil || readerIdentity == nil || readerIdentity.SidecarId == identity.SidecarId {
			t.Fatal("the wake target and reader must be distinct enrolled devices")
		}
		receiverId := identity.SidecarId
		_, burnerDomain, ok := strings.Cut(burner.Address, "@")
		if !ok || burnerDomain != burner.Label+"."+strings.TrimSuffix(zone.Apex(), ".") {
			t.Fatalf("burner address does not name its receive-only child: %q", burner.Address)
		}
		awaitBurnerDns := func() *WorldMailDns {
			t.Helper()
			key, err := receiver.Sidecar().TlsDeviceKey()
			if err != nil {
				t.Fatal(err)
			}
			spki := key.SpkiSha256()
			mailDns, err := world.AwaitMailDns(ctx, burnerDomain, [][]byte{spki[:]}, nil)
			if err != nil || mailDns.MxHost != "mx."+strings.TrimSuffix(zone.Apex(), ".") {
				t.Fatalf("the burner's wildcard route to the network MX: %v, %v", mailDns, err)
			}
			return mailDns
		}

		const subject = "Offline burner receipt"
		const body = "The independent reader sees the original reception verdict."
		from := sender.Address("offline")
		messageId := "offline-burner@" + sender.Domain()
		message, err := sender.Message(ctx, worldSenderAligned, from, burner.Address, subject, messageId, body)
		if err != nil {
			t.Fatal(err)
		}
		delivery := &WorldMailDelivery{From: from, To: []string{burner.Address}, Message: message}
		deliverySettings := *mailSettings
		deliverySettings.SenderAddress = sender.Source(worldSenderAligned)
		deliverySettings.SenderHelo = sender.settings.MtaHost
		if startOffline {
			publishOfflineMailKey(t, ctx, world, receiver, zone)
			// Run the same projection the periodic worker runs over the committed key.
			if _, err := model.ProjectMailRoutes(ctx, network.NetworkId, zone.Root); err != nil {
				t.Fatal(err)
			}
			delivery.Dns = awaitBurnerDns()
			requireOfflineMailRefusal(t, ctx, world, network, readerMail, ownerEvs.Repo(mailbox), identity, delivery, &deliverySettings)
		}
		readerMail.Close()

		receiverMail, err := world.StartMail(ctx, receiver, true, &holdIngest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, receiver, receiverMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		if err := awaitMailDepositRight(ctx, receiver, &mailMailbox{Name: "offline recipient", Network: &mailNetwork{WorldNetwork: network}, RepoId: mailbox}, mailSettings); err != nil {
			t.Fatal(err)
		}
		delivery.Dns = awaitBurnerDns()
		deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, &deliverySettings)
		if queries := doh.queries.Load(); queries == 0 {
			t.Fatal("reception did not ask the sender DNS fixture")
		}
		accepted := sidecar.Id{}
		if count := countOfflineMailDeposits(t, ctx, ownerEvs.Repo(mailbox), receiverId, func(deposit *sidecar.EvsDeposit, clear []byte) {
			accepted = sidecar.Id(deposit.EntryId)
			requireOfflineMailEvidence(t, deposit, clear, message, receiverId, burner.Address)
		}); count != 1 || accepted == (sidecar.Id{}) {
			t.Fatalf("one confirmed acceptance gave %d standing deposits", count)
		}

		doh.replaced.Store(true)
		checkOfflineMailChangedDNS(t, ctx, doh, delivery, &deliverySettings)
		queriesBeforeReader := doh.queries.Load()
		previous := reader.Sidecar()
		if err := reader.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		restarted := reader.Sidecar()
		afterIdentity := restarted.Identity()
		if restarted == previous || afterIdentity == nil ||
			afterIdentity.NetworkId != readerIdentity.NetworkId ||
			afterIdentity.SidecarId != readerIdentity.SidecarId ||
			afterIdentity.ClientId != readerIdentity.ClientId {
			t.Fatal("the independent reader did not reopen its enrolled identity on a new run")
		}
		// World tracks sockets by enrolled device. This is a new device run.
		world.socketsLock.Lock()
		delete(world.socketsStarted, reader)
		world.socketsLock.Unlock()
		readerMail, err = world.StartMail(ctx, reader, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		got, err := world.AwaitMailMessage(ctx, reader, readerMail, subject, nil, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		worldSmokeMailCheck(t, reader, got, from, messageId, body, sidecar.MailTrustUntrusted)
		results := got.Entry.Entry.GetAuthResults()
		if !bytes.Equal(got.Entry.Entry.GetId(), accepted.Bytes()) || results == nil ||
			results.GetSpf() != protocol.SpfVerdict_SPF_PASS || results.GetDkim() != protocol.DkimVerdict_DKIM_PASS ||
			results.GetDmarc() != protocol.DmarcVerdict_DMARC_PASS || results.GetChecksIncomplete() || results.GetEvidenceUnavailable() {
			t.Fatalf("the restarted reader's original signed reception results: %v", results)
		}
		if queries := doh.queries.Load() - queriesBeforeReader; queries != 0 {
			t.Fatalf("restart, ingest and read made %d fresh fixture DNS lookups", queries)
		}
		requireOfflineMailCount(t, ctx, readerMail, 1)

		beforeBurn := version()
		if err := readerMail.Burn(ctx, burner.Address); err != nil {
			t.Fatal(err)
		}
		requireOfflineMailBurnObserved(t, ctx, receiverMail, burner.Label, mailSettings)
		err = world.DeliverMail(ctx, delivery, &deliverySettings)
		var reply *textproto.Error
		if !errors.As(err, &reply) || reply.Code != 550 || !strings.HasPrefix(err.Error(), "RCPT:") {
			t.Fatalf("burned address was not refused at RCPT with 550: %v", err)
		}
		if after := version(); after != beforeBurn+1 {
			t.Fatalf("burning the receive-only address moved DNS from %d to %d, not by its null MX alone", beforeBurn, after)
		}
		awaitBurnedNullMx(ctx, t, world, burnerDomain)
		requireOfflineMailCount(t, ctx, readerMail, 1)
	})
}

// Publish the enrolled device's key with its normal signed attestation and DNS
// service token. This provisions a routable wake target before SMTP starts.
func publishOfflineMailKey(t testing.TB, ctx context.Context, world *World, receiver *sidecart3.T3Device, zone *sidecar.DnsZone) {
	t.Helper()
	device := receiver.Sidecar()
	identity := device.Identity()
	key, err := device.TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	var aliases []string
	if zone.Alias != "" {
		aliases = append(aliases, zone.Alias)
	}
	names, err := sidecar.TlsIdentifierSet(strings.TrimSuffix(zone.Root, "."), zone.Label, "", aliases)
	if err != nil {
		t.Fatal(err)
	}
	namesHash, err := sidecar.TlsIdentifierSetHash(names)
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	attestation, err := sidecar.SignTlsKeyAttestation(&protocol.TlsKeyAttestation{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		SpkiSha256: spki[:], IdentifierSetSha256: namesHash[:], IssueTimeMillis: uint64(time.Now().UnixMilli()),
	}, device.Sign)
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(&sidecar.DnsKeyRecordRequest{Host: "mx", Spki: key.Spki(), Attestation: attestation})
	if err != nil {
		t.Fatal(err)
	}
	origin := world.T3().Api().ServiceOrigin("dns")
	token, err := device.ServiceToken(ctx, origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, answer := worldCall(ctx, world, http.MethodPost, origin+sidecar.DnsKeyRecordPath, token, string(request))
	result := &sidecar.DnsKeyRecordAnswer{}
	if code != 200 || json.Unmarshal(answer, result) != nil || result.Version == 0 {
		t.Fatalf("publishing the dormant receiver's key returned HTTP %d", code)
	}
}

func requireOfflineMailRefusal(
	t testing.TB,
	ctx context.Context,
	world *World,
	network *WorldNetwork,
	reader *sidecar.MailClient,
	repo *sidecar.EvsRepo,
	receiver *sidecar.SidecarIdentity,
	delivery *WorldMailDelivery,
	settings *WorldMailSettings,
) {
	t.Helper()
	route, err := model.GetMailRoute(ctx, model.MailRouteName(world.HostsSettings().DnsRoot, delivery.Dns.MxHost))
	if err != nil || route == nil || route.NetworkId != network.NetworkId || len(route.ReceiverSidecarIds) != 1 ||
		route.ReceiverSidecarIds[0] != server.Id(receiver.SidecarId) {
		t.Fatalf("the projected wake target: %v, %v", route, err)
	}
	clients, err := model.GetSidecarCurrentClients(ctx, []server.Id{server.Id(receiver.SidecarId)})
	current := clients[server.Id(receiver.SidecarId)]
	if err != nil || current == nil || current.ClientId != server.Id(receiver.ClientId) {
		t.Fatalf("the projected receiver's current client does not match enrollment: %v", err)
	}

	if ready := world.Settings().mailWakeDialReady; ready != nil {
		requireOfflineMailMissingListener(t, ctx, ready, route)
	}

	redis := world.T3().Host().Redis
	clientId := connect.Id(receiver.ClientId)
	tokenKey := pushservice.HintTokenKey(clientId)
	for key, value := range map[string][]byte{
		tokenKey: pushservice.WakeTokenValue(pushservice.WakePlatformFcm, "synthetic-offline-mail-token"),
		pushservice.WakeTokenRevisionKey(clientId): []byte("1"),
	} {
		if err := redis.Set(ctx, key, value, time.Minute); err != nil {
			t.Fatal(err)
		}
	}

	var identityCalls, identityStatus atomic.Int64
	api := world.T3().Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if request.URL.Path == server.SidecarIdentityClientsGatePath {
			identityCalls.Add(1)
			if response != nil {
				identityStatus.Store(int64(response.StatusCode))
			}
		}
		return response, err
	})
	defer api.SetApiHook(nil)
	before := offlineMailWakeCounters()
	startedAt := time.Now()
	if err := world.DeliverMail(ctx, delivery, settings); !offlineMailStartTlsRefused(err) {
		t.Fatalf("delivery with no receiver must stop at the STARTTLS refusal: %v", err)
	}
	requireOfflineMailTemporaryReply(t, ctx, world, delivery, settings)
	if count := countOfflineMailDeposits(t, ctx, repo, receiver.SidecarId, nil); count != 0 {
		t.Fatalf("the offline SMTP attempts left %d standing deposits", count)
	}
	requireOfflineMailCount(t, ctx, reader, 0)
	requireOfflineMailWake(t, ctx, redis, clientId, startedAt, func() string {
		diagnosticCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, tokenPresent, tokenErr := redis.Get(diagnosticCtx, tokenKey)
		hints, hintErr := redis.StreamRange(diagnosticCtx, pushservice.HintStreamKey(clientId), "", 100)
		mailHints := 0
		for _, raw := range hints {
			if hint, err := pushservice.ParseHintEntry(raw); err == nil && hint.Topic == sidecar.PushTopicMail {
				mailHints += 1
			}
		}
		after := offlineMailWakeCounters()
		for key, count := range after {
			after[key] = count - before[key]
			if after[key] == 0 {
				delete(after, key)
			}
		}
		return fmt.Sprintf("wake metrics %v, identity lookup %d calls (last HTTP %d), token present %t (%v), %d mail hints (%v)",
			after, identityCalls.Load(), identityStatus.Load(), tokenPresent, tokenErr, mailHints, hintErr)
	})
}

// Warm the authorized sockets view for this exact route before beginning SMTP.
// An unavailable view is transient. The receiver is still absent after a Find
// on the router's own authenticated dialer reaches no_listener.
func requireOfflineMailMissingListener(t testing.TB, ctx context.Context, ready <-chan *sidecar.SocketEdgeDialer, route *model.MailRoute) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var dialer *sidecar.SocketEdgeDialer
	select {
	case dialer = <-ready:
	case <-ctx.Done():
		t.Fatalf("waiting for the native MX dialer: %v", ctx.Err())
	}

	socketName := (&mxedgeservice.MailRoute{Host: route.Host}).SocketName()
	request := &sidecar.SocketEdgeDialRequest{
		NetworkId:    sidecar.Id(route.NetworkId),
		NetworkLabel: route.Label,
		Name:         socketName,
		Protocol:     mxedgeservice.MxFindProtocol,
	}
	unavailable := 0
	for {
		stream, err := dialer.Dial(ctx, request)
		if stream != nil {
			stream.Close()
			t.Fatal("the native MX Find opened a stream before the receiver started")
		}
		if errors.Is(err, sidecar.ErrSocketNoListener) {
			t.Logf("the authorized MX Find reached no_listener after %d unavailable responses", unavailable)
			return
		}
		if !errors.Is(err, sidecar.ErrSocketUnavailable) {
			t.Fatalf("the native MX Find should reach the missing listener: %v", err)
		}
		unavailable += 1
		select {
		case <-ctx.Done():
			t.Fatalf("the native MX Find stayed unavailable before SMTP: %v", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func offlineMailWakeCounters() map[string]float64 {
	counts := map[string]float64{}
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		counts["metrics-gather-failed"] = 1
	}
	for _, family := range families {
		name := family.GetName()
		switch name {
		case "urnetwork_mxedge_sessions_total", "urnetwork_mxedge_wake_holds_total", "urnetwork_mxedge_wake_hints_total",
			"urnetwork_push_hint_total", "urnetwork_wake_enqueue_dropped_total":
		default:
			continue
		}
		for _, metric := range family.GetMetric() {
			key := name
			for _, label := range metric.GetLabel() {
				key += "/" + label.GetValue()
			}
			counts[key] = metric.GetCounter().GetValue()
		}
	}
	return counts
}

func offlineMailStartTlsRefused(err error) bool {
	var remote *net.OpError
	return err != nil && strings.HasPrefix(err.Error(), "STARTTLS:") &&
		errors.As(err, &remote) && remote.Op == "remote error" && remote.Err.Error() == "tls: internal error"
}

func deliverOfflineMailBeforeDataRetries(t testing.TB, ctx context.Context, world *World, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		err := world.DeliverMail(ctx, delivery, settings)
		if err == nil {
			return
		}
		if !offlineMailStartTlsRefused(err) {
			t.Fatalf("single-acceptance delivery stopped without any retry: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the receiver never accepted a retry: %v", ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

func requireOfflineMailTemporaryReply(t testing.TB, ctx context.Context, world *World, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.DeliveryTimeout)
	defer cancel()
	conn, err := world.DialLb(ctx, settings.SenderAddress, netip.AddrPortFrom(world.settings.LbAddress, worldMailPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	client, err := smtp.NewClient(conn, delivery.Dns.MxHost)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Hello(settings.SenderHelo); err != nil {
		t.Fatal(err)
	}
	err = client.Mail(delivery.From)
	var reply *textproto.Error
	if !errors.As(err, &reply) || reply.Code != 451 || !strings.HasPrefix(reply.Msg, "4.7.0 ") {
		t.Fatalf("the offline retry's temporary SMTP reply: %v", err)
	}
}

func requireOfflineMailWake(t testing.TB, ctx context.Context, redis sidecar.Redis, clientId connect.Id, since time.Time, describeMiss func() string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	shard := pushservice.WakeQueueShard(clientId, pushservice.DefaultWakeQueueSettings().ShardCount)
	for {
		queued, err := redis.StreamRange(ctx, pushservice.WakeQueueKey(shard), "", 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, queued := range queued {
			wake, err := pushservice.ParseWakeEntry(queued)
			if err != nil {
				t.Fatal(err)
			}
			if wake.ClientId != clientId || wake.TopicClass != sidecar.PushTopicMail {
				continue
			}
			if wake.HintMs < since.UnixMilli() || wake.DueMs-wake.HintMs > 3_000 {
				t.Fatalf("the receiver's queued wake is old or deferred: %+v", wake)
			}
			hints, err := redis.StreamRange(ctx, pushservice.HintStreamKey(clientId), "", 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, hint := range hints {
				if hint.Id != wake.StreamId {
					continue
				}
				decoded, err := pushservice.ParseHintEntry(hint)
				notice := &protocol.MailHint{}
				if err != nil || decoded.Topic != sidecar.PushTopicMail || decoded.Version != wake.Version ||
					decoded.Kind != uint32(protocol.MessageType_MAIL_HINT) || proto.Unmarshal(decoded.Hint, notice) != nil ||
					notice.GetKind() != protocol.MailHintKind_MAIL_HINT_RECEIVER_NEEDED || notice.GetHost() != "mx" {
					t.Fatalf("the queued wake's receiver-needed hint: %v, %v, %v", decoded, notice, err)
				}
				return
			}
			t.Fatal("the wake names no hint in the enrolled receiver's stream")
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for the enrolled receiver's wake: %v. %s", ctx.Err(), describeMiss())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func countOfflineMailDeposits(t testing.TB, ctx context.Context, repo *sidecar.EvsRepo, receiver sidecar.Id, inspect func(*sidecar.EvsDeposit, []byte)) int {
	t.Helper()
	count := 0
	err := repo.ReadDeposits(ctx, receiver, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		count += 1
		if inspect != nil {
			clear, err := io.ReadAll(io.LimitReader(body, 128*1024))
			if err != nil {
				return err
			}
			inspect(deposit, clear)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func requireOfflineMailEvidence(t testing.TB, deposit *sidecar.EvsDeposit, clear []byte, message []byte, receiver sidecar.Id, address string) {
	t.Helper()
	if deposit.SignerSidecarId != receiver || deposit.AuthPin.GetVersion() == 0 || len(clear) < 4 {
		t.Fatalf("the authenticated deposit's signer, pin or body length: %v, %v, %d", deposit.SignerSidecarId, deposit.AuthPin, len(clear))
	}
	end := len(clear) - 4
	trailerSize := int(binary.BigEndian.Uint32(clear[end:]))
	if trailerSize == 0 || end < trailerSize {
		t.Fatalf("the sealed trailer size: %d of %d", trailerSize, end)
	}
	trailer := &protocol.MailDeposit{}
	if err := proto.Unmarshal(clear[end-trailerSize:end], trailer); err != nil {
		t.Fatal(err)
	}
	received := clear[:end-trailerSize]
	digest := sha256.Sum256(received)
	evidence := trailer.GetEvidence()
	if !bytes.Equal(received, message) || !bytes.Equal(evidence.GetMessageSha256(), digest[:]) ||
		!bytes.Equal(evidence.GetReceiverSidecarId(), receiver.Bytes()) || evidence.GetReceiveTimeMillis() == 0 ||
		evidence.GetSpf().GetResult() != protocol.SpfVerdict_SPF_PASS || evidence.GetDmarc().GetResult() != protocol.DmarcVerdict_DMARC_PASS ||
		len(evidence.GetDkim()) != 1 || evidence.GetDkim()[0].GetResult() != protocol.DkimVerdict_DKIM_PASS || evidence.GetLimits() != nil ||
		len(trailer.GetRecipients()) != 1 || trailer.GetRecipients()[0] != address {
		t.Fatalf("the signed reception evidence or recipient did not match: %v", evidence)
	}
}

func requireOfflineMailCount(t testing.TB, ctx context.Context, reader *sidecar.MailClient, count int) {
	t.Helper()
	page, err := reader.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: 10})
	if err != nil || len(page.Entries) != count || page.Next != nil || page.Unreadable != 0 {
		t.Fatalf("mailbox count after its confirmed acceptance boundary: page %+v, %v, want %d", page, err, count)
	}
}

func requireOfflineMailBurnObserved(t testing.TB, ctx context.Context, receiver *sidecar.MailClient, label string, settings *WorldMailSettings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	for {
		held, err := receiver.Burners(ctx)
		for _, burner := range held {
			if burner.Label == label && burner.State == protocol.MailBurnerState_MAIL_BURNER_BURNED {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the receiver did not read the signed burn: %v (%v)", ctx.Err(), err)
		case <-time.After(settings.RetryInterval):
		}
	}
}

type offlineMailDoh struct {
	base             sidecar.MailReceiverDoh
	changed          *sidecartest.FakeMailZone
	domain, selector string
	queries          atomic.Int64
	replaced         atomic.Bool
}

func (self *offlineMailDoh) Forward(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
	self.queries.Add(1)
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if self.replaced.Load() && qType == dnsmessage.TypeTXT && (name == self.domain || name == self.selector) {
		return self.changed.Forward(ctx, qType, name)
	}
	return self.base.Forward(ctx, qType, name)
}

func (self *offlineMailDoh) ForwardDnssec(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
	self.queries.Add(1)
	return self.base.ForwardDnssec(ctx, qType, name)
}

func checkOfflineMailChangedDNS(t testing.TB, ctx context.Context, doh *offlineMailDoh, delivery *WorldMailDelivery, settings *WorldMailSettings) {
	t.Helper()
	authSettings := sidecar.DefaultMailAuthSettings()
	checker := sidecar.NewMailAuthChecker(sidecar.NewMailDnsStub(doh, nil, authSettings), nil, authSettings)
	outcome, err := checker.Check(ctx, &sidecar.MailAuthInput{
		Message: bytes.NewReader(delivery.Message), Size: int64(len(delivery.Message)),
		SenderIp: settings.SenderAddress.Addr(), MailFrom: []byte(delivery.From), EhloName: settings.SenderHelo,
	})
	if err != nil || outcome == nil || outcome.Spf.GetResult() != protocol.SpfVerdict_SPF_FAIL ||
		outcome.Dmarc.GetResult() != protocol.DmarcVerdict_DMARC_FAIL || len(outcome.Dkim) != 1 ||
		outcome.Dkim[0].GetResult() == protocol.DkimVerdict_DKIM_PASS {
		t.Fatalf("the same message should fail a fresh check in the new DNS fixture: %+v, %v", outcome, err)
	}
}
