//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// MAIL-8 pairs the two direct Team receivers with a separate custom-MX
// session, whose customer-signed DNS can support a strict label.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// Exercises direct delivery, failover and sender retry, then customer-signed strict reception.
func TestE2eUserMail8(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatalf("MAIL-8 requires an isolated network namespace with loopback up: %v", err)
	}
	run := readUserMail8Qualification(t)
	if run != nil {
		t.Cleanup(func() { run.report(t) })
	}
	t.Run("DirectFailover", func(t *testing.T) { runUserMail8DirectFailover(t, run) })
	t.Run("CustomerSignedStrictLabel", func(t *testing.T) { runUserMail8StrictCustomer(t, run) })
}

// Receives through the regular socket-ticket path and reads the resulting strict label from another device.
func runUserMail8StrictCustomer(t *testing.T, run *userMail8Qualification) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		const customerDomain = "studio.mail8.example"
		const mxHost = "mx." + customerDomain
		const localPart = "bookings"
		const customerAddress = localPart + "@" + customerDomain
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		settings.Dnssec = defaultWorldDnssecSettings()
		settings.Dnssec.ParentZones = append(settings.Dnssec.ParentZones, dns.Fqdn(customerDomain))
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "studio-strict-mx"
		teamSettings.OwnerDeviceCount = 2
		smokeSettings := defaultWorldSmokeMailSettings()
		teamSettings.Grants = smokeSettings.AclGrants
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, team.NetworkId, smokeSettings.SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		devices := team.Owner.Devices()
		owner, receiver := devices[0], devices[1]
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, receiver); err != nil {
			t.Fatal(err)
		}
		mailSettings := DefaultWorldMailSettings()
		ownerMail, err := world.StartMail(ctx, owner, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, ownerMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		alias, err := ownerMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
		if err != nil || alias == nil || !alias.Known || alias.MailboxRepoId == (sidecar.Id{}) {
			t.Fatalf("creating the member's signed bookings alias: %v", err)
		}
		dnsClient, err := owner.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dnsClient.Zone(ctx)
		if err != nil || zone == nil || zone.Apex() == "" || zone.Label == "" {
			t.Fatalf("reading the Team's mail host owner: %v", err)
		}
		strict := true
		filed, err := owner.Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{MailStrict: &strict}, sidecar.SidecarActConfirmed)
		if err != nil || filed == nil || !filed.MailStrict {
			t.Fatalf("filing the Owner's strict mail setting: %v", err)
		}
		if err := team.Sync(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		verified, known := receiver.Follower().VerifiedState().HeadSettings()
		if !known || !sidecar.MailStrictSetting(verified) {
			t.Fatal("the receiver did not verify the Owner's signed strict setting")
		}
		t.Log("the receiving device verified the signed strict mail setting")

		receiverMail, err := world.StartMail(ctx, receiver, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		mailbox := &mailMailbox{Network: &mailNetwork{WorldNetwork: team.WorldNetwork}, Name: alias.Address, RepoId: alias.MailboxRepoId}
		if err := awaitMailAliases(ctx, receiver, receiverMail, []string{alias.Address}, mailSettings); err != nil {
			t.Fatal(err)
		}
		if err := awaitMailDepositRight(ctx, receiver, mailbox, mailSettings); err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, receiver, receiverMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		key, err := receiver.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spkiSha256 := key.SpkiSha256()
		publishUserDirectMxCustomerDomain(ctx, t, world, team, customerDomain, mxHost, []netip.Addr{world.settings.LbAddress}, [][]byte{spkiSha256[:]})
		mapUserMail8StrictHost(ctx, t, world, team, mxHost, dns.CanonicalName("mx."+zone.Apex()))
		api, err := controlPlaneDeviceApi(ctx, receiver)
		if err != nil {
			t.Fatal(err)
		}
		status, err := api.MailStatus(ctx)
		if err != nil || status == nil || !slices.Contains(status.VerifiedDomains, customerDomain) || !slices.Contains(status.StrictDomains, customerDomain) {
			t.Fatalf("the receiver's hosted status omitted the verified strict domain: %v", err)
		}
		route := userMail8CustomerDns(ctx, t, world, customerDomain, mxHost, spkiSha256[:])
		ensureUserMail8StrictRoute(ctx, t, world, team, zone.Label, route.MxHost, server.Id(receiver.Sidecar().Identity().SidecarId))

		const sender = "customer@sender.example"
		const subject = "A private rehearsal booking"
		const messageId = "strict-booking@sender.example"
		const body = "Please reserve the main room for Thursday."
		delivery := &WorldMailDelivery{Dns: route, From: sender, To: []string{customerAddress},
			Message: worldMailMessageBytes(sender, customerAddress, subject, messageId, body)}
		deliverOfflineMailBeforeDataRetries(t, ctx, world, delivery, mailSettings)
		message, err := world.AwaitMailMessage(ctx, owner, ownerMail, subject, nil, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		worldSmokeMailCheck(t, owner, message, sender, messageId, body, sidecar.MailTrustUntrusted)
		entry := message.Read.Entry
		if message.Read.RepoId != alias.MailboxRepoId || entry.GetMessageId() != messageId || entry.GetAddress() != customerAddress ||
			!entry.GetTlsBasis().GetStrictCustomMx() || !strings.Contains(message.Read.LabelStatement, userMail8StrictClaimText) {
			t.Fatal("the member's independent mailbox reader did not show the received message's strict custom-MX claim")
		}
		requireOfflineMailCount(t, ctx, ownerMail, 1)
		t.Log("the independent mailbox reader opened one strict custom-MX message after a DNSSEC-authenticated TLS exchange")
		if run.at(userMail8AfterStrict) {
			run.checkRecovery(t, ctx, world, owner, alias.MailboxRepoId, message)
		}
		if run != nil {
			run.journeys++
		}
	})
}

