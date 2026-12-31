//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Hosted DNS records and approvals, with private ACME issuance and a visitor that authenticates the published service.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/protocol"
)

// A private resolver validates the deployed name before a visitor opens the service, including after DNS restarts.
// A separate hosted world exercises Dana's SDK approval of the agent's zone edit.
func TestE2eUserWeb6(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserWeb6Qualification(t)
	completed := 0
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t, completed) })
	}
	t.Run("SignedDeployment", func(t *testing.T) {
		userWebDnsSignedRecords(t, qualification)
		completed++
	})
	t.Run("ApprovedAgentEdit", func(t *testing.T) {
		userWebDnsMcpApproval(t, qualification, false)
		completed++
	})
}

// Writes and verifies native records, orders the publisher's certificate and follows DNS to its listener. The app's sdk
// has no DNS editor, so the two devices use their native DNS clients.
func userWebDnsSignedRecords(t *testing.T, qualification *userWeb6Qualification) {
	t.Helper()
	closing := newCaseClose(t, "WEB-6", defaultPebbleCaseCloseSettings("WEB-6"))
	e2eTestEnv().Run(t, func(t testing.TB) {
		const limit = 3
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 1
		settings.CertDeviceCount = 1
		settings.PebbleNonceRejectPercent = 0
		worldSettings := DefaultWorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		worldSettings.ProSidecarLimits[model.DnsEntriesLimitKey] = limit
		closing.join(worldSettings)
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		web6ExpectCredentials(t, world)
		ctx, cancel := world.StepContext(t.Context(), settings.PhaseTimeout)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana", 2, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
		})
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		grants := worldAclPolicy(settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife)))
		if err := web6SavePolicy(ctx, world, closing, network, grants); err != nil {
			world.FailProgress(t, "save the DNS and TLS grants", err, nil)
		}
		console := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
		closing.Effects().Read(web6RecordEffect, func(ctx context.Context) ([]string, error) {
			return web6WrittenRecords(ctx, world, console)
		})

		zone := userWebDnsZone(t, ctx, world, network)
		apex := dns.CanonicalName(zone.Apex())
		if zone.Apex() == "" || zone.Root != stack.Keys.root || zone.EntryLimit != limit || zone.EntryCount != 0 {
			t.Fatalf("Dana's DNS zone = %s, user entries = %d/%d", zone.Apex(), zone.EntryCount, zone.EntryLimit)
		}
		before := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, zone.Version, 0, settings.Dns)

		address := &sidecar.DnsRecordUpsert{Name: "address." + apex, Type: "A", Values: []string{"192.0.2.10"}}
		_, err = world.SetDnsRecord(ctx, owner, address, settings.Dns)
		var apiErr *sidecar.DnsApiError
		if !errors.As(err, &apiErr) || apiErr.Code != sidecar.DnsApiCodeInvalid || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("the A record at a documentation address returned %v", err)
		}
		before = userWebDnsOwnerAddress(t, ctx, stack, network, zone, before)
		closing.Effects().Did(web6RecordEffect, web6RecordKey(address.Name, address.Type))
		closing.Effects().Undid(web6RecordEffect, web6RecordKey(address.Name, address.Type))

		const ttl = 120
		records := []sidecar.DnsRecordUpsert{
			{Name: "inbox." + apex, Type: "MX", Ttl: ttl, Values: []string{"10 mx.remote.example."}},
			{Name: "notes." + apex, Type: "TXT", Ttl: ttl, Values: []string{`"test " "zone note"`}},
			{Name: "_chat._tcp.service." + apex, Type: "SRV", Ttl: ttl, Values: []string{"5 10 8443 chat.remote.example."}},
		}
		wireRecords := []dns.RR{
			&dns.MX{
				Hdr:        dns.RR_Header{Name: records[0].Name, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: ttl},
				Preference: 10, Mx: "mx.remote.example.",
			},
			&dns.TXT{
				Hdr: dns.RR_Header{Name: records[1].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: ttl},
				Txt: []string{"test ", "zone note"},
			},
			&dns.SRV{
				Hdr:      dns.RR_Header{Name: records[2].Name, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: ttl},
				Priority: 5, Weight: 10, Port: 8443, Target: "chat.remote.example.",
			},
		}
		mx, err := world.SetDnsRecord(ctx, owner, &records[0], settings.Dns)
		if err != nil {
			t.Fatalf("save Dana's MX record: %v", err)
		}
		if mx.Version <= before {
			t.Fatalf("MX version %d did not advance from wire serial %d", mx.Version, before)
		}
		afterMx := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, mx.Version, before, settings.Dns)

		// Two enrolled devices submit different RRsets concurrently to the shared zone.
		devices := []*sidecart3.T3Device{owner, network.Clients[1]}
		start := make(chan struct{})
		versions := make([]uint64, len(devices))
		errs := make([]error, len(devices))
		var writes sync.WaitGroup
		for index, device := range devices {
			writes.Go(func() {
				<-start
				answer, err := world.SetDnsRecord(ctx, device, &records[index+1], settings.Dns)
				errs[index] = err
				if err == nil {
					versions[index] = answer.Version
				}
			})
		}
		close(start)
		writes.Wait()
		for index, err := range errs {
			if err != nil {
				t.Fatalf("save the %s record: %v", records[index+1].Type, err)
			}
		}
		if versions[0] <= mx.Version || versions[1] <= mx.Version || versions[0] == versions[1] {
			t.Fatalf("concurrent write versions %v after MX at %d", versions, mx.Version)
		}
		afterWrites := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, max(versions[0], versions[1]), afterMx, settings.Dns)
		userWebDnsReadRecords(t, ctx, world, stack.Keys, wireRecords, settings.Dns)
		for _, record := range records {
			closing.Effects().Did(web6RecordEffect, web6RecordKey(record.Name, record.Type))
		}

		overflow := &sidecar.DnsRecordUpsert{Name: "overflow." + apex, Type: "TXT", Values: []string{`"one too many"`}}
		_, err = world.SetDnsRecord(ctx, owner, overflow, settings.Dns)
		if !controlPlaneDnsRefusedFull(err, limit) || !errors.As(err, &apiErr) {
			t.Fatalf("adding a fourth user RRset to the Pro limit of %d returned %v", limit, err)
		}
		closing.Effects().Refused(web6RecordEffect, web6RecordKey(overflow.Name, overflow.Type))
		refusal, err := json.Marshal(apiErr.Refusal)
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed(network.Name+"'s desktop", "refused record", string(refusal))
		closing.Screens().Says(network.Name+"'s desktop", "refused record", model.DnsEntriesLimitKey, fmt.Sprintf(`"limit":%d,"used":%d`, limit, limit))
		afterQuota := userWebDnsZone(t, ctx, world, network)
		if afterQuota.EntryCount != limit || afterQuota.EntryLimit != limit ||
			afterQuota.Version != max(versions[0], versions[1]) || len(afterQuota.RecordSets) <= limit {
			t.Fatalf("zone after quota refusal = %d/%d user RRsets, %d total, version %d",
				afterQuota.EntryCount, afterQuota.EntryLimit, len(afterQuota.RecordSets), afterQuota.Version)
		}
		if !slices.ContainsFunc(afterQuota.RecordSets, func(set sidecar.DnsZoneRecordSet) bool { return set.Kind == "system" }) {
			t.Fatal("the provisioned zone has no system records alongside Dana's three RRsets")
		}
		userWebDnsCheckDenial(t, ctx, world, stack.Keys, overflow.Name, settings.Dns)
		t.Logf("WEB-6 signed records and the Pro quota refusal verified at serial %d", afterWrites)
		if qualification.at(userWeb6DeploymentRecords) {
			qualification.recover(t, ctx, world, stack.Keys, settings.Dns, userWeb6DnsWitness{
				after: before, serial: afterWrites, records: wireRecords, deniedName: overflow.Name,
			})
		}

		if err := world.Restart(WorldBlockDnsedge); err != nil {
			t.Fatalf("restart the authoritative DNS edge on its stores: %v", err)
		}
		afterRestart := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, afterWrites, afterWrites, settings.Dns)
		userWebDnsReadRecords(t, ctx, world, stack.Keys, wireRecords, settings.Dns)
		userWebDnsCheckDenial(t, ctx, world, stack.Keys, overflow.Name, settings.Dns)
		t.Logf("WEB-6 original authoritative edge restart verified signed serial %d", afterRestart)

		publishers := dnsCertsCertificatesPhase(t, stack, settings, []*dnsCertsNetwork{{
			WorldNetwork: network,
			Root:         zone.Root,
			Apex:         apex,
		}})
		if len(publishers) != 1 || publishers[0].firstCertId == (sidecar.Id{}) || stack.Dns.ReadyCount() == 0 {
			t.Fatalf("expected one issued certificate with DNS-01 readiness, saw %d publishers and %d readiness reads",
				len(publishers), stack.Dns.ReadyCount())
		}
		var challengeSerial uint64
		for _, write := range stack.Dns.Writes() {
			if write.End == dnsCertsChallengeAnswered && len(write.Values) != 0 &&
				dnsCertsChallengeOwner(write.Name, zone.Root) == "_acme-challenge."+apex {
				challengeSerial = max(challengeSerial, write.Serial)
			}
		}
		if challengeSerial <= afterRestart {
			t.Fatalf("the issued certificate's challenge committed at %d, after DNS restarted at %d", challengeSerial, afterRestart)
		}
		afterCert := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, challengeSerial, afterRestart, settings.Dns)
		web := "web." + apex
		edgeA, err := world.DnsQuery(ctx, web, dns.TypeA, settings.Dns)
		if err != nil {
			t.Fatal(err)
		}
		if err := stack.Keys.Verify(edgeA, web, dns.TypeA, time.Now()); err != nil {
			t.Fatalf("verify the generated A response for %s: %v", web, err)
		}
		if got, want := dnsCertsAnswerAddresses(edgeA, web, dns.TypeA), dnsCertsLbAddresses(world, dns.TypeA); len(want) == 0 || !slices.Equal(got, want) {
			t.Fatalf("generated A addresses for %s = %v, want %v", web, got, want)
		}
		userWebDnsCheckDeployment(t, ctx, stack, publishers[0], afterCert, wireRecords, overflow.Name)
		if final := userWebDnsZone(t, ctx, world, network); final.EntryCount != limit || final.EntryLimit != limit {
			t.Fatalf("the zone after certificate issuance counts %d/%d user RRsets", final.EntryCount, final.EntryLimit)
		}
		t.Logf("validated authoritative serials %d, %d, %d, %d, %d and %d user RRsets at the Pro limit",
			before, afterMx, afterWrites, afterRestart, afterCert, limit)

		closing.Screens().Reads(network.Name+"'s console", "zone", func(ctx context.Context) (string, error) {
			_, shown, err := web6ConsoleZone(ctx, world, console)
			return shown, err
		})
		closing.Screens().Says(network.Name+"'s console", "zone", "mx.remote.example.", "zone note", "chat.remote.example.")
		web6Ledger(closing, 1, network)
		closing.authorityRecord(network.Name+"'s network", owner.Follower().Client(), map[sidecar.Id]string{
			owner.Sidecar().Identity().SidecarId: "first device", network.Clients[1].Sidecar().Identity().SidecarId: "second device",
		}).Holds("sidecar_admit", "by first device")
		closing.finish(ctx, t)
	})
}

// Exercises an Owner's A-record edit through the app-facing API and checks the result at the authoritative edge.
// Removing this RRset returns the single used slot before the three-record quota scenario.
func userWebDnsOwnerAddress(t testing.TB, ctx context.Context, stack *dnsCertsStack, network *WorldNetwork, initial *sidecar.NetworkDns, before uint64) uint64 {
	t.Helper()
	world := stack.World
	credential, signIn, err := model.MintNetworkSignIn(ctx, network.OwnerUserId, network.NetworkId, "password", false)
	if err != nil || credential == "" || signIn == nil || signIn.NetworkId != network.NetworkId ||
		signIn.UserId != network.OwnerUserId || signIn.MemberId != nil || signIn.Role != model.NetworkMemberRoleOwner {
		t.Fatalf("open Dana's personal Owner session: %v", err)
	}
	zone := userWebDnsReadZone(t, ctx, world, credential)
	if zone.NetworkId != sidecar.Id(network.NetworkId) || zone.Apex() != initial.Apex() ||
		zone.Version != initial.Version || zone.EntryCount != 0 || zone.EntryLimit != initial.EntryLimit {
		t.Fatal("Dana's Owner session did not read the original empty user zone")
	}

	// The accepted address in testdata/dns/records.json is used only as DNS RDATA.
	const value = "11.22.33.44"
	const ttl = 120
	name := "address." + dns.CanonicalName(zone.Apex())
	isUserAddress := func(set sidecar.DnsZoneRecordSet) bool {
		return set.Name == name && set.Type == "A" && set.Kind == string(dnsservice.DnsRecordKindUser)
	}
	write := func(operation string, request *sidecar.DnsRecordsRequest) uint64 {
		t.Helper()
		status, raw, err := world.T3().Api().Call(ctx, http.MethodPost, sidecar.NetworkDnsRecordsPath, "Bearer "+credential, request)
		if err != nil || status != http.StatusOK {
			t.Fatalf("Dana's A-record %s returned HTTP %d: %v", operation, status, err)
		}
		var answer sidecar.DnsRecordsAnswer
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatalf("decode Dana's A-record %s: %v", operation, err)
		}
		return answer.Version
	}

	added := write("upsert", &sidecar.DnsRecordsRequest{
		ExpectVersion: &zone.Version,
		Upserts:       []sidecar.DnsRecordUpsert{{Name: name, Type: "A", Ttl: ttl, Values: []string{value}}},
	})
	saved := userWebDnsReadZone(t, ctx, world, credential)
	if added <= before || added <= zone.Version || saved.Version != added ||
		saved.EntryCount != 1 || saved.EntryLimit != zone.EntryLimit ||
		!slices.ContainsFunc(saved.RecordSets, func(set sidecar.DnsZoneRecordSet) bool {
			return isUserAddress(set) && set.Ttl == ttl && slices.Equal(set.Values, []string{value})
		}) {
		t.Fatalf("Dana's A upsert at %d left zone version %d with %d/%d user RRsets", added, saved.Version, saved.EntryCount, saved.EntryLimit)
	}
	afterAdd := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, added, before, stack.settings.Dns)
	userWebDnsReadRecords(t, ctx, world, stack.Keys, []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
		A:   netip.MustParseAddr(value).AsSlice(),
	}}, stack.settings.Dns)

	deleted := write("delete", &sidecar.DnsRecordsRequest{
		ExpectVersion: &saved.Version,
		Deletes:       []sidecar.DnsRecordDelete{{Name: name, Type: "A"}},
	})
	cleared := userWebDnsReadZone(t, ctx, world, credential)
	if deleted <= afterAdd || cleared.Version != deleted || cleared.EntryCount != 0 ||
		cleared.EntryLimit != zone.EntryLimit || slices.ContainsFunc(cleared.RecordSets, isUserAddress) {
		t.Fatalf("Dana's A deletion at %d left zone version %d with %d/%d user RRsets", deleted, cleared.Version, cleared.EntryCount, cleared.EntryLimit)
	}
	afterDelete := userWebDnsAwaitSerial(t, ctx, world, stack.Keys, deleted, afterAdd, stack.settings.Dns)

	rows, err := dnsCertsJournal(ctx, stack.Keys.root, before, stack.settings.JournalPageCount)
	if err != nil {
		t.Fatalf("read the journal for Dana's A record: %v", err)
	}
	addressKey := dnsservice.DnsRecordKey{Owner: name, Type: dns.TypeA}
	var upsertSerials, deleteSerials []uint64
	for _, row := range rows {
		for _, set := range row.Upserts {
			if set.Key() != addressKey {
				continue
			}
			if set.Kind != dnsservice.DnsRecordKindUser || set.Ttl != ttl || !slices.Equal(set.Rdata, []string{value}) {
				t.Fatalf("the A journal upsert at serial %d does not match Dana's user RRset", row.Serial)
			}
			upsertSerials = append(upsertSerials, row.Serial)
		}
		for _, key := range row.Deletes {
			if key == addressKey {
				deleteSerials = append(deleteSerials, row.Serial)
			}
		}
	}
	if !slices.Equal(upsertSerials, []uint64{added}) || !slices.Equal(deleteSerials, []uint64{deleted}) {
		t.Fatalf("the A journal has upserts %v and deletes %v, want [%d] and [%d]", upsertSerials, deleteSerials, added, deleted)
	}

	writes := 0
	for _, event := range model.GetNetworkAdminEvents(ctx, network.NetworkId, 0, 0) {
		if event.Action != model.AdminEventActionDnsRecords || event.Result != model.AdminEventResultOk {
			continue
		}
		if event.ActorKind != model.AdminEventActorUser || event.ActorId == nil || *event.ActorId != network.OwnerUserId ||
			event.TargetKind != model.AdminEventTargetDnsZone {
			t.Fatalf("DNS record audit event %d does not name Dana as the user who edited the zone", event.Seq)
		}
		writes++
	}
	if writes != 2 {
		t.Fatalf("Dana's A upsert and delete left %d successful DNS record audit events", writes)
	}
	t.Logf("Dana published a DNSSEC-verified A record and released its quota slot at signed serials %d and %d", afterAdd, afterDelete)
	return afterDelete
}