const (
	userMail8AfterBackup = "after the backup MX delivered while the first receiver was down"
	userMail8AfterRetry  = "after the sender retried on the recovered direct receiver"
	userMail8AfterStrict = "after the independent reader verified the strict custom-MX message"
)

type userMail8Qualification struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	journeys   int
}

func readUserMail8Qualification(t *testing.T) *userMail8Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MAIL-8 scheduling requires the hosted stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	checkpoints := [...]string{userMail8AfterRetry, userMail8AfterStrict, userMail8AfterBackup}
	return &userMail8Qualification{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

func (run *userMail8Qualification) at(checkpoint string) bool {
	return run != nil && run.chaos && run.checkpoint == checkpoint
}

// The same admitted reader reopens the completed SMTP delivery through the real EVS client.
func (run *userMail8Qualification) checkRecovery(t testing.TB, ctx context.Context, world *World, device *sidecart3.T3Device,
	mailboxId sidecar.Id, message *WorldMailMessage) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	if run.faults != 0 || block.RunCount() != 1 {
		t.Fatal("MAIL-8 expected the private EVS block to have no prior outages")
	}
	delivered := message.Read
	entry := delivered.Entry
	id, err := sidecar.IdFromBytes(entry.GetId())
	if err != nil || id == (sidecar.Id{}) || entry.GetMessageId() == "" || mailboxId == (sidecar.Id{}) ||
		delivered.RepoId != mailboxId || message.Entry.RepoId != mailboxId ||
		!bytes.Equal(message.Entry.Entry.GetId(), id.Bytes()) || message.Entry.Entry.GetTime() != entry.GetTime() {
		t.Fatalf("the signed read must address the original delivered mailbox record: %v", err)
	}
	reader := device.Sidecar()
	identity, evs := reader.Identity(), reader.EvsClient()
	if identity == nil || evs == nil {
		t.Fatal("the enrolled mailbox reader had no EVS client")
	}
	checkReader := func() {
		t.Helper()
		current := device.Sidecar().Identity()
		if device.Sidecar() != reader || current == nil || current.SidecarId != identity.SidecarId ||
			!reader.Admitted() || reader.EvsClient() != evs || !worldEvsAccess(device, mailboxId).Rights.Has(sidecar.AclEvsRead) {
			t.Fatal("the same admitted reader must retain access to the private mailbox")
		}
	}
	checkReader()
	path := sidecar.MailMessagePath(sidecar.MailYearMonthOf(entry.GetTime()), id)
	repo := evs.Repo(mailboxId)
	const maxMailBytes = 128 << 10
	var original bytes.Buffer
	openCtx, stopOpen := context.WithTimeout(ctx, 20*time.Second)
	signed, err := repo.ReadHead(openCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: maxMailBytes}, &original)
	stopOpen()
	if err != nil || signed == nil || signed.Path != path || signed.RefId == (sidecar.Id{}) || signed.PushId == (sidecar.Id{}) ||
		signed.SignerSidecarId == (sidecar.Id{}) || signed.Version == 0 || signed.CommitVersion == 0 {
		t.Fatalf("the admitted reader did not verify the delivered message's signed file %s: %v", run.checkpoint, err)
	}
	wireMessage, err := mail.ReadMessage(bytes.NewReader(original.Bytes()))
	if err != nil {
		t.Fatalf("reading the verified SMTP message: %v", err)
	}
	body, err := io.ReadAll(wireMessage.Body)
	if err != nil || wireMessage.Header.Get("Message-ID") != "<"+entry.GetMessageId()+">" ||
		wireMessage.Header.Get("Subject") != entry.GetSubject() ||
		strings.TrimSpace(string(body)) != strings.TrimSpace(delivered.Text) {
		t.Fatalf("the signed file did not contain the original SMTP delivery %s: %v", run.checkpoint, err)
	}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		checkReader()
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wire bytes.Buffer
		file, err := repo.ReadVersion(readCtx, &sidecar.EvsReadArgs{
			RefId: &signed.RefId, Path: path, Version: signed.Version, Fresh: true, MaxByteCount: maxMailBytes,
		}, &wire)
		return file, wire.Bytes(), err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS block: %v", err)
	}
	file, wire, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(wire) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the admitted reader did not see a retryable EVS 503 with zero mail bytes %s: %v", run.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("EVS did not stay stopped through the reader's failed request")
	}
	t.Logf("MAIL-8 seed %s saw a retryable EVS 503 with zero mail bytes %s", run.seed, run.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private EVS block on the same stores: %v", err)
	}
	if block.RunCount() != 2 {
		t.Fatal("the private EVS block did not start exactly one replacement")
	}
	file, wire, err = read()
	if err != nil || file == nil || file.Path != path || file.RefId != signed.RefId || file.PushId != signed.PushId ||
		file.Version != signed.Version || file.CommitVersion != signed.CommitVersion || file.SignerSidecarId != signed.SignerSidecarId ||
		!bytes.Equal(wire, original.Bytes()) {
		t.Fatalf("the admitted reader did not recover the same signed SMTP delivery %s: %v", run.checkpoint, err)
	}
	run.faults++
	t.Logf("MAIL-8 seed %s recovered the same signed SMTP delivery on the admitted reader %s", run.seed, run.checkpoint)
}