// Uses a fresh validation of the zone keys and wire addresses for each visit. The deployed device stays up while DNS
// restarts and must present the same issued certificate and answer fresh requests on both advertised interfaces.
func userWebDnsCheckDeployment(t testing.TB, ctx context.Context, stack *dnsCertsStack, publisher *dnsCertsPublisher, previous uint64, records []dns.RR, deniedName string) {
	t.Helper()
	world, settings := stack.World, stack.settings
	issued, err := model.NewCertsStore(nil).GetCert(ctx, publisher.firstCertId)
	if err != nil {
		t.Fatalf("read the publisher's issued certificate: %v", err)
	}
	identity := publisher.Device.Sidecar().Identity()
	if issued == nil || issued.State != sidecar.TlsCertStateIssued || len(issued.Chain) == 0 ||
		issued.NetworkId != identity.NetworkId || issued.SidecarId != identity.SidecarId || issued.ClientId != identity.ClientId {
		t.Fatal("the issued row does not hold a certificate for the enrolled publisher")
	}
	name := dns.CanonicalName(publisher.ServerName)
	families := []struct {
		rrType uint16
		source netip.AddrPort
	}{
		{rrType: dns.TypeA, source: settings.Tls.VisitorAddress},
		{rrType: dns.TypeAAAA, source: netip.MustParseAddrPort("[2001:db8::7]:50443")},
	}
	for index, request := range []string{"open the published service", "open the service after DNS restarts"} {
		if index == 1 {
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatalf("restart the authoritative edge while the publisher is serving: %v", err)
			}
		}
		keys, err := newDnsCertsZoneKeys(ctx, world, settings.Dns)
		if err != nil {
			t.Fatalf("read the zone's DNSKEY set with the private trust anchor: %v", err)
		}
		previous = userWebDnsAwaitSerial(t, ctx, world, keys, previous, previous, settings.Dns)
		userWebDnsReadRecords(t, ctx, world, keys, records, settings.Dns)
		userWebDnsCheckDenial(t, ctx, world, keys, deniedName, settings.Dns)
		for _, family := range families {
			answer, err := world.AwaitDnsAnswer(ctx, name, family.rrType, func(answer *dns.Msg) bool {
				return answer != nil && answer.Rcode == dns.RcodeSuccess && len(dnsCertsAnswerAddresses(answer, name, family.rrType)) > 0
			}, settings.Dns)
			if err != nil || !answer.Authoritative || answer.Truncated {
				t.Fatalf("look up the published %s RRset for %s: answer %v, error %v", dns.TypeToString[family.rrType], name, answer, err)
			}
			if err := keys.Verify(answer, name, family.rrType, time.Now()); err != nil {
				t.Fatalf("verify the published addresses for %s: %v", name, err)
			}
			addresses, want := dnsCertsAnswerAddresses(answer, name, family.rrType), dnsCertsLbAddresses(world, family.rrType)
			if !slices.Equal(addresses, want) {
				t.Fatalf("verified %s addresses for %s = %v, want %v", dns.TypeToString[family.rrType], name, addresses, want)
			}
			for _, address := range addresses {
				destination := netip.AddrPortFrom(address, worldTlsPort)
				if err := userWebDnsVisitAddress(ctx, stack, publisher, family.source, destination, issued.Chain[0], request); err != nil {
					t.Fatalf("%s at verified %s address %s: %v", request, name, address, err)
				}
			}
		}
		t.Logf("%s verified DNSSEC at serial %d, the issued certificate and the publisher's reply over both address families", request, previous)
	}
}

// Authenticates the publisher with the private CA and exact issued leaf, then reads one response through its listener.
func userWebDnsVisitAddress(ctx context.Context, stack *dnsCertsStack, publisher *dnsCertsPublisher, source, destination netip.AddrPort, leaf []byte, request string) error {
	settings := stack.settings.Tls
	ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	conn, err := stack.World.DialLb(ctx, source, destination)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	client := tls.Client(conn, &tls.Config{
		ServerName: publisher.ServerName,
		RootCAs:    stack.Pebble.Roots,
		MinVersion: tls.VersionTLS12,
	})
	if err := client.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("authenticate the named service: %w", err)
	}
	state := client.ConnectionState()
	if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, leaf) {
		return errors.New("the service did not present its issued certificate from the private CA")
	}
	if _, err := fmt.Fprintf(client, "%s\n", request); err != nil {
		return fmt.Errorf("send the request to the published service: %w", err)
	}
	response, err := bufio.NewReaderSize(client, settings.RequestMaxByteCount).ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("read the publisher's response: %w", err)
	}
	if want := publisher.answer([]byte(request)); !bytes.Equal(response, want) {
		return fmt.Errorf("publisher answered %q, want %q", response, want)
	}
	return nil
}

// Reads the complete zone and quota through the owner-facing API. The signed credential comes
// from the test world's ordinary personal-account fixture.
func userWebDnsZone(t testing.TB, ctx context.Context, world *World, network *WorldNetwork) *sidecar.NetworkDns {
	t.Helper()
	credential := session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign()
	return userWebDnsReadZone(t, ctx, world, credential)
}

// Reads the zone and quota with the supplied Owner credential.
func userWebDnsReadZone(t testing.TB, ctx context.Context, world *World, credential string) *sidecar.NetworkDns {
	t.Helper()
	status, raw, err := world.T3().Api().Call(ctx, http.MethodGet, sidecar.NetworkDnsPath, "Bearer "+credential, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("read Dana's DNS zone through the network API: status %d, %v", status, err)
	}
	zone := &sidecar.NetworkDns{}
	if err := json.Unmarshal(raw, zone); err != nil {
		t.Fatalf("decode Dana's DNS zone: %v", err)
	}
	return zone
}

func userWebDnsAwaitSerial(t testing.TB, ctx context.Context, world *World, keys *dnsCertsZoneKeys, minimum, previous uint64, settings *WorldDnsSettings) uint64 {
	t.Helper()
	var serial uint64
	last := previous
	var verifyErr error
	_, waitErr := world.AwaitDnsAnswer(ctx, keys.root, dns.TypeSOA, func(answer *dns.Msg) bool {
		if answer.Rcode != dns.RcodeSuccess || !answer.Authoritative || answer.Truncated {
			return false
		}
		verifyErr = keys.Verify(answer, keys.root, dns.TypeSOA, time.Now())
		if verifyErr != nil {
			return true
		}
		for _, record := range answer.Answer {
			if soa, ok := record.(*dns.SOA); ok && dns.CanonicalName(soa.Hdr.Name) == keys.root {
				serial = uint64(soa.Serial)
				if serial < last || serial >= minimum {
					return true
				}
				last = serial
				return false
			}
		}
		return false
	}, settings)
	if waitErr != nil || verifyErr != nil || serial < last || serial < minimum {
		t.Fatalf("signed SOA serial %d, previous %d, minimum %d: wait %v, verify %v", serial, last, minimum, waitErr, verifyErr)
	}
	return serial
}