func (run *userMail8Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if run.chaos {
		wantFaults = 1
	}
	if run.journeys != 2 || run.faults != wantFaults {
		t.Fatalf("MAIL-8 completed %d of two journeys with %d verified EVS outages, want %d", run.journeys, run.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MAIL-8","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		run.seed, run.chaos, run.faults)
}

// Files the Owner's customer MX mapping through the normal API after verifying the domain's TXT proof.
func mapUserMail8StrictHost(ctx context.Context, t testing.TB, world *World, team *WorldTeam, mxHost, owner string) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/dns/custom-host-add", team.Owner.Root,
		&sidecar.DnsCustomHostAddRequest{Host: mxHost, Owner: owner, Mode: sidecar.DnsCustomHostModeStrong})
	var result sidecar.DnsCustomHostAnswer
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.CustomHost == nil {
		t.Fatalf("filing the Team's customer MX mapping returned HTTP %d: %v", status, err)
	}
	mapped := result.CustomHost
	if mapped.Host != mxHost || mapped.Owner != owner || mapped.State != sidecar.DnsCustomHostStateActive || mapped.CaaMode != sidecar.DnsCustomHostModeStrong {
		t.Fatal("the filed customer host did not map to the Team's active strict mail host")
	}
}

// Supplies a short-lived private projection for the active custom host when the hosted projector has no row.
// The stock router still opens the tickets and the native receiver still derives all sealed evidence.
func ensureUserMail8StrictRoute(ctx context.Context, t testing.TB, world *World, team *WorldTeam, label, mxHost string, receiverId server.Id) {
	t.Helper()
	name := model.MailRouteName(world.HostsSettings().DnsRoot, mxHost)
	if name != mxHost || !strings.HasSuffix(name, ".mail8.example") || label == "" || receiverId == (server.Id{}) {
		t.Fatal("the customer MX route is outside the private fixture")
	}
	const host = "mx"
	held, err := model.GetMailRoute(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if held == nil {
		route := &model.MailRoute{NetworkId: team.NetworkId, Label: label, Host: host, Flags: model.MailRouteFlagCustomHost,
			ReceiverSidecarIds: []server.Id{receiverId}}
		value, err := json.Marshal(route)
		if err != nil {
			t.Fatal(err)
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var installed bool
		// The key expires in the private store unless the hosted projector takes it over.
		if err := server.RedisWithDeadline(writeCtx, func(client server.RedisClient) error {
			var err error
			installed, err = client.SetNX(writeCtx, model.MailRouteKey(name), value, 4*time.Minute).Result()
			return err
		}); err != nil {
			t.Fatalf("projecting the fixture's customer MX route: %v", err)
		}
		if installed {
			t.Log("the fixture supplied the active customer MX route in the private router store")
		}
		held, err = model.GetMailRoute(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
	}
	if held == nil || held.NetworkId != team.NetworkId || held.Label != label || held.Host != host ||
		held.Flags&model.MailRouteFlagCustomHost == 0 || !slices.Contains(held.ReceiverSidecarIds, receiverId) {
		t.Fatal("the hosted customer MX route does not name the Team's approved receiver")
	}
}

// Accepts only the private load balancer address and the receiver key in the DNSSEC-validated customer records.
func userMail8CustomerDns(ctx context.Context, t testing.TB, world *World, domain, mxHost string, spkiSha256 []byte) *WorldMailDns {
	t.Helper()
	anchors, err := world.dnssec.Anchors()
	if err != nil {
		t.Fatal(err)
	}
	resolver := sidecar.NewSmtpMxDnsResolver(world.dnssec, anchors, nil, sidecar.RealClock{})
	mx, err := resolver.LookupMx(ctx, domain)
	if err != nil || mx == nil || !mx.Secure || len(mx.Hosts) != 1 || mx.Hosts[0].Host != mxHost {
		t.Fatalf("validating the customer's signed MX: %v", err)
	}
	addresses, err := resolver.LookupAddresses(ctx, mxHost)
	if err != nil || !slices.Equal(addresses, []netip.Addr{world.settings.LbAddress}) {
		t.Fatalf("validating the customer's private SMTP address: %v", err)
	}
	tlsa, err := resolver.LookupTlsa(ctx, mxHost)
	if err != nil || tlsa == nil || !tlsa.Secure || len(tlsa.Records) != 1 {
		t.Fatalf("validating the customer's signed TLSA: %v", err)
	}
	record := tlsa.Records[0]
	if record == nil || record.Usage != 3 || record.Selector != 1 || record.MatchingType != 1 || !bytes.Equal(record.Data, spkiSha256) {
		t.Fatal("the customer's DNSSEC-authenticated TLSA did not name the enrolled receiver")
	}
	return &WorldMailDns{Domain: domain, MxHost: mxHost, Addresses: addresses, TlsaSpkiSha256s: [][]byte{record.Data}}
}