func userWebDnsReadRecords(t testing.TB, ctx context.Context, world *World, keys *dnsCertsZoneKeys, records []dns.RR, settings *WorldDnsSettings) {
	t.Helper()
	for _, want := range records {
		name, rrType := want.Header().Name, want.Header().Rrtype
		answer, err := world.DnsQuery(ctx, name, rrType, settings)
		if err != nil {
			t.Fatal(err)
		}
		if answer.Rcode != dns.RcodeSuccess || !answer.Authoritative || answer.Truncated {
			t.Fatalf("query %s %s returned rcode %d, authoritative %v, truncated %v",
				name, dns.TypeToString[rrType], answer.Rcode, answer.Authoritative, answer.Truncated)
		}
		if err := keys.Verify(answer, name, rrType, time.Now()); err != nil {
			t.Fatal(err)
		}
		data := slices.DeleteFunc(slices.Clone(answer.Answer), func(rr dns.RR) bool {
			return rr.Header().Rrtype == dns.TypeRRSIG
		})
		if len(data) != 1 || data[0].String() != want.String() {
			t.Fatalf("%s at %s answers %v, want %s", dns.TypeToString[rrType], name, data, want)
		}
	}
}

// The TTL of a zone's own mail policy records, its wildcard's TXT among them (§15.9.1).
const userWebDnsPolicyTtl = 3600

// What the zone answers at a name nobody set (§15.9.1's set): the wildcard's TXT, signed, which says of every such name
// alike that it sends no mail, and for a type the wildcard does not hold the compact denial. So nothing a person wrote
// or asked for there is answered.
func userWebDnsCheckDenial(t testing.TB, ctx context.Context, world *World, keys *dnsCertsZoneKeys, name string, settings *WorldDnsSettings) {
	t.Helper()
	userWebDnsReadRecords(t, ctx, world, keys, []dns.RR{&dns.TXT{
		Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: userWebDnsPolicyTtl},
		Txt: []string{"v=spf1 -all"},
	}}, settings)
	userWebDnsCheckNoData(t, ctx, world, keys, name, dns.TypeSRV, settings)
}

// Checks the RFC 9824 denial of rrType at name independently of the signing edge by verifying the two
// authority RRsets and requiring a single-name proof. A wildcard may answer another type.
func userWebDnsCheckNoData(t testing.TB, ctx context.Context, world *World, keys *dnsCertsZoneKeys, name string, rrType uint16, settings *WorldDnsSettings) {
	t.Helper()
	answer, err := world.DnsQuery(ctx, name, rrType, settings)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Rcode != dns.RcodeSuccess || !answer.Authoritative || answer.Truncated || len(answer.Answer) != 0 {
		t.Fatalf("expected an authoritative compact denial for %s, got %v", name, answer)
	}
	var nsec *dns.NSEC
	for _, rr := range answer.Ns {
		switch record := rr.(type) {
		case *dns.NSEC:
			if nsec != nil {
				t.Fatal("the compact denial disclosed more than one NSEC")
			}
			nsec = record
		case *dns.SOA, *dns.RRSIG:
		default:
			t.Fatalf("unexpected data in the negative authority section: %v", rr)
		}
	}
	if nsec == nil || nsec.Hdr.Name != name || nsec.NextDomain != "\\000."+name ||
		slices.Contains(nsec.TypeBitMap, rrType) || slices.Contains(nsec.TypeBitMap, dns.TypeCNAME) {
		t.Fatalf("the denial for %s was not a single-name proof: %v", name, nsec)
	}
	for _, rr := range answer.Ns {
		if rr.Header().Name != name && rr.Header().Name != keys.root {
			t.Fatalf("the denial disclosed an unrelated owner: %v", rr)
		}
	}
	for _, rr := range answer.Extra {
		if rr.Header().Rrtype != dns.TypeOPT {
			t.Fatalf("the denial disclosed an additional record: %v", rr)
		}
	}
	authority := &dns.Msg{Answer: answer.Ns}
	for _, want := range []struct {
		name string
		typ  uint16
	}{{name: name, typ: dns.TypeNSEC}, {name: keys.root, typ: dns.TypeSOA}} {
		if err := keys.Verify(authority, want.name, want.typ, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// A real owned DNS outage makes the first presentation uncertain and the original approved delete replayable.
func TestE2eWeb6HostedApprovedDeleteRetry(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := &userWeb6Qualification{checkpoint: userWeb6ApprovedSet}
	userWebDnsMcpApproval(t, qualification, true)
	if qualification.faults != 1 {
		t.Fatalf("verified %d DNS API outages during the approved-delete retry, want one", qualification.faults)
	}
}

// Applies and deletes a TXT record through the agent's typed tools and Dana's signed approvals.
func userWebDnsMcpApproval(t *testing.T, qualification *userWeb6Qualification, probeOfflineDelete bool) {
	t.Helper()
	closing := newCaseClose(t, "WEB-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockDns, WorldBlockDnsedge}
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		web6ExpectCredentials(t, world)
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		dnsSettings := DefaultWorldDnsSettings()

		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, defaultDnsCertsSettings().NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		policy := `{"evidenceDefault":["device"],"grants":[{
			"src":["autogroup:member"],"dst":["dns:proposal"],"allow":["publish"],"audience":"public","app_mode":"raw"
		}]}`
		requester := network.Owner()
		if err := web6SavePolicy(ctx, world, closing, network, policy); err != nil {
			world.FailProgress(t, "save the DNS read grant and device approval policy", err, nil)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		identity := phone.app.Core().Identity()
		admission, err := requester.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: identity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := requester.Sidecar().DecideApproval(ctx, admission, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("confirm the SDK phone's enrollment: %v", err)
		}
		follower := phone.app.Core().ConfigFollower()
		if follower == nil {
			t.Fatal("Dana's SDK phone has no configuration follower")
		}
		if _, err := follower.WaitStanding(ctx); err != nil {
			t.Fatalf("follow the anchored configuration on Dana's phone: %v", err)
		}
		approvals := phone.app.GetApprovals()
		if approvals == nil {
			t.Fatal("Dana's phone has no approvals view")
		}
		// Dana's app makes her vault, for the requests it decides, and the desktop's agent asks in it
		vault := awaitWorldMemberVault(ctx, t, requester.Follower(), network.MemberId())
		requestRecord := userWebDnsApprovalRecord(t, requester)
		approveRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, requester)
		if err != nil {
			t.Fatal(err)
		}
		client, err := requester.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		removeLookups := sidecar.RegisterDnsEffectLookups(requester.Sidecar(), client)
		defer removeLookups()
		mcpSession, closeMcp, err := openAgentsMcp(ctx, requester, "zone-editor")
		if err != nil {
			t.Fatal(err)
		}
		defer closeMcp()

		zone := userWebDnsZone(t, ctx, world, network)
		if zone.Apex() == "" || zone.EntryCount != 0 {
			t.Fatalf("new zone = %s with %d user RRsets", zone.Apex(), zone.EntryCount)
		}
		name := "proposal." + zone.Apex()
		const value = "approved dns note"
		rdata := fmt.Sprintf("%q", value)
		upsert := &sidecar.DnsRecordUpsert{Name: name, Type: "TXT", Values: []string{rdata}}
		_, err = world.SetDnsRecord(ctx, requester, upsert, dnsSettings)
		var apiErr *sidecar.DnsApiError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.Code != sidecar.DnsApiCodeRefused {
			t.Fatalf("requester's write without a decision returned %v", err)
		}

		keys, err := newDnsCertsZoneKeys(ctx, world, dnsSettings)
		if err != nil {
			t.Fatal(err)
		}
		userWebDnsCheckDenial(t, ctx, world, keys, name, dnsSettings)
		type writeReply struct {
			Status     string `json:"status"`
			ApprovalId string `json:"approval_id"`
			Version    uint64 `json:"version"`
		}
		// How often each deletion ended with nobody able to say whether it was done, before the one time it was.
		unansweredDeletes := []int{}
		toolCounts := map[string]int{}
		apply := func(tool string, args map[string]string, expectedValue string, currentVersion uint64, runOffline func(sidecar.Id, func())) (uint64, sidecar.Id) {
			t.Helper()
			pending := userWebDnsMcpCall[writeReply](t, ctx, mcpSession, tool, "dns:records", args)
			approvalId, err := sidecar.ParseId(pending.ApprovalId)
			if err != nil || pending.Status != "approval_pending" || pending.Version != 0 {
				t.Fatalf("%s before Dana approves = %+v (%v)", tool, pending, err)
			}
			if repeat := userWebDnsMcpCall[writeReply](t, ctx, mcpSession, tool, "dns:records", args); repeat != pending {
				t.Fatalf("repeating the pending %s changed the reply from %+v to %+v", tool, pending, repeat)
			}
			if unwritten := userWebDnsZone(t, ctx, world, network); unwritten.Version != currentVersion {
				t.Fatalf("pending %s advanced the zone from %d to %d", tool, currentVersion, unwritten.Version)
			}
			if err := flushCaseRecord(ctx, requestRecord); err != nil {
				t.Fatalf("publish the real MCP request in Dana's vault: %v", err)
			}
			asked := userWebDnsApprove(t, ctx, approvals, approveRecord, vault, approvalId, tool, name, expectedValue)
			closing.Screens().Showed("phone", tool+" request", asked)
			words := []string{name, "dns_type: TXT"}
			if expectedValue != "" {
				words = append(words, expectedValue)
			}
			closing.Screens().Says("phone", tool+" request", words...)
			toolCounts[tool] += 1
			closing.Effects().Did(web6AgentEffect, web6AgentChange(tool, toolCounts[tool]))
			if err := flushCaseRecord(ctx, approveRecord); err != nil {
				t.Fatalf("publish Dana's signed decision: %v", err)
			}
			if err := gate.Inbox().Poll(ctx); err != nil {
				t.Fatal(err)
			}
			call := &mcpclient.CallToolParams{Name: tool, Arguments: args}
			retryDelete := tool == "dns_delete" && qualification.at(userWeb6ApprovedSet)
			var result *mcpclient.CallToolResult
			var callErr error
			var onlineUncertain int
			var approvedActionId, effectKey [sha256.Size]byte
			if tool == "dns_delete" {
				unansweredDeletes = append(unansweredDeletes, 0)
			}
			if retryDelete {
				approvedActionId = userWeb6DeleteActionId(t, gate.Inbox(), approvalId, sidecar.ApprovalStatusApproved, 0)
				effectKey = sidecar.ApprovalEffectKey(approvalId, approvedActionId)
				userWeb6RequireDeleteSpend(t, ctx, network.NetworkId, approvalId, effectKey, 0)
				t.Logf("WEB-6 approved delete ready at serial %d with zero reservations and zero committed uses", currentVersion)
				checkReservation := func() {
					t.Helper()
					reservedId := userWeb6DeleteActionId(t, gate.Inbox(), approvalId, sidecar.ApprovalStatusUncertain, 1)
					if reservedId != approvedActionId {
						t.Fatal("the uncertain DNS delete reserved a different action")
					}
				}
				if runOffline != nil {
					runOffline(approvalId, func() {
						reply, err := mcpSession.CallTool(ctx, call)
						if !userWeb6DeleteUncertain(reply, err) {
							t.Fatalf("the approved delete during the owned DNS API outage returned a result=%t, error=%v", reply != nil, err)
						}
						unansweredDeletes[len(unansweredDeletes)-1]++
						checkReservation()
						userWeb6RequireDeleteSpend(t, ctx, network.NetworkId, approvalId, effectKey, 0)
						t.Log("WEB-6 approved delete returned typed uncertainty during the DNS API outage with one reservation and zero committed uses")
					})
				}
				result, callErr, onlineUncertain = userWeb6ReplayDelete(ctx, mcpSession, call, dnsSettings, checkReservation)
				unansweredDeletes[len(unansweredDeletes)-1] += onlineUncertain
			} else {
				result, callErr = mcpSession.CallTool(ctx, call)
			}
			written := userWebDnsMcpReply[writeReply](t, tool, "dns:records", result, callErr)
			if written.Status != "written" || written.ApprovalId != "" || written.Version <= currentVersion {
				t.Fatalf("%s spending Dana's approval = %+v after zone version %d", tool, written, currentVersion)
			}
			repeatedResult, repeatedErr := mcpSession.CallTool(ctx, call)
			if repeat := userWebDnsMcpReply[writeReply](t, tool, "dns:records", repeatedResult, repeatedErr); repeat != written {
				t.Fatalf("repeating the approved %s changed the reply from %+v to %+v", tool, written, repeat)
			}
			status, err := gate.Inbox().Status(approvalId)
			if err != nil || status.State != sidecar.ApprovalStatusSpent || status.UsedCount != 1 ||
				!slices.Equal(status.Channels, []protocol.ApprovalChannel{protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE}) {
				t.Fatalf("the approval use for %s = %+v (%v)", tool, status, err)
			}
			rows, err := dnsCertsJournal(ctx, keys.root, currentVersion, defaultDnsCertsSettings().JournalPageCount)
			if err != nil {
				t.Fatal(err)
			}
			var mutations []uint64
			for _, row := range rows {
				for _, set := range row.Upserts {
					if set.Owner == name && set.Type == dns.TypeTXT && set.Kind == dnsservice.DnsRecordKindUser {
						mutations = append(mutations, row.Serial)
					}
				}
				for _, key := range row.Deletes {
					if key.Owner == name && key.Type == dns.TypeTXT {
						mutations = append(mutations, row.Serial)
					}
				}
			}
			if !slices.Equal(mutations, []uint64{written.Version}) {
				t.Fatalf("%s changed the DNS journal at %v, expected only serial %d", tool, mutations, written.Version)
			}
			if retryDelete {
				if !bytes.Equal(status.ActionId, approvedActionId[:]) {
					t.Fatal("the completed DNS delete spent a different action")
				}
				userWeb6RequireDeleteSpend(t, ctx, network.NetworkId, approvalId, effectKey, 1)
				t.Logf("WEB-6 approved delete settled at serial %d with %d online uncertain responses, one reservation, one committed use and one journal mutation",
					written.Version, onlineUncertain)
			}
			return written.Version, approvalId
		}

		setVersion, setApproval := apply("dns_set", map[string]string{
			"name": name, "type": "TXT", "value": rdata,
		}, rdata, zone.Version, nil)
		wireSet := userWebDnsAwaitSerial(t, ctx, world, keys, setVersion, 0, dnsSettings)
		txt, err := world.DnsQuery(ctx, name, dns.TypeTXT, dnsSettings)
		if err != nil {
			t.Fatal(err)
		}
		if !dnsAnswerHoldsSignedTxt(txt, name, value) {
			t.Fatalf("expected the approved value on the wire, got %v", txt)
		}
		if err := keys.Verify(txt, name, dns.TypeTXT, time.Now()); err != nil {
			t.Fatal(err)
		}
		type recordsReply struct {
			Apex    string                     `json:"apex"`
			Version uint64                     `json:"version"`
			Records []sidecar.DnsZoneRecordSet `json:"records"`
		}
		listed := userWebDnsMcpCall[recordsReply](t, ctx, mcpSession, "dns_records", "dns:zone", map[string]string{})
		if listed.Apex != zone.Apex() || listed.Version != setVersion || !slices.ContainsFunc(listed.Records, func(set sidecar.DnsZoneRecordSet) bool {
			return set.Name == name && set.Type == "TXT" && set.Kind == "user"
		}) {
			t.Fatalf("dns_records did not list the approved set at version %d", setVersion)
		}
		shown, err := json.Marshal(listed)
		if err != nil {
			t.Fatal(err)
		}
		closing.Screens().Showed(network.Name+"'s desktop", "dns_records", string(shown))
		closing.Screens().Says(network.Name+"'s desktop", "dns_records", name, fmt.Sprintf(`"version":%d`, setVersion))

		t.Logf("WEB-6 approved TXT set verified on the wire and in the MCP view at serial %d", wireSet)
		phoneDecisions := func(ids ...sidecar.Id) userWeb6PhoneDecisions {
			return userWeb6PhoneDecisions{
				record: requestRecord, follower: requester.Follower(), phoneId: identity.SidecarId,
				memberId: network.MemberId(), ids: ids,
			}
		}
		var runOfflineDelete func(sidecar.Id, func())
		if qualification.at(userWeb6ApprovedSet) {
			records := slices.DeleteFunc(slices.Clone(txt.Answer), func(rr dns.RR) bool {
				return rr.Header().Rrtype != dns.TypeTXT
			})
			witness := userWeb6DnsWitness{
				after: zone.Version, serial: wireSet, records: records, decisions: phoneDecisions(setApproval),
			}
			if probeOfflineDelete {
				runOfflineDelete = func(approvalId sidecar.Id, deleteWhileOffline func()) {
					witness.decisions = phoneDecisions(setApproval, approvalId)
					witness.duringOutage = deleteWhileOffline
					qualification.recover(t, ctx, world, keys, dnsSettings, witness)
				}
			} else {
				qualification.recover(t, ctx, world, keys, dnsSettings, witness)
			}
		}

		deleted, deleteApproval := apply("dns_delete", map[string]string{
			"name": name, "type": "TXT",
		}, "", setVersion, runOfflineDelete)
		wireDelete := userWebDnsAwaitSerial(t, ctx, world, keys, deleted, wireSet, dnsSettings)
		userWebDnsCheckDenial(t, ctx, world, keys, name, dnsSettings)
		t.Logf("WEB-6 approved TXT deletion verified by signed compact denial at serial %d", wireDelete)
		if qualification.at(userWeb6ApprovedDelete) {
			qualification.recover(t, ctx, world, keys, dnsSettings, userWeb6DnsWitness{
				after: zone.Version, serial: wireDelete, deniedName: name, decisions: phoneDecisions(setApproval, deleteApproval),
			})
		}
		t.Logf("one confirmed DNS set and one confirmed delete committed at %d and %d", setVersion, deleted)

		// The agent sets the same record once more. What it wrote before is gone, so Dana is asked again and the record is
		// written again: the first write's outcome would say written with nothing on the wire.
		setAgain, setAgainApproval := apply("dns_set", map[string]string{
			"name": name, "type": "TXT", "value": rdata,
		}, rdata, deleted, nil)
		if setAgainApproval == setApproval {
			t.Fatal("setting the deleted record again spent the first set's approval")
		}
		wireSetAgain := userWebDnsAwaitSerial(t, ctx, world, keys, setAgain, wireDelete, dnsSettings)
		if txt, err = world.DnsQuery(ctx, name, dns.TypeTXT, dnsSettings); err != nil {
			t.Fatal(err)
		}
		if !dnsAnswerHoldsSignedTxt(txt, name, value) {
			t.Fatalf("expected the value set again on the wire, got %v", txt)
		}
		deletedAgain, deleteAgainApproval := apply("dns_delete", map[string]string{
			"name": name, "type": "TXT",
		}, "", setAgain, nil)
		if deleteAgainApproval == deleteApproval {
			t.Fatal("deleting the record again spent the first delete's approval")
		}
		userWebDnsAwaitSerial(t, ctx, world, keys, deletedAgain, wireSetAgain, dnsSettings)
		userWebDnsCheckDenial(t, ctx, world, keys, name, dnsSettings)

		closing.Effects().Read(web6AgentEffect, func(ctx context.Context) ([]string, error) {
			return web6AgentChanges(ctx, keys.root, zone.Version, name, dns.TypeTXT)
		})
		web6Ledger(closing, 0, network)
		requesterId := requester.Sidecar().Identity().SidecarId
		log := closing.authorityRecord(network.Name+"'s network", requester.Follower().Client(), map[sidecar.Id]string{
			requesterId: "desktop", identity.SidecarId: "phone",
		})
		log.Holds("sidecar_admit", "by desktop")
		log.Holds("repo_create(vault)", "by phone")
		held := &web6Vault{
			record: requestRecord, vaultId: vault, follower: requester.Follower(), requesterId: requesterId, phoneId: identity.SidecarId,
			name: name, tools: map[sidecar.Id]string{
				setApproval: "dns_set", deleteApproval: "dns_delete", setAgainApproval: "dns_set", deleteAgainApproval: "dns_delete",
			},
		}
		approved := closing.Records().Add("Dana's vault", held.entries)
		for _, tool := range []string{"dns_set", "dns_delete", "dns_set", "dns_delete"} {
			approved.Holds(sidecar.RecordKindApproval.String(), tool)
			approved.Holds(sidecar.RecordKindApprovalDecision.String(), tool)
			if tool == "dns_delete" {
				// the uses nobody could answer stand before the one that was
				for range unansweredDeletes[0] {
					approved.Holds(sidecar.RecordKindApprovalUse.String(), tool+web6Unanswered)
				}
				unansweredDeletes = unansweredDeletes[1:]
			}
			approved.Holds(sidecar.RecordKindApprovalUse.String(), tool)
		}
		closing.finish(ctx, t)
	})
}

func userWebDnsApprovalRecord(t testing.TB, device *sidecart3.T3Device) *sidecar.SidecarRecord {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
		t.Fatalf("bind %s to Dana's record: %v", device.Name, err)
	}
	return record
}

func userWebDnsMcpCall[Out any](t testing.TB, ctx context.Context, session *mcpclient.ClientSession, tool, source string, args map[string]string) Out {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: args})
	return userWebDnsMcpReply[Out](t, tool, source, result, err)
}

func userWebDnsMcpReply[Out any](t testing.TB, tool, source string, result *mcpclient.CallToolResult, err error) Out {
	t.Helper()
	if err != nil || result == nil || result.IsError {
		t.Fatalf("call %s over MCP: %v (%v)", tool, err, result)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Source string `json:"source"`
		Data   Out    `json:"data"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || envelope.Source != source {
		t.Fatalf("decode %s reply with source %q: %v", tool, envelope.Source, err)
	}
	return envelope.Data
}

// Reads the phone's SDK approval list, checks that the matching request lives in Dana's vault, and says yes to it on the
// phone. It returns what the phone showed her.
func userWebDnsApprove(t testing.TB, ctx context.Context, approvals *sdk.SidecarApprovals, record *sidecar.SidecarRecord, vault, id sidecar.Id, action, name, value string) string {
	t.Helper()
	pendingCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var request *sdk.SidecarApprovalItem
	for request == nil {
		if list := approvals.GetPending(); list != nil {
			for index := range list.Len() {
				item := list.Get(index)
				if item.ApprovalId != nil && item.ApprovalId.String() == id.String() {
					request = item
					break
				}
			}
		}
		if request == nil {
			select {
			case <-pendingCtx.Done():
				t.Fatalf("Dana's phone did not show the MCP %s request: %v", action, pendingCtx.Err())
			case <-ticker.C:
			}
		}
	}
	if request.Kind != sdk.SidecarApprovalKindRequest || request.Action != action || request.Channel != "device" ||
		!strings.Contains(request.Text, "dns_name: "+name) || !strings.Contains(request.Text, "dns_type: TXT") ||
		(value != "" && !strings.Contains(request.Text, "dns_value: "+value)) {
		t.Fatalf("Dana's phone did not show the expected %s for %s", action, name)
	}
	entries, err := record.Approvals().Pending(ctx)
	if err != nil || !slices.ContainsFunc(entries, func(entry *sidecar.RecordPendingApproval) bool {
		return entry.LogId == vault && entry.Request != nil && entry.Request.ApprovalId() == id
	}) {
		t.Fatalf("Dana's vault does not contain the displayed MCP request: %v", err)
	}
	s12SdkResult(ctx, t, "confirm the displayed DNS action", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, request, sdk.SidecarDecisionApprove, callback)
	})
	return request.Text
}
